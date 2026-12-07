// Signs a customer's Hyperliquid trading actions with their own Privy wallet, for the routing service: the app's
// signing rate is taken, the action must be a trade within the business's rules (tradelimits.go), the business not
// paused, the customer, wallet and account live with no open reconciliation mismatch. Privy sees only a hash of the
// action, so these checks are the only barrier. An order must carry exactly the customer's builder and fee (builderfee.go). One intent per customer and nonce, under its advisory lock, replays
// the stored signature on a retry and refuses the nonce for a different action; the signature is checked. An opening
// order's daily turnover check, signature and record run under the customer's turnover lock (tradelimits.go).

package signing

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// These are the names a trade signature's intent is written with.
const (
	opSignTrade    = "sign_hyperliquid_trade"
	venueHL        = "hyperliquid"
	targetVenueAcc = "venue_account"
)

var ErrCustomerNotActive = errors.New("signing: customer is not active")

var ErrNoTradingAccount = errors.New("signing: customer has no live venue account and wallet")

// TradeBuilder checks a packed trading action and builds the message the customer's wallet signs for it.
type TradeBuilder interface {
	TradeAction(packed []byte, nonce int64, now time.Time) (hyperliquid.TradeAction, error)
}

// TradeRequest is one trading action to sign for a business's customer.
type TradeRequest struct {
	AppID      int
	CustomerID uuid.UUID
	Action     []byte
	Nonce      int64
}

// TradeSignature is the customer's signature over a trading action, with the account that made it.
type TradeSignature struct {
	Account   string
	Type      string
	Nonce     int64
	Signature hyperliquid.Signature
}

// TradeSigner signs customers' trading actions through Privy, once they pass the business's trading rules.
type TradeSigner struct {
	db     *bun.DB
	privy  Privy
	hl     TradeBuilder
	limits *TradeLimits
	now    func() time.Time
	rec    *Recorder
}

// NewTradeSigner returns a TradeSigner checking every action against limits; db must connect as a uf_app member and now may be nil for the clock.
func NewTradeSigner(db *bun.DB, api Privy, hl TradeBuilder, limits *TradeLimits, now func() time.Time) *TradeSigner {
	if now == nil {
		now = time.Now
	}
	return &TradeSigner{db: db, privy: api, hl: hl, limits: limits, now: now, rec: NewRecorder(db)}
}

// tradeIntent is what the intent row records for one trade signature: the nonce and the hash of the action.
type tradeIntent struct {
	Nonce        int64  `json:"nonce"`
	Type         string `json:"type"`
	ConnectionID string `json:"connection_id"`
}

// Sign checks the action and the customer and returns the customer's signature, the same one again on a retry.
func (s *TradeSigner) Sign(ctx context.Context, req TradeRequest) (TradeSignature, error) {
	if err := s.limits.Allow(ctx, req.AppID); err != nil {
		return TradeSignature{}, err
	}
	ctx = WithMeta(ctx, s.meta(ctx, req))
	action, err := s.hl.TradeAction(req.Action, req.Nonce, s.now())
	if err != nil {
		w := walletRef{Kind: ownerCustomer, AppID: &req.AppID, CustomerID: &req.CustomerID}
		return TradeSignature{}, errors.Join(err, s.rec.refuse(ctx, w, signed{purpose: PurposeTrade, hash: digest(req.Action)}, err))
	}
	in := providercall.Intent{
		AppID: &req.AppID, Provider: providercall.ProviderPrivy, Operation: opSignTrade,
		IdempotencyKey: "hl_trade_" + req.CustomerID.String() + "_" + strconv.FormatInt(req.Nonce, 10),
		Request:        tradeIntent{Nonce: req.Nonce, Type: action.Type, ConnectionID: action.ConnectionID},
		TargetType:     targetVenueAcc,
	}
	var out TradeSignature
	err = lock.Advisory(ctx, s.db, providercall.LockName(in), func(ctx context.Context) error {
		var err error
		out, err = s.sign(ctx, req, in, action)
		return err
	})
	return out, err
}

// sign does the work of Sign while the intent's lock is held.
func (s *TradeSigner) sign(ctx context.Context, req TradeRequest, in providercall.Intent, action hyperliquid.TradeAction) (TradeSignature, error) {
	m := metaOf(ctx)
	m.Turnover = tradeTurnover(action)
	ctx = WithMeta(ctx, m)
	what := signed{purpose: PurposeTrade, hash: digest(action.TypedData), summary: tradeSummary(action)}
	w := walletRef{Kind: ownerCustomer, AppID: &req.AppID, CustomerID: &req.CustomerID, ChainID: ledger.Ptr(seed.ChainHyperCore)}
	wallet, venue, tier, err := tradingAccount(ctx, s.db, req.AppID, req.CustomerID, hyperliquidAccount)
	if err == nil {
		w.Address = strings.ToLower(wallet.Address)
		err = s.limits.Check(ctx, req.AppID, tier, wallet.Address, action)
	}
	if err == nil {
		var terms BuilderTerms
		terms, err = CustomerBuilderTerms(ctx, s.db, req.AppID, req.CustomerID, venue.ID, s.now())
		if err == nil {
			err = s.limits.CheckBuilder(ctx, wallet.Address, action, terms)
		}
	}
	if err != nil {
		return TradeSignature{}, errors.Join(err, s.rec.refuse(ctx, w, what, err))
	}
	in.TargetID = &venue.ID
	var out TradeSignature
	refuse := func(err error) error { return s.rec.refuse(ctx, w, what, err) }
	err = s.limits.withTurnover(ctx, s.db, in, req.CustomerID, m.Turnover, refuse, func(ctx context.Context) error {
		var err error
		out, err = s.signAndStore(ctx, in, wallet, w, action)
		return err
	})
	return out, err
}

