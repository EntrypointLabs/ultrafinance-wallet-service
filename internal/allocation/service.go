// Package allocation handles allocation and deallocation requests: validate, provision the customer's wallet and venue
// account (HyperCore by default, or a Solana venue), then in one transaction write the movement, its audit event and
// the ledger post, the post last so its balance locks are held briefly. A retry with the same Idempotency-Key returns
// the first movement.
package allocation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

const (
	venueHyperliquid   = provisioning.VenueHyperliquid
	roleTill           = "till"
	unitUSDC           = "USDC"
	rateSourceSameUnit = "same_unit"
	targetMovement     = "movement"
	actionAllocate     = "allocation.create"
	actionDeallocate   = "deallocation.create"
	activationRef      = "activation"
	releaseRef         = "release"
)

var ErrNoTill = errors.New("allocation: no active till on the venue's chain")

var ErrNoVenueAccount = errors.New("allocation: customer has no account on the venue")

var ErrNoSolana = errors.New("allocation: Solana venues are not configured")

// Provisioner makes sure a customer has a wallet and a HyperCore account before money moves to it.
type Provisioner interface {
	EnsureCustomerReady(ctx context.Context, appID int, customerID uuid.UUID) (provisioning.Ready, error)
}

// SolanaProvisioner makes sure a customer has a Solana wallet and an account row for a Solana venue, and returns the wallet's address.
type SolanaProvisioner interface {
	EnsureCustomerSolana(ctx context.Context, appID int, customerID uuid.UUID, venue string) (string, error)
}

// Options holds the chains the HyperCore and Solana tills live on (the sandbox uses its own ids), and what Solana venues
// need: the provisioner of customer Solana wallets and a reader of on-chain USDC balances. Without Solana set, Solana
// venues are refused.
type Options struct {
	HyperCoreChain string
	SolanaChain    string
	Solana         SolanaProvisioner
	SolanaTokens   signing.SolanaTokens
}

// Service handles allocations, deallocations and customer balances.
type Service struct {
	db    *bun.DB
	prov  Provisioner
	mover movement.Mover
	opts  Options
}

// Request is one allocation or deallocation as the API received it.
type Request struct {
	AppID          int
	CustomerID     uuid.UUID
	Amount         model.Amount
	IdempotencyKey string
	Actor          audit.Actor
	Venue          string
}

// Balance is what a customer holds: allocated by the business, and sitting in their venue account.
type Balance struct {
	CustomerID uuid.UUID    `json:"customer_id"`
	Allocated  model.Amount `json:"allocated"`
	Venue      model.Amount `json:"venue"`
}

// tillAsset is a till and the USDC asset it sends.
type tillAsset struct {
	till  model.PlatformWallet
	asset model.Asset
}

// venueLeg is where a customer's money moves for a venue: their account there, the till serving it and the movement route.
type venueLeg struct {
	va    model.VenueAccount
	ta    tillAsset
	route string
}

// NewService returns a Service.
func NewService(db *bun.DB, prov Provisioner, mover movement.Mover, opts Options) *Service {
	if opts.HyperCoreChain == "" {
		opts.HyperCoreChain = movement.ChainHyperCore
	}
	if opts.SolanaChain == "" {
		opts.SolanaChain = seed.ChainSolana
	}
	return &Service{db: db, prov: prov, mover: mover, opts: opts}
}

// Allocate moves money from the business treasury to a customer and queues the transfer to their account.
func (s *Service) Allocate(ctx context.Context, r Request) (model.Movement, bool, error) {
	m, created, err := s.Fund(ctx, r, actionAllocate, func(ctx context.Context, tx bun.Tx, m model.Movement, treasury, balance model.LedgerAccount) error {
		_, err := ledger.Post(ctx, tx, transfer(ledger.KindAllocate, r.AppID, r.CustomerID, ledger.Key(ledger.KindAllocate, m.IdempotencyKey), treasury, balance, r.Amount))
		return err
	})
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		return model.Movement{}, false, s.short(ctx, r.AppID, err)
	}
	return m, created, err
}

// CreditPost writes the ledger post that gives a customer the money the new movement m sends them.
type CreditPost func(ctx context.Context, tx bun.Tx, m model.Movement, treasury, balance model.LedgerAccount) error

