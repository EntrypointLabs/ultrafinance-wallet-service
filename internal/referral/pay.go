// The pay worker and the completer that follows each reward's transfer. Each round takes the rewards whose hold is
// over and whose link is active; in business mode it releases them to the business, in auto mode it pays them as a
// funding of the recipient. A reward that cannot be paid waits in work_backoff; the first failure in a row of a
// short business also tells the business and staff.

package referral

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// backoffPrefix starts the work_backoff key of every reward the pay worker failed on.
const backoffPrefix = "referral_pay:"

var errTaken = errors.New("referral: reward changed while it was being paid")

// Funder pays a customer as an allocation would: it queues the transfer and runs the credit post in one transaction.
type Funder interface {
	Fund(ctx context.Context, r allocation.Request, action string, post allocation.CreditPost) (model.Movement, bool, error)
}

// Alerter tells staff about a reward the business cannot cover.
type Alerter interface {
	ReferralUnfunded(ctx context.Context, appID int, rewardID uuid.UUID, err error) error
}

// Payer pays rewards once their hold is over.
type Payer struct {
	db    *bun.DB
	fund  Funder
	alert Alerter
	log   *zap.Logger
	batch int
}

// NewPayer returns a payer that funds recipients through fund and tells staff through alert, which may be nil.
func NewPayer(db *bun.DB, fund Funder, alert Alerter, log *zap.Logger) *Payer {
	if log == nil {
		log = zap.NewNop()
	}
	return &Payer{db: db, fund: fund, alert: alert, log: log, batch: defaultBatch}
}

// RunOnce pays or releases up to one batch of rewards that are due and returns how many it settled.
func (p *Payer) RunOnce(ctx context.Context) (int, error) {
	var due []Reward
	q := p.db.NewSelect().Model(&due).
		Join("JOIN referral AS r ON r.app_id = w.app_id AND r.id = w.referral_id").
		Where("w.status IN (?)", bun.In([]string{StatusPending, StatusPayable})).
		Where("w.hold_until <= now()").Where("r.status = ?", linkActive)
	err := backoff.Ready(q, backoffPrefix, "w.id").Order("w.hold_until").Limit(int64(p.batch)).Scan(ctx)
	if err != nil {
		return 0, fmt.Errorf("referral: list due rewards: %w", err)
	}
	modes := map[int]string{}
	done := 0
	for _, w := range due {
		mode, ok := modes[w.AppID]
		if !ok {
			cur, found, err := inForce(ctx, p.db, w.AppID)
			if err != nil {
				return done, err
			}
			mode = ModeBusiness
			if found {
				mode = cur.PayoutMode
			}
			modes[w.AppID] = mode
		}
		settled, err := p.settle(ctx, w, mode)
		if err != nil {
			p.failed(ctx, w, err)
			continue
		}
		if settled {
			done++
			if err := backoff.Cleared(ctx, p.db, backoffPrefix+w.ID.String()); err != nil {
				return done, err
			}
		}
	}
	return done, nil
}

// settle releases or pays one reward and reports whether it did.
func (p *Payer) settle(ctx context.Context, w Reward, mode string) (bool, error) {
	if mode == ModeBusiness {
		return p.release(ctx, w)
	}
	return p.pay(ctx, w)
}

// release hands one reward to the business to pay itself, sending referral.reward.due.
func (p *Payer) release(ctx context.Context, w Reward) (bool, error) {
	changed := false
	err := store.InTx(ctx, p.db, func(ctx context.Context, tx bun.Tx) error {
		before := w
		now := time.Now()
		w.Status, w.ReleasedAt = StatusReleased, &now
		res, err := tx.NewUpdate().Model(&w).Column("status", "released_at").Set("updated_at = now()").WherePK().
			Where("status IN (?)", bun.In([]string{StatusPending, StatusPayable})).Exec(ctx)
		if err := store.Affected(res, err); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		changed = true
		return announce(ctx, tx, w, TopicDue, ActionReleased, systemActor, &before)
	})
	return changed, err
}

// pay funds the recipient with the reward: the movement, the referral_reward post and the reward's new status are
// written in one transaction, keyed by the reward and its attempt so a racing replica finds the first movement.
func (p *Payer) pay(ctx context.Context, w Reward) (bool, error) {
	req := allocation.Request{
		AppID: w.AppID, CustomerID: w.RecipientCustomerID, Amount: w.Amount, Actor: systemActor,
		IdempotencyKey: ledger.Key(targetReward, w.ID, w.PayAttempt),
	}
	_, created, err := p.fund.Fund(ctx, req, ActionPaid, func(ctx context.Context, tx bun.Tx, m model.Movement, treasury, balance model.LedgerAccount) error {
		return credit(ctx, tx, w, m, treasury, balance)
	})
	return created, err
}