// signAndStore returns the intent's stored signature, or has Privy sign the action, checks it and stores it.
func (s *TradeSigner) signAndStore(ctx context.Context, in providercall.Intent, wallet model.CustomerWallet, w walletRef, action hyperliquid.TradeAction) (TradeSignature, error) {
	row, err := providercall.Begin(ctx, s.db, in)
	if err != nil {
		return TradeSignature{}, err
	}
	out := TradeSignature{Account: wallet.Address, Type: action.Type, Nonce: action.Nonce}
	if row.Status == providercall.StatusSucceeded && row.ProviderRef != nil {
		raw, err := hexutil.Decode(*row.ProviderRef)
		if err != nil {
			return out, fmt.Errorf("signing: stored trade signature: %w", err)
		}
		out.Signature, err = hyperliquid.SplitSignature(raw)
		return out, err
	}
	m := metaOf(ctx)
	m.ProviderCallID = &row.ID
	ctx = WithMeta(ctx, m)
	signer := privySigner{api: s.privy, walletID: wallet.PrivyWalletID, key: fmt.Sprintf("%s-a%d", row.IdempotencyKey, row.Attempts), rec: s.rec, wallet: w}
	raw, err := signer.SignTypedData(ctx, wallet.Address, action.TypedData)
	if err == nil {
		err = checkTypedDataSigner(action.TypedData, raw, wallet.Address)
	}
	if err != nil {
		return out, errors.Join(err, providercall.MarkUnknown(ctx, s.db, row, err))
	}
	if err := providercall.MarkSucceeded(ctx, s.db, row, hexutil.Encode(raw)); err != nil {
		return out, err
	}
	out.Signature, err = hyperliquid.SplitSignature(raw)
	return out, err
}

// meta describes the trade signatures made for req, keeping the calling service the handler put on ctx.
func (s *TradeSigner) meta(ctx context.Context, req TradeRequest) Meta {
	m := metaOf(ctx)
	m.Purpose, m.AppID, m.CustomerID = PurposeTrade, &req.AppID, &req.CustomerID
	return m
}

// TradingAccount is the business and customer behind a Hyperliquid account and the builder terms its orders carry now.
type TradingAccount struct {
	AppID      int
	CustomerID uuid.UUID
	Builder    BuilderTerms
}

// TradingCustomer returns the business and customer whose Hyperliquid account is address, and its builder terms.
func (s *TradeSigner) TradingCustomer(ctx context.Context, address string) (TradingAccount, error) {
	var row model.VenueAccount
	err := s.db.NewSelect().Model(&row).Column("app_id", "id", "customer_id").
		Where("venue = ?", venueHL).Where("lower(account_address) = lower(?)", address).Scan(ctx)
	if err != nil {
		return TradingAccount{}, ErrNoTradingAccount
	}
	terms, err := CustomerBuilderTerms(ctx, s.db, row.AppID, row.CustomerID, row.ID, s.now())
	return TradingAccount{AppID: row.AppID, CustomerID: row.CustomerID, Builder: terms}, err
}

// accountKind names a venue, the wallet family that holds its account and the chain reconciliation checks it on.
type accountKind struct {
	venue  string
	family string
	chain  string
}

// hyperliquidAccount is a customer's Hyperliquid account, held by their EVM wallet and reconciled on HyperCore.
var hyperliquidAccount = accountKind{venue: venueHL, family: "evm", chain: seed.ChainHyperCore}

// sameAddress reports whether two addresses of the kind's wallet family are the same: EVM ignores case, Solana does not.
func (k accountKind) sameAddress(a, b string) bool {
	if k.family == "evm" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// tradingAccount returns the customer's live wallet, venue account and tier, refusing a paused business, an
// inactive customer, or an account reconciliation found out of step with the ledger.
func tradingAccount(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, kind accountKind) (model.CustomerWallet, model.VenueAccount, int16, error) {
	var wallet model.CustomerWallet
	var venue model.VenueAccount
	if err := checkAppNotPaused(ctx, db, &appID); err != nil {
		return wallet, venue, 0, err
	}
	var customer model.Customer
	if err := db.NewSelect().Model(&customer).Where("app_id = ?", appID).Where("id = ?", customerID).Scan(ctx); err != nil {
		return wallet, venue, 0, ErrNoTradingAccount
	}
	if customer.Status != "active" || customer.RiskState == "blocked" {
		return wallet, venue, 0, ErrCustomerNotActive
	}
	err := db.NewSelect().Model(&venue).
		Where("app_id = ?", appID).Where("customer_id = ?", customerID).Where("venue = ?", kind.venue).Scan(ctx)
	if err != nil {
		return wallet, venue, 0, ErrNoTradingAccount
	}
	err = db.NewSelect().Model(&wallet).
		Where("app_id = ?", appID).Where("customer_id = ?", customerID).
		Where("chain_family = ?", kind.family).Where("status = 'active'").Scan(ctx)
	if err != nil || !kind.sameAddress(wallet.Address, venue.AccountAddress) {
		return wallet, venue, 0, ErrNoTradingAccount
	}
	if err := checkNoMismatch(ctx, db, kind.chain, venue.AccountAddress); err != nil {
		return wallet, venue, 0, err
	}
	return wallet, venue, customer.Tier, nil
}