// Fund queues a fund_customer movement to the customer's account on the request's venue and runs post, which credits
// their balance, in the same transaction; Allocate and referral rewards both use it. action names the audit event.
func (s *Service) Fund(ctx context.Context, r Request, action string, post CreditPost) (model.Movement, bool, error) {
	if err := validate(r); err != nil {
		return model.Movement{}, false, err
	}
	key := movementKey(movement.KindFundCustomer, r)
	if m, found, err := s.existing(ctx, key, r); found || err != nil {
		return m, false, err
	}
	leg, err := s.fundingLeg(ctx, r)
	if err != nil {
		return model.Movement{}, false, err
	}
	fee := ActivationFee(leg.ta.asset)
	firstFunding := leg.va.Venue == venueHyperliquid && leg.va.ActivatedAt == nil
	if firstFunding && r.Amount.Cmp(fee) <= 0 {
		return model.Movement{}, false, httperror.Unprocessable("the first allocation to a customer must be more than the " + fee.String() + " base unit activation fee")
	}
	m := model.Movement{
		AppID: &r.AppID, CustomerID: &r.CustomerID, Kind: movement.KindFundCustomer, AssetID: leg.ta.asset.ID,
		Amount: r.Amount, Route: leg.route, FromPlatformWalletID: &leg.ta.till.ID,
		ToVenueAccountID: &leg.va.ID, IdempotencyKey: key, Status: movement.StatusRequested,
	}
	created, err := s.write(ctx, &m, r, action, func(ctx context.Context, tx bun.Tx) error {
		treasury, balance, err := ownerAccounts(ctx, tx, r.AppID, r.CustomerID)
		if err != nil {
			return err
		}
		if firstFunding {
			if err := chargeActivationFee(ctx, tx, r.AppID, leg.va.ID, treasury, fee); err != nil {
				return err
			}
		}
		return post(ctx, tx, m, treasury, balance)
	})
	return m, created, err
}

// Deallocate takes money back from a customer: it checks what is withdrawable on the venue (free USDC on chain for a
// Solana venue), posts deallocate and queues the return.
func (s *Service) Deallocate(ctx context.Context, r Request) (model.Movement, bool, error) {
	if err := validate(r); err != nil {
		return model.Movement{}, false, err
	}
	key := movementKey(movement.KindCustomerReturn, r)
	if m, found, err := s.existing(ctx, key, r); found || err != nil {
		return m, false, err
	}
	leg, err := s.returnLeg(ctx, r)
	if err != nil {
		return model.Movement{}, false, err
	}
	if err := s.checkFree(ctx, leg, r.Amount); err != nil {
		return model.Movement{}, false, err
	}
	m := model.Movement{
		AppID: &r.AppID, CustomerID: &r.CustomerID, Kind: movement.KindCustomerReturn, AssetID: leg.ta.asset.ID,
		Amount: r.Amount, Route: leg.route, FromVenueAccountID: &leg.va.ID,
		ToPlatformWalletID: &leg.ta.till.ID, IdempotencyKey: key, Status: movement.StatusRequested,
	}
	created, err := s.write(ctx, &m, r, actionDeallocate, func(ctx context.Context, tx bun.Tx) error {
		treasury, balance, err := ownerAccounts(ctx, tx, r.AppID, r.CustomerID)
		if err != nil {
			return err
		}
		_, err = ledger.Post(ctx, tx, transfer(ledger.KindDeallocate, r.AppID, r.CustomerID, ledger.Key(ledger.KindDeallocate, key), balance, treasury, r.Amount))
		return err
	})
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		return model.Movement{}, false, httperror.Unprocessable("the customer's allocated balance is smaller than the amount").AsTransient().Wrap(err)
	}
	return m, created, err
}

// fundingLeg checks the venue's chain has a till, gets the customer ready for the request's venue and returns where its funding goes.
func (s *Service) fundingLeg(ctx context.Context, r Request) (venueLeg, error) {
	if r.venue() == venueHyperliquid {
		ta, err := s.tillAsset(ctx, s.opts.HyperCoreChain)
		if err != nil {
			return venueLeg{}, err
		}
		ready, err := s.prov.EnsureCustomerReady(ctx, r.AppID, r.CustomerID)
		return venueLeg{va: ready.VenueAccount, ta: ta, route: movement.RouteHyperCoreAction}, err
	}
	if s.opts.Solana == nil {
		return venueLeg{}, errors.Join(httperror.Unprocessable("Solana venues are not available yet").AsTransient(), ErrNoSolana)
	}
	if _, err := s.tillAsset(ctx, s.opts.SolanaChain); err != nil {
		return venueLeg{}, err
	}
	if _, err := s.opts.Solana.EnsureCustomerSolana(ctx, r.AppID, r.CustomerID, r.venue()); err != nil {
		return venueLeg{}, err
	}
	return s.returnLeg(ctx, r)
}