// credit marks the reward paid by movement m and posts referral_reward: the business's fee revenue first, then its
// treasury, into the recipient's balance.
func credit(ctx context.Context, tx bun.Tx, w Reward, m model.Movement, treasury, balance model.LedgerAccount) error {
	res, err := tx.NewUpdate().Model((*Reward)(nil)).
		Set("status = ?", StatusPaid).Set("movement_id = ?", m.ID).Set("paid_at = now()").Set("updated_at = now()").
		Where("app_id = ?", w.AppID).Where("id = ?", w.ID).Where("pay_attempt = ?", w.PayAttempt).
		Where("status IN (?)", bun.In([]string{StatusPending, StatusPayable})).Exec(ctx)
	if err := store.Affected(res, err); err != nil {
		return errors.Join(errTaken, err)
	}
	revenue, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessFeeRevenue, Unit: unitUSDC, AppID: &w.AppID})
	if err != nil {
		return err
	}
	earned, err := ledger.Balance(ctx, tx, revenue.ID)
	if err != nil {
		return err
	}
	fromRevenue := least(earned, w.Amount)
	var entries []ledger.Entry
	if fromRevenue.Sign() > 0 {
		entries = append(entries, ledger.Entry{AccountID: revenue.ID, Direction: ledger.Debit, Amount: fromRevenue})
	}
	if rest := w.Amount.Sub(fromRevenue); rest.Sign() > 0 {
		entries = append(entries, ledger.Entry{AccountID: treasury.ID, Direction: ledger.Debit, Amount: rest})
	}
	entries = append(entries, ledger.Entry{AccountID: balance.ID, Direction: ledger.Credit, Amount: w.Amount})
	txnID, err := ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindReferralReward, AppID: &w.AppID, CustomerID: &w.RecipientCustomerID, MovementID: &m.ID,
		IdempotencyKey: ledger.Key(ledger.KindReferralReward, w.ID, w.PayAttempt), ActorType: ledger.ActorSystem, Entries: entries,
	})
	if err != nil {
		return err
	}
	_, err = tx.NewUpdate().Model((*Reward)(nil)).Set("ledger_transaction_id = ?", txnID).
		Where("app_id = ?", w.AppID).Where("id = ?", w.ID).Exec(ctx)
	return store.Wrap(err)
}

// failed records a reward the worker could not settle; the first failure in a row of a business that cannot cover
// it marks the reward payable and tells the business and staff once.
func (p *Payer) failed(ctx context.Context, w Reward, cause error) {
	p.log.Warn("referral reward not settled", zap.String("reward", w.ID.String()), zap.Error(cause))
	attempts, err := backoff.Failed(ctx, p.db, backoffPrefix+w.ID.String(), cause)
	if err != nil {
		p.log.Error("referral reward backoff not recorded", zap.Error(err))
		return
	}
	if !errors.Is(cause, ledger.ErrInsufficientFunds) || attempts > 1 {
		return
	}
	err = store.InTx(ctx, p.db, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*Reward)(nil)).Set("status = ?", StatusPayable).Set("updated_at = now()").
			Where("app_id = ?", w.AppID).Where("id = ?", w.ID).Where("status = ?", StatusPending).Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		w.Status = StatusPayable
		return outbox.Enqueue(ctx, tx, w.AppID, TopicUnfunded, w.ID.String(), webhookOf(w))
	})
	if err != nil {
		p.log.Error("referral reward not marked unfunded", zap.Error(err))
	}
	if p.alert != nil {
		if err := p.alert.ReferralUnfunded(ctx, w.AppID, w.ID, cause); err != nil {
			p.log.Error("referral unfunded alert not sent", zap.Error(err))
		}
	}
}

// FundCompleter finishes fund_customer movements: it runs the allocation completer and then, when the movement
// paid a referral reward, sends referral.reward.paid on success or puts the reward back to payable on failure.
type FundCompleter struct {
	Inner movement.Completer
}

// Completers returns the movement completers with the fund_customer one wrapped to follow referral rewards.
func Completers(inner map[string]movement.Completer) map[string]movement.Completer {
	out := make(map[string]movement.Completer, len(inner))
	for kind, c := range inner {
		out[kind] = c
	}
	if c, ok := inner[movement.KindFundCustomer]; ok {
		out[movement.KindFundCustomer] = FundCompleter{Inner: c}
	}
	return out
}

// Confirmed runs the allocation completer and sends referral.reward.paid for a reward this movement paid.
func (f FundCompleter) Confirmed(ctx context.Context, tx bun.Tx, m model.Movement) error {
	if err := f.Inner.Confirmed(ctx, tx, m); err != nil {
		return err
	}
	w, found, err := rewardOf(ctx, tx, m)
	if err != nil || !found {
		return err
	}
	return announce(ctx, tx, w, TopicPaid, "", systemActor, nil)
}

// Failed runs the allocation completer, which gives the money back to the treasury, and puts the reward back to
// payable with its next attempt number so the pay worker tries again.
func (f FundCompleter) Failed(ctx context.Context, tx bun.Tx, m model.Movement, code string) error {
	if err := f.Inner.Failed(ctx, tx, m, code); err != nil {
		return err
	}
	w, found, err := rewardOf(ctx, tx, m)
	if err != nil || !found {
		return err
	}
	_, err = tx.NewUpdate().Model((*Reward)(nil)).
		Set("status = ?", StatusPayable).Set("movement_id = NULL").Set("ledger_transaction_id = NULL").Set("paid_at = NULL").
		Set("pay_attempt = pay_attempt + 1").Set("updated_at = now()").
		Where("app_id = ?", w.AppID).Where("id = ?", w.ID).Where("movement_id = ?", m.ID).Exec(ctx)
	return store.Wrap(err)
}

// Refused runs the allocation completer's refusal; staff settle a refused movement by hand.
func (f FundCompleter) Refused(ctx context.Context, tx bun.Tx, m model.Movement) error {
	if s, ok := f.Inner.(movement.Stuck); ok {
		return s.Refused(ctx, tx, m)
	}
	return nil
}

// rewardOf returns the reward a movement paid, if it paid one.
func rewardOf(ctx context.Context, tx bun.Tx, m model.Movement) (Reward, bool, error) {
	var w Reward
	err := tx.NewSelect().Model(&w).Where("w.movement_id = ?", m.ID).Scan(ctx)
	if errors.Is(store.Wrap(err), store.ErrNotFound) {
		return Reward{}, false, nil
	}
	if err != nil {
		return Reward{}, false, fmt.Errorf("referral: read reward of movement: %w", err)
	}
	return w, true, nil
}
