// Holds a business's estimated fee in business_fee_held and settles the real fee against it. A hold belongs to
// a payout, or else to a movement; every step takes a transaction advisory lock on that reference and posts under
// a key built from its ids, so replicas racing on the same work post it once. A fee the business cannot cover is
// charged as far as it can be, then recorded as a fee.shortfall audit event and reported to staff.

package fees

import (
	"context"
	"errors"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These mark a fee that could not be charged in full: the audit action and target type of the record left behind.
const (
	ShortfallAction = "fee.shortfall"
	ShortfallTarget = "fee_charge"
	ReasonShortfall = "fee_shortfall"
)

// systemActor is who holds, charges and releases fees.
var systemActor = audit.Actor{Type: ledger.ActorSystem}

// Ref is what a hold belongs to: a payout when the movement pays one out, otherwise the movement itself.
type Ref struct {
	AppID      int
	MovementID *uuid.UUID
	PayoutID   *uuid.UUID
}

// RefOf returns the hold reference of a business movement, and false for a platform movement.
func RefOf(mv model.Movement) (Ref, bool) {
	if mv.AppID == nil {
		return Ref{}, false
	}
	if mv.PayoutID != nil {
		return Ref{AppID: *mv.AppID, PayoutID: mv.PayoutID}, true
	}
	return Ref{AppID: *mv.AppID, MovementID: &mv.ID}, true
}

// ID returns the payout or movement id the hold is keyed by.
func (r Ref) ID() uuid.UUID {
	if r.PayoutID != nil {
		return *r.PayoutID
	}
	return *r.MovementID
}

// Shortfall is a fee that could not be charged in full.
type Shortfall struct {
	AppID   int
	Kind    string
	Key     string
	Wanted  model.Amount
	Charged model.Amount
}

// Alerter tells staff about a fee shortfall.
type Alerter interface {
	FeeShortfall(ctx context.Context, s Shortfall) error
}

// Service holds and settles business fees.
type Service struct {
	alert    Alerter
	estimate *Estimator
	log      *zap.Logger
}

// NewService returns a fee service that reports shortfalls to alert; with no estimator every gas hold is refused.
func NewService(alert Alerter, estimate *Estimator, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{alert: alert, estimate: estimate, log: log}
}

// HoldGas estimates the gas of one action on a chain and holds it for ref. While no price source can price the coin
// it holds nothing and lets the movement go, since the gas is recorded and charged once a price exists; any other
// estimate failure refuses with ErrEstimateUnavailable.
func (s *Service) HoldGas(ctx context.Context, tx bun.IDB, ref Ref, chainID, action string) error {
	if s.estimate == nil {
		return fmt.Errorf("%w: no fee estimator is configured", ErrEstimateUnavailable)
	}
	amount, err := s.estimate.Gas(ctx, chainID, action)
	if errors.Is(err, ErrPriceUnavailable) {
		s.log.Warn("gas not held: no price yet, it is charged once priced", zap.Int("app", ref.AppID), zap.String("ref", ref.ID().String()), zap.String("chain", chainID))
		return nil
	}
	if err != nil {
		return err
	}
	return s.Hold(ctx, tx, ref, amount)
}

// Hold moves amount from the business's treasury into its fee hold for ref, once per ref; call it in the transaction
// that creates the payout or movement, and a short treasury refuses the whole request with ledger.ErrInsufficientFunds.
func (s *Service) Hold(ctx context.Context, tx bun.IDB, ref Ref, amount model.Amount) error {
	if amount.Sign() <= 0 {
		return nil
	}
	if err := lock.AdvisoryXact(ctx, tx, lockName(ref)); err != nil {
		return err
	}
	key := ledger.Key(ledger.KindFeeHold, ref.ID())
	if done, err := settled(ctx, tx, ref.AppID, key); err != nil || done {
		return err
	}
	treasury, held, err := accounts(ctx, tx, ref.AppID)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindFeeHold, AppID: &ref.AppID, MovementID: ref.MovementID, PayoutID: ref.PayoutID,
		IdempotencyKey: key, ActorType: ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: treasury.ID, Direction: ledger.Debit, Amount: amount},
			{AccountID: held.ID, Direction: ledger.Credit, Amount: amount},
		},
	})
	return err
}

// Charge is one real fee to settle: gas_charge or fee_charge, its key, its USDC amount and the price used.
type Charge struct {
	Kind       string
	Ref        Ref
	MovementID *uuid.UUID
	Key        string
	Amount     model.Amount
	Rate       decimal.Decimal
	RateSource string
}

// Settle charges a fee from the reference's hold first and the treasury for the rest; what neither covers is
// recorded as a shortfall and reported. It does nothing if the key was already charged or recorded as short.
func (s *Service) Settle(ctx context.Context, tx bun.IDB, c Charge) error {
	if c.Amount.Sign() <= 0 {
		return nil
	}
	if err := lock.AdvisoryXact(ctx, tx, lockName(c.Ref)); err != nil {
		return err
	}
	if done, err := settled(ctx, tx, c.Ref.AppID, c.Key); err != nil || done {
		return err
	}
	treasury, held, err := accounts(ctx, tx, c.Ref.AppID)
	if err != nil {
		return err
	}
	remaining, err := Remaining(ctx, tx, c.Ref, held.ID)
	if err != nil {
		return err
	}
	balance, err := ledger.Balance(ctx, tx, treasury.ID)
	if err != nil {
		return err
	}
	fromHold := minAmount(remaining, c.Amount)
	fromTreasury := minAmount(c.Amount.Sub(fromHold), positive(balance))
	charged := fromHold.Add(fromTreasury)
	if charged.Sign() > 0 {
		if err := s.post(ctx, tx, c, treasury, held, split{hold: fromHold, treasury: fromTreasury}, charged); err != nil {
			return err
		}
	}
	if charged.Cmp(c.Amount) == 0 {
		return nil
	}
	return s.short(ctx, tx, c, charged)
}