// returnLeg returns the customer's existing account on the request's venue and the till serving that venue.
func (s *Service) returnLeg(ctx context.Context, r Request) (venueLeg, error) {
	chain, route := s.opts.HyperCoreChain, movement.RouteHyperCoreAction
	if r.venue() != venueHyperliquid {
		chain, route = s.opts.SolanaChain, transit.RouteSameChain
	}
	va, err := venueAccount(ctx, s.db, r.AppID, r.CustomerID, r.venue())
	if err != nil {
		return venueLeg{}, err
	}
	ta, err := s.tillAsset(ctx, chain)
	return venueLeg{va: va, ta: ta, route: route}, err
}

// checkFree refuses to take back more than the customer can send now: Hyperliquid's withdrawable USDC, or on Solana the USDC their wallet holds.
func (s *Service) checkFree(ctx context.Context, leg venueLeg, amount model.Amount) error {
	if leg.va.Venue == venueHyperliquid {
		free, err := s.mover.Withdrawable(ctx, leg.va.AccountAddress, leg.ta.asset.Decimals)
		if err != nil {
			return err
		}
		if free.Cmp(amount) < 0 {
			return httperror.Unprocessable("only " + free.String() + " is withdrawable; the rest is margin for open positions").AsTransient()
		}
		return nil
	}
	if s.opts.SolanaTokens == nil {
		return errors.Join(httperror.Unprocessable("Solana venues are not available yet").AsTransient(), ErrNoSolana)
	}
	free, err := signing.SolanaUSDCHeld(ctx, s.opts.SolanaTokens, leg.va.AccountAddress, ledger.Value(leg.ta.asset.ContractAddress))
	if err != nil {
		return err
	}
	if free.Cmp(amount) < 0 {
		return httperror.Unprocessable("only " + free.String() + " USDC is free in the customer's Solana wallet; tokens and positions are not sold").AsTransient()
	}
	return nil
}

// CustomerBalance returns what the business has allocated to a customer and what sits in their venue account.
func (s *Service) CustomerBalance(ctx context.Context, appID int, customerID uuid.UUID) (Balance, error) {
	exists, err := s.db.NewSelect().Model((*model.Customer)(nil)).Where("app_id = ?", appID).Where("id = ?", customerID).Exists(ctx)
	if err != nil {
		return Balance{}, fmt.Errorf("allocation: read customer: %w", err)
	}
	if !exists {
		return Balance{}, store.ErrNotFound
	}
	out, err := s.CustomerBalances(ctx, appID, []uuid.UUID{customerID})
	return out[0], err
}

// customerSum is one customer's total over some of their ledger accounts.
type customerSum struct {
	CustomerID uuid.UUID    `bun:"customer_id"`
	Total      model.Amount `bun:"total"`
}

// CustomerBalances returns, in the order given, what the business has allocated to each customer and what sits in their venue accounts; unknown customers get zeros.
func (s *Service) CustomerBalances(ctx context.Context, appID int, customerIDs []uuid.UUID) ([]Balance, error) {
	var allocated, venue []customerSum
	err := s.db.NewRaw(`
		SELECT a.customer_id, sum(b.balance) AS total
		FROM ledger_account AS a
		JOIN account_balance AS b ON b.ledger_account_id = a.id
		WHERE a.app_id = ? AND a.kind = ? AND a.customer_id IN (?)
		GROUP BY a.customer_id`,
		appID, ledger.AccountCustomerBalance, bun.In(customerIDs)).Scan(ctx, &allocated)
	if err != nil {
		return nil, fmt.Errorf("allocation: sum allocated balances: %w", err)
	}
	err = s.db.NewRaw(`
		SELECT va.customer_id, sum(b.balance) AS total
		FROM ledger_account AS a
		JOIN venue_account AS va ON va.app_id = a.app_id AND va.id = a.venue_account_id
		JOIN account_balance AS b ON b.ledger_account_id = a.id
		WHERE a.app_id = ? AND a.kind = ? AND va.customer_id IN (?)
		GROUP BY va.customer_id`,
		appID, ledger.AccountVenueHolding, bun.In(customerIDs)).Scan(ctx, &venue)
	if err != nil {
		return nil, fmt.Errorf("allocation: sum venue balances: %w", err)
	}
	out := make([]Balance, len(customerIDs))
	for i, id := range customerIDs {
		out[i] = Balance{CustomerID: id, Allocated: sumFor(allocated, id), Venue: sumFor(venue, id)}
	}
	return out, nil
}

