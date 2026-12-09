// Package payout holds the payout rules shared by the API and the workers. Destinations are checked and normalised
// before they are saved, and a repeat of the same address or bank reference returns the saved one. A payout is written
// and its amount held in the ledger in one transaction, the post last; ledger keys come from the payout id, so retries
// repost nothing.
package payout

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fiat"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the destination kinds, payout statuses and the outbox topics this package sends.
const (
	kindBank             = "bank"
	kindUSDC             = "usdc"
	statusRequested      = "requested"
	statusHeld           = "held"
	statusSending        = "sending"
	statusCompleted      = "completed"
	statusFailed         = "failed"
	statusCancelled      = "cancelled"
	actionCancel         = "payout.cancel"
	unitUSDC             = "USDC"
	TopicCompleted       = "payout.completed"
	TopicFailed          = "payout.failed"
	TopicDestinationNew  = "payout_destination.added"
	familyEVM            = "evm"
	familySolana         = "solana"
	targetPayout         = "payout"
	targetDestination    = "payout_destination"
	failureCancelled     = "cancelled"
	failureMovementError = "movement_failed"
)

var ErrDestinationUnusable = errors.New("payout: destination is not usable yet or was removed")

// closedStatuses are the payout statuses that end a payout.
var closedStatuses = map[string]bool{statusCompleted: true, statusFailed: true, statusCancelled: true}