// split is how much of the charge comes from the hold and how much from the treasury.
type split struct{ hold, treasury model.Amount }

// post writes the charge: debit the hold and the treasury for their parts, credit our revenue with the total.
func (s *Service) post(ctx context.Context, tx bun.IDB, c Charge, treasury, held model.LedgerAccount, parts split, total model.Amount) error {
	revenue, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountPlatformRevenue, Unit: Unit})
	if err != nil {
		return err
	}
	entries := []ledger.Entry{{AccountID: revenue.ID, Direction: ledger.Credit, Amount: total}}
	if parts.hold.Sign() > 0 {
		entries = append(entries, ledger.Entry{AccountID: held.ID, Direction: ledger.Debit, Amount: parts.hold})
	}
	if parts.treasury.Sign() > 0 {
		entries = append(entries, ledger.Entry{AccountID: treasury.ID, Direction: ledger.Debit, Amount: parts.treasury})
	}
	req := ledger.PostRequest{
		Kind: c.Kind, AppID: &c.Ref.AppID, MovementID: c.MovementID, PayoutID: c.Ref.PayoutID, IdempotencyKey: c.Key,
		ActorType: ledger.ActorSystem, Rate: &c.Rate, RateSource: c.RateSource, Entries: entries,
	}
	if total.Cmp(c.Amount) != 0 {
		req.ReasonCode = ReasonShortfall
	}
	_, err = ledger.Post(ctx, tx, req)
	return err
}

// short records the part of a fee nobody paid as a fee.shortfall audit event and reports it to staff.
func (s *Service) short(ctx context.Context, tx bun.IDB, c Charge, charged model.Amount) error {
	gap := Shortfall{AppID: c.Ref.AppID, Kind: c.Kind, Key: c.Key, Wanted: c.Amount, Charged: charged}
	detail := map[string]string{"kind": c.Kind, "wanted": c.Amount.String(), "charged": charged.String(), "unpaid": c.Amount.Sub(charged).String()}
	if err := audit.Record(ctx, tx, audit.App(c.Ref.AppID, systemActor, ShortfallAction, ShortfallTarget, c.Key).With(nil, detail)); err != nil {
		return err
	}
	s.log.Error("business fee not fully charged", zap.Int("app", gap.AppID), zap.String("key", gap.Key),
		zap.Stringer("wanted", gap.Wanted), zap.Stringer("charged", gap.Charged))
	if s.alert == nil {
		return nil
	}
	return s.alert.FeeShortfall(ctx, gap)
}

// settled reports whether a key was already posted, or recorded as a shortfall.
func settled(ctx context.Context, db bun.IDB, appID int, key string) (bool, error) {
	n, err := db.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", key).Count(ctx)
	if err != nil || n > 0 {
		return n > 0, err
	}
	n, err = db.NewSelect().Table("audit_event").
		Where("scope_type = 'app'").Where("scope_id = ?", appID).
		Where("target_type = ?", ShortfallTarget).Where("target_id = ?", key).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("fees: look up shortfall %s: %w", key, err)
	}
	return n > 0, nil
}

// Remaining returns how much of ref's hold is still set aside: everything posted to the hold account under that payout or movement.
func Remaining(ctx context.Context, db bun.IDB, ref Ref, heldID uuid.UUID) (model.Amount, error) {
	q := db.NewSelect().
		ColumnExpr("coalesce(sum(case when e.direction = 'credit' then e.amount else -e.amount end), 0)").
		TableExpr("ledger_entry AS e").
		Join("JOIN ledger_transaction AS t ON t.id = e.ledger_transaction_id").
		Where("e.ledger_account_id = ?", heldID)
	if ref.PayoutID != nil {
		q = q.Where("t.payout_id = ?", *ref.PayoutID)
	} else {
		q = q.Where("t.movement_id = ?", *ref.MovementID).Where("t.payout_id is null")
	}
	var sum model.Amount
	if err := q.Scan(ctx, &sum); err != nil {
		return model.Amount{}, fmt.Errorf("fees: read hold of %s: %w", ref.ID(), err)
	}
	return sum, nil
}

// accounts returns the business's treasury and fee hold accounts, creating them if needed.
func accounts(ctx context.Context, db bun.IDB, appID int) (model.LedgerAccount, model.LedgerAccount, error) {
	treasury, err := ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: Unit, AppID: &appID})
	if err != nil {
		return model.LedgerAccount{}, model.LedgerAccount{}, err
	}
	held, err := ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountBusinessFeeHeld, Unit: Unit, AppID: &appID})
	return treasury, held, err
}

// lockName is the advisory lock that serialises every hold step of one reference.
func lockName(ref Ref) string {
	return "fees:" + ref.ID().String()
}

// minAmount returns the smaller of two amounts.
func minAmount(a, b model.Amount) model.Amount {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}

// positive returns a, or zero when a is negative.
func positive(a model.Amount) model.Amount {
	if a.Sign() < 0 {
		return model.NewAmount(0)
	}
	return a
}