// sumFor returns the total of one customer among sums, zero when they have none.
func sumFor(sums []customerSum, id uuid.UUID) model.Amount {
	for _, s := range sums {
		if s.CustomerID == id {
			return s.Total
		}
	}
	return model.NewAmount(0)
}

// write inserts the movement and its audit event and runs post last, all in one transaction; a retry finds the first movement.
func (s *Service) write(ctx context.Context, m *model.Movement, r Request, action string, post func(context.Context, bun.Tx) error) (bool, error) {
	created := false
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewInsert().Model(m).On("conflict (idempotency_key) do nothing").Returning("*").Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			found, err := readMovement(ctx, tx, m.IdempotencyKey, r)
			*m = found
			return err
		}
		created = true
		view := movement.ToView(*m, nil)
		if err := audit.Record(ctx, tx, audit.App(r.AppID, r.Actor, action, targetMovement, m.ID.String()).With(nil, view)); err != nil {
			return err
		}
		return post(ctx, tx)
	})
	if err != nil {
		created = false
	}
	return created, err
}

// existing returns the movement an earlier request with the same key made, refusing a key reused for a different request.
func (s *Service) existing(ctx context.Context, key string, r Request) (model.Movement, bool, error) {
	m, err := readMovement(ctx, s.db, key, r)
	if errors.Is(err, store.ErrNotFound) {
		return model.Movement{}, false, nil
	}
	return m, err == nil, err
}

// readMovement reads a movement by its idempotency key and checks it matches the request.
func readMovement(ctx context.Context, db bun.IDB, key string, r Request) (model.Movement, error) {
	var m model.Movement
	if err := db.NewSelect().Model(&m).Where("idempotency_key = ?", key).Scan(ctx); err != nil {
		return model.Movement{}, store.Wrap(err)
	}
	venue, err := movementVenue(ctx, db, m)
	if err != nil {
		return model.Movement{}, err
	}
	if m.Amount.Cmp(r.Amount) != 0 || m.CustomerID == nil || *m.CustomerID != r.CustomerID || venue != r.venue() {
		return model.Movement{}, httperror.Conflict("this Idempotency-Key was already used for a different request").Wrap(ledger.ErrKeyReused)
	}
	return m, nil
}

// movementVenue returns the venue of the account a customer movement funds or returns from.
func movementVenue(ctx context.Context, db bun.IDB, m model.Movement) (string, error) {
	id := m.ToVenueAccountID
	if id == nil {
		id = m.FromVenueAccountID
	}
	if id == nil || m.AppID == nil {
		return "", nil
	}
	var venue string
	err := db.NewSelect().Table("venue_account").Column("venue").Where("app_id = ?", *m.AppID).Where("id = ?", *id).Scan(ctx, &venue)
	if err != nil {
		return "", fmt.Errorf("allocation: read movement venue: %w", err)
	}
	return venue, nil
}

// short turns an insufficient-funds refusal into a transient 402 that tells the business its treasury balance; nothing was written, so the same key is checked again once the treasury is funded.
func (s *Service) short(ctx context.Context, appID int, cause error) error {
	balance := model.NewAmount(0)
	var acc model.LedgerAccount
	err := s.db.NewSelect().Model(&acc).Where("kind = ?", ledger.AccountBusinessTreasury).Where("app_id = ?", appID).Where("unit = ?", unitUSDC).Scan(ctx)
	if err == nil {
		if b, err := ledger.Balance(ctx, s.db, acc.ID); err == nil {
			balance = b
		}
	}
	return httperror.New(402, httpapi.CodeInsufficientFunds, "treasury balance is "+balance.String()+", too small for this allocation and its fees").AsTransient().Wrap(cause)
}