// evmAddress and solanaAddress are the address shapes a USDC destination may have on each chain family.
var (
	evmAddress    = regexp.MustCompile(`^0x[0-9a-f]{40}$`)
	solanaAddress = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`)
)

// Caller is who is asking: the app, the actor recorded in audit and the console user recorded as requester.
type Caller struct {
	AppID       int
	ActorType   string
	ActorID     string
	RequestedBy uuid.UUID
}

// ReserveQueue builds and stores the 2-of-3 reserve transaction for a queued reserve movement, for staff to sign,
// and withdraws it inside a cancel's transaction, refusing once staff have prepared it.
type ReserveQueue interface {
	Propose(ctx context.Context, mv model.Movement) error
	Withdraw(ctx context.Context, tx bun.IDB, payoutID uuid.UUID) error
}

// AllowanceReader says how much of a spending limit the till can still pull right now.
type AllowanceReader interface {
	Remaining(ctx context.Context, limit model.ReserveSpendingLimit) (model.Amount, error)
}

// Service holds the payout rules and what they need.
type Service struct {
	db        *bun.DB
	log       *zap.Logger
	providers map[string]fiat.Provider
	reserve   ReserveQueue
	allowance AllowanceReader
	fees      *fees.Service
}

// NewService returns the payout rules; allowance may be nil, in which case a limit's full amount counts as available,
// and fee holds the gas of every USDC payout before it is accepted.
func NewService(db *bun.DB, log *zap.Logger, providers map[string]fiat.Provider, reserve ReserveQueue, allowance AllowanceReader, fee *fees.Service) *Service {
	return &Service{db: db, log: log, providers: providers, reserve: reserve, allowance: allowance, fees: fee}
}

// actor returns the audit actor for a caller.
func (c Caller) actor() audit.Actor {
	return audit.Actor{Type: c.ActorType, ID: c.ActorID}
}

// systemActor is the audit actor for worker steps.
var systemActor = audit.Actor{Type: audit.ActorSystem, ID: "wallet-service"}

// CreateDestination saves a new payout destination, or returns the live one with the same address or bank reference; created says which.
func (s *Service) CreateDestination(ctx context.Context, who Caller, req destinationRequest) (model.PayoutDestination, bool, error) {
	row := model.PayoutDestination{AppID: who.AppID, Kind: req.Kind, Label: strings.TrimSpace(req.Label), RequestedBy: who.RequestedBy}
	if err := s.fillDestination(ctx, &row, req); err != nil {
		return row, false, err
	}
	created := false
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, destinationLockName(row)); err != nil {
			return err
		}
		found, ok, err := findLiveDestination(ctx, tx, who.AppID, row)
		if err != nil || ok {
			row = found
			return err
		}
		if err := insertDestination(ctx, tx, &row); err != nil {
			return err
		}
		created = true
		view := destinationView(row)
		if err := audit.Record(ctx, tx, audit.App(who.AppID, who.actor(), "payout_destination.create", targetDestination, row.ID.String()).With(nil, view)); err != nil {
			return err
		}
		return outbox.Enqueue(ctx, tx, who.AppID, TopicDestinationNew, row.ID.String(), view)
	})
	return row, created, err
}

// destinationLockName names the lock that lets only one replica at a time save a given destination for an app.
func destinationLockName(d model.PayoutDestination) string {
	if d.Kind == kindBank {
		return fmt.Sprintf("payout_destination:%d:bank:%s:%s", d.AppID, *d.Provider, *d.ProviderAccountRef)
	}
	return fmt.Sprintf("payout_destination:%d:usdc:%s:%s", d.AppID, *d.ChainID, *d.Address)
}

// fillDestination checks the request for its kind and copies the normalised fields onto the row.
func (s *Service) fillDestination(ctx context.Context, row *model.PayoutDestination, req destinationRequest) error {
	if req.Kind == kindBank {
		if req.Provider == "" || req.ProviderAccountRef == "" || req.ChainID != "" || req.Address != "" {
			return httperror.Unprocessable("a bank destination needs provider and provider_account_ref only")
		}
		if _, ok := s.providers[req.Provider]; !ok {
			return httperror.Unprocessable("unknown fiat provider")
		}
		row.Provider, row.ProviderAccountRef = &req.Provider, &req.ProviderAccountRef
		return nil
	}
	if req.ChainID == "" || req.Address == "" || req.Provider != "" || req.ProviderAccountRef != "" {
		return httperror.Unprocessable("a usdc destination needs chain_id and address only")
	}
	family, err := chainFamily(ctx, s.db, req.ChainID)
	if err != nil {
		return httperror.Unprocessable("unknown chain").Wrap(err)
	}
	addr := strings.TrimSpace(req.Address)
	switch family {
	case familyEVM:
		addr = strings.ToLower(addr)
		if !evmAddress.MatchString(addr) {
			return httperror.Unprocessable("address is not an EVM address")
		}
	case familySolana:
		if !solanaAddress.MatchString(addr) {
			return httperror.Unprocessable("address is not a Solana address")
		}
	default:
		return httperror.Unprocessable("payouts are only sent on EVM chains and Solana")
	}
	row.ChainID, row.Address = &req.ChainID, &addr
	return nil
}

// RemoveDestination marks a destination removed, refusing while a payout to it is still open; removing it again changes nothing.
func (s *Service) RemoveDestination(ctx context.Context, who Caller, id uuid.UUID) (model.PayoutDestination, error) {
	var row model.PayoutDestination
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		before, err := getDestination(ctx, tx, who.AppID, id)
		if err != nil {
			return err
		}
		if before.Status == "removed" {
			row = before
			return nil
		}
		open, err := openPayoutsTo(ctx, tx, who.AppID, id)
		if err != nil {
			return err
		}
		if open {
			return httperror.Conflict("this destination still has payouts being paid to it; wait for them to finish or cancel them, then remove it")
		}
		moved, err := removeDestination(ctx, tx, who.AppID, id, store.Now())
		if err != nil {
			return err
		}
		if row, err = getDestination(ctx, tx, who.AppID, id); err != nil || !moved {
			return err
		}
		return audit.Record(ctx, tx, audit.App(who.AppID, who.actor(), "payout_destination.remove", targetDestination, id.String()).
			With(destinationView(before), destinationView(row)))
	})
	return row, err
}

// Destination returns one of the app's destinations.
func (s *Service) Destination(ctx context.Context, appID int, id uuid.UUID) (model.PayoutDestination, error) {
	return getDestination(ctx, s.db, appID, id)
}

// Destinations returns one page of the app's destinations.
func (s *Service) Destinations(ctx context.Context, appID int, page store.Page) ([]model.PayoutDestination, error) {
	return listDestinations(ctx, s.db, appID, page)
}

// CheckDestination returns the destination if money may be sent to it now, activating it once its wait is over; call it again right before signing.
func CheckDestination(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (model.PayoutDestination, error) {
	if err := activateDestination(ctx, db, appID, id); err != nil {
		return model.PayoutDestination{}, err
	}
	row, err := getDestination(ctx, db, appID, id)
	if err != nil {
		return row, err
	}
	if row.Status != "active" {
		return row, httperror.Unprocessable("payout destination is not usable yet or was removed").Wrap(ErrDestinationUnusable)
	}
	return row, nil
}

// Create records a payout and holds its amount, or returns the payout already made with the same idempotency key; under the app's approval policy it also notes how many approvals the payout needs before it is sent.
func (s *Service) Create(ctx context.Context, who Caller, key string, req payoutRequest) (model.Payout, bool, error) {
	if req.Amount.Sign() <= 0 {
		return model.Payout{}, false, httperror.Unprocessable("amount must be a positive whole number of base units")
	}
	if key == "" || len(key) > 255 {
		return model.Payout{}, false, httperror.BadRequest("Idempotency-Key header is required")
	}
	var row model.Payout
	created := false
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		found, err := payoutByKey(ctx, tx, who.AppID, key)
		if err == nil {
			row = found
			return sameRequest(found, req)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		dest, err := CheckDestination(ctx, tx, who.AppID, req.DestinationID)
		if err != nil {
			return err
		}
		if err := checkAsset(ctx, tx, dest, req.AssetID); err != nil {
			return err
		}
		needed, err := approvalsNeeded(ctx, tx, who.AppID, req.AssetID, req.Amount)
		if err != nil {
			return err
		}
		row = model.Payout{
			AppID: who.AppID, ID: store.NewID(), PayoutDestinationID: dest.ID, Source: req.Source,
			AssetID: req.AssetID, Amount: req.Amount, IdempotencyKey: key, RequestedBy: who.RequestedBy,
			ApprovalsRequired: needed,
		}
		inserted, err := insertPayout(ctx, tx, &row)
		if err != nil {
			return err
		}
		if row, err = payoutByKey(ctx, tx, who.AppID, key); err != nil {
			return err
		}
		if !inserted {
			return sameRequest(row, req)
		}
		created = true
		if err := audit.Record(ctx, tx, audit.App(who.AppID, who.actor(), "payout.create", targetPayout, row.ID.String()).With(nil, payoutView(row))); err != nil {
			return err
		}
		if err := s.hold(ctx, tx, row); err != nil {
			return err
		}
		if err := s.holdFee(ctx, tx, row, dest); err != nil || needed == 0 {
			return err
		}
		return announceApproval(ctx, tx, row, TopicApprovalRequested, TopicApprovalRequestedEmail, nil)
	})
	return row, created, err
}

// holdFee sets the gas of a USDC payout aside from the business's treasury; a bank payout costs us no gas.
func (s *Service) holdFee(ctx context.Context, tx bun.IDB, p model.Payout, dest model.PayoutDestination) error {
	if dest.Kind == kindBank {
		return nil
	}
	return s.fees.HoldGas(ctx, tx, fees.Ref{AppID: p.AppID, PayoutID: &p.ID}, *dest.ChainID, fees.ActionUSDCTransfer)
}

// sameRequest refuses a reused idempotency key whose stored payout differs from the new request.
func sameRequest(p model.Payout, req payoutRequest) error {
	if p.PayoutDestinationID != req.DestinationID || p.Source != req.Source || p.AssetID != req.AssetID || p.Amount.Cmp(req.Amount) != 0 {
		return httperror.Conflict("idempotency key was already used for a different payout")
	}
	return nil
}

// checkAsset refuses an asset that is not USDC, or USDC on a different chain than a USDC destination.
func checkAsset(ctx context.Context, db bun.IDB, dest model.PayoutDestination, assetID int) error {
	asset, err := getAsset(ctx, db, assetID)
	if err != nil {
		return httperror.Unprocessable("unknown asset").Wrap(err)
	}
	if asset.Unit != unitUSDC || asset.Status != "active" {
		return httperror.Unprocessable("payouts are made in USDC only")
	}
	if dest.Kind == kindUSDC && (dest.ChainID == nil || *dest.ChainID != asset.ChainID) {
		return httperror.Unprocessable("asset must be USDC on the destination's chain")
	}
	return nil
}

// AssetFor returns the asset a payout to the destination is made in when none is named: USDC on a USDC destination's chain.
func (s *Service) AssetFor(ctx context.Context, appID int, destinationID uuid.UUID) (int, error) {
	dest, err := getDestination(ctx, s.db, appID, destinationID)
	if err != nil {
		return 0, err
	}
	if dest.Kind != kindUSDC || dest.ChainID == nil {
		return 0, httperror.Unprocessable("asset_id is required for a bank payout")
	}
	asset, err := store.USDC(ctx, s.db, *dest.ChainID)
	if err != nil {
		return 0, httperror.Unprocessable("USDC is not available on the destination's chain").Wrap(err)
	}
	return asset.ID, nil
}

// Payout returns one of the app's payouts.
func (s *Service) Payout(ctx context.Context, appID int, id uuid.UUID) (model.Payout, error) {
	return getPayout(ctx, s.db, appID, id)
}

// Payouts returns one page of the app's payouts.
func (s *Service) Payouts(ctx context.Context, appID int, page store.Page) ([]model.Payout, error) {
	return listPayouts(ctx, s.db, PayoutFilter{AppID: &appID}, page)
}

// StaffPayouts returns one page of every business's payouts matching f, newest first.
func (s *Service) StaffPayouts(ctx context.Context, f PayoutFilter, page store.Page) ([]model.Payout, error) {
	return listPayouts(ctx, s.db, f, page)
}

// StaffPayout returns one payout of any business.
func (s *Service) StaffPayout(ctx context.Context, id uuid.UUID) (model.Payout, error) {
	return payoutByID(ctx, s.db, id)
}

// StaffViews returns the given payouts of any businesses with their approvals and reserve signing progress, in the same order.
func (s *Service) StaffViews(ctx context.Context, payouts []model.Payout) ([]StaffPayoutView, error) {
	byApp := map[int][]model.Payout{}
	for _, p := range payouts {
		byApp[p.AppID] = append(byApp[p.AppID], p)
	}
	views := make(map[uuid.UUID]ApprovalView, len(payouts))
	for appID, group := range byApp {
		appViews, err := s.approvalViews(ctx, appID, group)
		if err != nil {
			return nil, err
		}
		for _, v := range appViews {
			views[v.ID] = v
		}
	}
	out := make([]StaffPayoutView, 0, len(payouts))
	for _, p := range payouts {
		out = append(out, StaffPayoutView{ApprovalView: views[p.ID], AppID: p.AppID})
	}
	return out, nil
}

// sourceAccount returns the treasury or fee revenue account the payout is paid from.
func sourceAccount(ctx context.Context, db bun.IDB, p model.Payout) (model.LedgerAccount, error) {
	kind := ledger.AccountBusinessTreasury
	if p.Source == ledger.HoldFromFeeIncome {
		kind = ledger.AccountBusinessFeeRevenue
	}
	return ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: kind, Unit: unitUSDC, AppID: &p.AppID})
}

// heldAccount returns the account holding the payout's amount while it is in flight.
func heldAccount(ctx context.Context, db bun.IDB, p model.Payout) (model.LedgerAccount, error) {
	return ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountBusinessPayoutHeld, Unit: unitUSDC, AppID: &p.AppID, HoldSource: &p.Source})
}

// walletAccount returns the ledger account for one asset in one of our platform wallets.
func walletAccount(ctx context.Context, db bun.IDB, walletID uuid.UUID, assetID int) (model.LedgerAccount, error) {
	return ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: unitUSDC, AssetID: &assetID, PlatformWalletID: &walletID})
}

// hold moves the payout's amount from its source into the held account.
func (s *Service) hold(ctx context.Context, tx bun.IDB, p model.Payout) error {
	src, err := sourceAccount(ctx, tx, p)
	if err != nil {
		return err
	}
	held, err := heldAccount(ctx, tx, p)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindPayoutHold, AppID: &p.AppID, PayoutID: &p.ID, IdempotencyKey: ledger.Key(ledger.KindPayoutHold, p.ID),
		ActorType: ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: src.ID, Direction: ledger.Debit, Amount: p.Amount},
			{AccountID: held.ID, Direction: ledger.Credit, Amount: p.Amount},
		},
	})
	return err
}

// release returns the held amount to the payout's source.
func release(ctx context.Context, tx bun.IDB, p model.Payout) error {
	src, err := sourceAccount(ctx, tx, p)
	if err != nil {
		return err
	}
	held, err := heldAccount(ctx, tx, p)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindPayoutRelease, AppID: &p.AppID, PayoutID: &p.ID, IdempotencyKey: ledger.Key(ledger.KindPayoutRelease, p.ID),
		ActorType: ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: held.ID, Direction: ledger.Debit, Amount: p.Amount},
			{AccountID: src.ID, Direction: ledger.Credit, Amount: p.Amount},
		},
	})
	return err
}

// complete records that the held amount left the given wallet.
func complete(ctx context.Context, tx bun.IDB, p model.Payout, walletID uuid.UUID, movementID *uuid.UUID) error {
	held, err := heldAccount(ctx, tx, p)
	if err != nil {
		return err
	}
	wallet, err := walletAccount(ctx, tx, walletID, p.AssetID)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindPayoutComplete, AppID: &p.AppID, PayoutID: &p.ID, MovementID: movementID,
		IdempotencyKey: ledger.Key(ledger.KindPayoutComplete, p.ID), ActorType: ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: held.ID, Direction: ledger.Debit, Amount: p.Amount},
			{AccountID: wallet.ID, Direction: ledger.Credit, Amount: p.Amount},
		},
	})
	return err
}

// finish closes a payout as completed or failed, emits its webhook and audits it; it does nothing if the payout is already closed.
func finish(ctx context.Context, tx bun.IDB, p model.Payout, to, topic, action string) (bool, error) {
	moved, err := setPayoutStatus(ctx, tx, p, to, statusRequested, statusHeld, statusSending)
	if err != nil || !moved {
		return false, err
	}
	after, err := getPayout(ctx, tx, p.AppID, p.ID)
	if err != nil {
		return false, err
	}
	view := payoutView(after)
	if err := audit.Record(ctx, tx, audit.App(p.AppID, systemActor, action, targetPayout, p.ID.String()).With(payoutView(p), view)); err != nil {
		return false, err
	}
	if topic != "" {
		if err := outbox.Enqueue(ctx, tx, p.AppID, topic, p.ID.String(), view); err != nil {
			return false, err
		}
	}
	return true, nil
}

// MovementCompleted closes the payout of a confirmed business_payout movement; call it in the transaction that completes the movement.
func (s *Service) MovementCompleted(ctx context.Context, tx bun.IDB, mv model.Movement) error {
	if mv.PayoutID == nil || mv.AppID == nil || mv.FromPlatformWalletID == nil {
		return fmt.Errorf("payout: movement %s is not a payout from a platform wallet", mv.ID)
	}
	p, err := getPayout(ctx, tx, *mv.AppID, *mv.PayoutID)
	if err != nil {
		return err
	}
	moved, err := finish(ctx, tx, p, statusCompleted, TopicCompleted, "payout.complete")
	if err != nil || !moved {
		return err
	}
	return complete(ctx, tx, p, *mv.FromPlatformWalletID, &mv.ID)
}

// MovementFailed fails the payout of a business_payout movement that will not be retried and releases its hold.
func (s *Service) MovementFailed(ctx context.Context, tx bun.IDB, mv model.Movement) error {
	if mv.PayoutID == nil || mv.AppID == nil {
		return fmt.Errorf("payout: movement %s is not a payout", mv.ID)
	}
	p, err := getPayout(ctx, tx, *mv.AppID, *mv.PayoutID)
	if err != nil {
		return err
	}
	return s.fail(ctx, tx, p, failureMovementError, statusFailed, TopicFailed)
}

// fail closes the payout with a code and gives the held amount back.
func (s *Service) fail(ctx context.Context, tx bun.IDB, p model.Payout, code, to, topic string) error {
	p.FailureCode = &code
	moved, err := finish(ctx, tx, p, to, topic, "payout."+to)
	if err != nil || !moved {
		return err
	}
	return release(ctx, tx, p)
}

// Cancel stops a payout that has not started sending, releases its hold and audits the staff member who asked; cancelling again does nothing.
func (s *Service) Cancel(ctx context.Context, appID int, id uuid.UUID, by audit.Actor) (model.Payout, error) {
	var row model.Payout
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		p, ok, err := lockPayout(ctx, tx, appID, id, statusRequested, statusHeld)
		if err != nil {
			return err
		}
		if !ok {
			if row, err = getPayout(ctx, tx, appID, id); err != nil || row.Status == statusCancelled {
				return err
			}
			return httperror.Conflict("payout is already being sent or is closed")
		}
		if err := s.reserve.Withdraw(ctx, tx, p.ID); err != nil {
			return err
		}
		if _, err := cancelQueuedMovement(ctx, tx, p); err != nil {
			return err
		}
		if live, err := liveMovement(ctx, tx, p); err != nil || live {
			return orConflict(err, "payout's reserve transaction is already being signed")
		}
		if err := s.fail(ctx, tx, p, failureCancelled, statusCancelled, TopicFailed); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.App(appID, by, actionCancel, targetPayout, id.String())); err != nil {
			return err
		}
		row, err = getPayout(ctx, tx, appID, id)
		return err
	})
	return row, err
}

// orConflict returns err, or a conflict with msg when err is nil.
func orConflict(err error, msg string) error {
	if err != nil {
		return err
	}
	return httperror.Conflict(msg)
}

// SettleFiat closes the bank payout paid through an outgoing fiat transfer: completed when ok, failed and released otherwise.
func (s *Service) SettleFiat(ctx context.Context, tx bun.IDB, ft model.FiatTransfer, ok bool, code string) error {
	p, err := payoutByFiatTransfer(ctx, tx, ft.AppID, ft.ID)
	if err != nil {
		return err
	}
	if !ok {
		return s.fail(ctx, tx, p, code, statusFailed, TopicFailed)
	}
	asset, err := getAsset(ctx, tx, p.AssetID)
	if err != nil {
		return err
	}
	reserve, found, err := activeWallet(ctx, tx, "reserve", asset.ChainID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("payout: no active reserve on %s to settle payout %s", asset.ChainID, p.ID)
	}
	moved, err := finish(ctx, tx, p, statusCompleted, TopicCompleted, "payout.complete")
	if err != nil || !moved {
		return err
	}
	return complete(ctx, tx, p, reserve.ID, nil)
}

// maxApprovals is the most open payouts the approvals list shows.
const maxApprovals = 200

// Approvals returns the app's open payouts, newest first, each with its people's decisions and how far its reserve transaction is through signing.
func (s *Service) Approvals(ctx context.Context, appID int) ([]ApprovalView, error) {
	payouts, err := openPayouts(ctx, s.db, appID, maxApprovals)
	if err != nil || len(payouts) == 0 {
		return []ApprovalView{}, err
	}
	return s.approvalViews(ctx, appID, payouts)
}

// approvalViews returns the given payouts of one app with their decisions and reserve signing progress, in the same order.
func (s *Service) approvalViews(ctx context.Context, appID int, payouts []model.Payout) ([]ApprovalView, error) {
	ids := make([]uuid.UUID, 0, len(payouts))
	for _, p := range payouts {
		ids = append(ids, p.ID)
	}
	proposals, err := payoutProposals(ctx, s.db, appID, ids)
	if err != nil {
		return nil, err
	}
	byPayout := make(map[uuid.UUID]proposalRow, len(proposals))
	proposalIDs := make([]uuid.UUID, 0, len(proposals))
	for _, p := range proposals {
		byPayout[p.PayoutID] = p
		proposalIDs = append(proposalIDs, p.ProposalID)
	}
	signatures := map[uuid.UUID]int{}
	if len(proposalIDs) > 0 {
		if signatures, err = signatureCounts(ctx, s.db, proposalIDs); err != nil {
			return nil, err
		}
	}
	decisions, err := payoutDecisions(ctx, s.db, appID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]ApprovalView, 0, len(payouts))
	for _, p := range payouts {
		view := ApprovalView{PayoutView: payoutView(p), RequestedBy: p.RequestedBy, AwaitingApproval: awaitsApproval(p), Decisions: []DecisionView{}}
		for _, d := range decisions {
			if d.PayoutID == p.ID {
				view.Decisions = append(view.Decisions, DecisionView{DecidedBy: d.ConsoleUserID, Decision: d.Decision, CreatedAt: d.CreatedAt})
			}
		}
		if proposal, ok := byPayout[p.ID]; ok {
			view.ProposalID = &proposal.ProposalID
			view.ProposalStatus = &proposal.Status
			view.Threshold = proposal.Threshold
			view.Signatures = signatures[proposal.ProposalID]
		}
		out = append(out, view)
	}
	return out, nil
}