// tillAsset returns the active till on a chain and the USDC asset there, or a 503 not_configured error when the chain has no active till yet.
func (s *Service) tillAsset(ctx context.Context, chain string) (tillAsset, error) {
	var out tillAsset
	err := s.db.NewSelect().Model(&out.till).
		Where("role = ?", roleTill).Where("chain_id = ?", chain).Where("status = 'active'").
		Order("id").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return tillAsset{}, httpapi.NotConfigured(ErrNoTill)
	}
	if err != nil {
		return tillAsset{}, fmt.Errorf("allocation: read the till on %s: %w", chain, err)
	}
	err = s.db.NewSelect().Model(&out.asset).
		Where("chain_id = ?", chain).Where("unit = ?", unitUSDC).Where("status = 'active'").
		Limit(1).Scan(ctx)
	if err != nil {
		return tillAsset{}, fmt.Errorf("allocation: read USDC on %s: %w", chain, err)
	}
	return out, nil
}

// venueAccount returns the customer's account on a venue.
func venueAccount(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, venue string) (model.VenueAccount, error) {
	var va model.VenueAccount
	err := db.NewSelect().Model(&va).
		Where("app_id = ?", appID).Where("customer_id = ?", customerID).Where("venue = ?", venue).Scan(ctx)
	if err != nil {
		return model.VenueAccount{}, errors.Join(httperror.Unprocessable("the customer has no "+venue+" account to take money from"), ErrNoVenueAccount, err)
	}
	return va, nil
}

// ownerAccounts returns the business treasury and the customer's balance account, creating them if needed.
func ownerAccounts(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID) (model.LedgerAccount, model.LedgerAccount, error) {
	treasury, err := ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: unitUSDC, AppID: &appID})
	if err != nil {
		return model.LedgerAccount{}, model.LedgerAccount{}, err
	}
	balance, err := ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: unitUSDC, AppID: &appID, CustomerID: &customerID})
	return treasury, balance, err
}

// transfer builds a two-line post: debit one account, credit the other.
func transfer(kind string, appID int, customerID uuid.UUID, key string, debit, credit model.LedgerAccount, amount model.Amount) ledger.PostRequest {
	return ledger.PostRequest{
		Kind: kind, AppID: &appID, CustomerID: &customerID, IdempotencyKey: key,
		Entries: []ledger.Entry{
			{AccountID: debit.ID, Direction: ledger.Debit, Amount: amount},
			{AccountID: credit.ID, Direction: ledger.Credit, Amount: amount},
		},
	}
}

// ActivationFee is Hyperliquid's one-time 1 USDC fee for a new account, in the asset's base units.
func ActivationFee(asset model.Asset) model.Amount {
	one := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(asset.Decimals)), nil)
	return model.MustAmount(one.String())
}

// chargeActivationFee recharges the activation fee to the business once per venue account, when it is first funded.
func chargeActivationFee(ctx context.Context, tx bun.Tx, appID int, venueAccountID uuid.UUID, treasury model.LedgerAccount, fee model.Amount) error {
	revenue, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountPlatformRevenue, Unit: unitUSDC})
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindFeeCharge, AppID: &appID, IdempotencyKey: ledger.Key(ledger.KindFeeCharge, activationRef, venueAccountID),
		Rate: ledger.Ptr(decimal.NewFromInt(1)), RateSource: rateSourceSameUnit,
		Entries: []ledger.Entry{
			{AccountID: treasury.ID, Direction: ledger.Debit, Amount: fee},
			{AccountID: revenue.ID, Direction: ledger.Credit, Amount: fee},
		},
	})
	return err
}

// validate refuses a missing key, a non-positive amount, a missing customer or an unknown venue.
func validate(r Request) error {
	switch {
	case r.venue() != venueHyperliquid && !provisioning.IsSolanaVenue(r.venue()):
		return httperror.Unprocessable("venue must be hyperliquid, " + strings.Join(provisioning.SolanaVenues, ", "))
	case r.IdempotencyKey == "":
		return httperror.BadRequest("an Idempotency-Key header is required")
	case r.Amount.Sign() <= 0:
		return httperror.Unprocessable("amount must be a positive whole number of base units")
	case r.CustomerID == uuid.Nil:
		return httperror.NotFound("customer not found")
	}
	return nil
}

// venue returns the request's venue, Hyperliquid when none is given.
func (r Request) venue() string {
	if r.Venue == "" {
		return venueHyperliquid
	}
	return r.Venue
}

// movementKey builds a movement's idempotency key from the kind, the app, the customer and the caller's key.
func movementKey(kind string, r Request) string {
	return ledger.Key(kind, r.AppID, r.CustomerID, r.IdempotencyKey)
}
