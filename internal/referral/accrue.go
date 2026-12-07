// The accrual worker. Each round, for every business whose program is on, it finds links that earned a reward they
// do not have yet and records it under the business's advisory lock, cut to the caps; then it cancels the unpaid
// rewards of voided links. Candidates are read in pages by id, and the unique key on referral_reward means a
// replica recording the same reward first only makes this one skip it.

package referral

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// defaultBatch is how many candidates one query reads at most, and refundKeys matches the allocations that only
// give back a failed deallocation, which are not deposits.
const (
	defaultBatch = 100
	refundKeys   = "allocate:release:%"
)

// bonusColumn names the settings and code column that switches each fixed bonus on.
var bonusColumn = map[string]string{
	TriggerSignup:  "signup_bonus_usd",
	TriggerDeposit: "deposit_bonus_usd",
	TriggerTrade:   "trade_bonus_usd",
}

// eventCheck is the condition a link's referee must meet for each fixed bonus, on top of the link being active.
var eventCheck = map[string]string{
	TriggerSignup: "true",
	TriggerDeposit: `exists (select 1 from ledger_transaction t
		where t.app_id = r.app_id and t.customer_id = r.referee_customer_id and t.kind = 'allocate'
		  and t.idempotency_key not like 'allocate:release:%' and t.effective_at >= r.linked_at)`,
	TriggerTrade: `exists (select 1 from ledger_transaction t
		where t.app_id = r.app_id and t.customer_id = r.referee_customer_id
		  and t.kind in ('trade_settlement','venue_fee','business_fee') and t.effective_at >= r.linked_at)`,
}

// Accruer records the rewards referral links earn.
type Accruer struct {
	db    *bun.DB
	log   *zap.Logger
	batch int
}

// NewAccruer returns an accruer working on db.
func NewAccruer(db *bun.DB, log *zap.Logger) *Accruer {
	if log == nil {
		log = zap.NewNop()
	}
	return &Accruer{db: db, log: log, batch: defaultBatch}
}

// grant is one reward about to be recorded: who gets it, for which event and how much before caps.
type grant struct {
	link      Link
	to        recipient
	trigger   string
	sourceRef string
	amount    model.Amount
}

// feeEvent is one business fee posted for a referee, with the link it belongs to.
type feeEvent struct {
	Link
	TxnID uuid.UUID `bun:"txn_id"`
}

// RunOnce records every reward earned since the last round and cancels the unpaid rewards of voided links; it
// returns how many rewards it recorded or cancelled.
func (a *Accruer) RunOnce(ctx context.Context) (int, error) {
	var apps []int
	if err := a.db.NewSelect().Table("referral").Distinct().Column("app_id").Order("app_id").Scan(ctx, &apps); err != nil {
		return 0, fmt.Errorf("referral: list apps: %w", err)
	}
	done := 0
	for _, appID := range apps {
		cur, found, err := inForce(ctx, a.db, appID)
		if err != nil {
			return done, err
		}
		if !found || !cur.Enabled {
			continue
		}
		for _, trigger := range []string{TriggerSignup, TriggerDeposit, TriggerTrade} {
			n, err := a.bonuses(ctx, cur, trigger)
			done += n
			if err != nil {
				return done, err
			}
		}
		n, err := a.feeShares(ctx, cur)
		done += n
		if err != nil {
			return done, err
		}
	}
	n, err := a.cancelVoided(ctx)
	return done + n, err
}

// bonuses records one fixed bonus for every active link that earned it and does not have it yet.
func (a *Accruer) bonuses(ctx context.Context, cur Settings, trigger string) (int, error) {
	done := 0
	after := uuid.Nil
	for {
		var links []Link
		err := a.db.NewRaw(`
			select r.app_id, r.id, r.referrer_customer_id, r.referee_customer_id, r.code_id, r.settings_version, r.status, r.linked_at
			from referral r
			join referral_settings s on s.app_id = r.app_id and s.version = r.settings_version
			join referral_code c on c.app_id = r.app_id and c.id = r.code_id
			where r.app_id = ? and r.status = 'active' and r.id > ?
			  and coalesce(c.?, s.?) > 0
			  and not exists (select 1 from referral_reward w where w.app_id = r.app_id and w.referral_id = r.id and w.trigger = ?)
			  and `+eventCheck[trigger]+`
			order by r.id
			limit ?`,
			cur.AppID, after, bun.Ident(bonusColumn[trigger]), bun.Ident(bonusColumn[trigger]), trigger, a.batch).Scan(ctx, &links)
		if err != nil {
			return done, fmt.Errorf("referral: list %s candidates: %w", trigger, err)
		}
		for _, l := range links {
			after = l.ID
			n, err := a.bonus(ctx, cur, l, trigger)
			done += n
			if err != nil {
				return done, err
			}
		}
		if len(links) < a.batch {
			return done, nil
		}
	}
}

// bonus records a link's fixed bonus for one trigger, for each recipient the settings name.
func (a *Accruer) bonus(ctx context.Context, cur Settings, l Link, trigger string) (int, error) {
	t, err := termsOf(ctx, a.db, l)
	if err != nil {
		return 0, err
	}
	if trigger == TriggerDeposit {
		ok, err := depositedAtLeast(ctx, a.db, l, baseUnits(t.settings.DepositBonusMinUSD))
		if err != nil || !ok {
			return 0, err
		}
	}
	var grants []grant
	for _, to := range t.recipients(l) {
		grants = append(grants, grant{link: l, to: to, trigger: trigger, sourceRef: l.ID.String(), amount: t.bonus(trigger)})
	}
	return a.record(ctx, cur, grants)
}

// depositedAtLeast reports whether the referee was allocated at least min in one allocation after the link was made.
func depositedAtLeast(ctx context.Context, db bun.IDB, l Link, min model.Amount) (bool, error) {
	n, err := db.NewSelect().TableExpr("ledger_transaction AS t").
		Join("JOIN ledger_entry AS e ON e.ledger_transaction_id = t.id").
		Join("JOIN ledger_account AS a ON a.id = e.ledger_account_id").
		Where("t.app_id = ?", l.AppID).Where("t.customer_id = ?", l.RefereeCustomerID).
		Where("t.kind = ?", ledger.KindAllocate).Where("t.effective_at >= ?", l.LinkedAt).
		Where("t.idempotency_key NOT LIKE ?", refundKeys).
		Where("a.kind = ?", ledger.AccountCustomerBalance).Where("e.direction = ?", ledger.Credit).
		Where("e.amount >= ?", min).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("referral: check deposits: %w", err)
	}
	return n > 0, nil
}

// feeShares records the referrer's share of every business fee posted for a referee inside the share window.
func (a *Accruer) feeShares(ctx context.Context, cur Settings) (int, error) {
	done := 0
	after := int64(0)
	for {
		var events []struct {
			feeEvent
			Seq int64 `bun:"seq"`
		}
		err := a.db.NewRaw(`
			select r.app_id, r.id, r.referrer_customer_id, r.referee_customer_id, r.code_id, r.settings_version, r.status,
			       r.linked_at, t.id as txn_id, t.seq
			from ledger_transaction t
			join referral r on r.app_id = t.app_id and r.referee_customer_id = t.customer_id
			join referral_settings s on s.app_id = r.app_id and s.version = r.settings_version
			join referral_code c on c.app_id = r.app_id and c.id = r.code_id
			where t.app_id = ? and t.kind = 'business_fee' and t.seq > ?
			  and r.status = 'active'
			  and coalesce(c.fee_share_pct, s.fee_share_pct) > 0
			  and t.effective_at >= r.linked_at
			  and (s.fee_share_days is null or t.effective_at < r.linked_at + make_interval(days => s.fee_share_days))
			  and not exists (select 1 from referral_reward w
			                  where w.app_id = r.app_id and w.referral_id = r.id and w.trigger = 'fee_share' and w.source_ref = t.id::text)
			order by t.seq
			limit ?`, cur.AppID, after, a.batch).Scan(ctx, &events)
		if err != nil {
			return done, fmt.Errorf("referral: list fee share candidates: %w", err)
		}
		for _, e := range events {
			after = e.Seq
			n, err := a.feeShare(ctx, cur, e.feeEvent)
			done += n
			if err != nil {
				return done, err
			}
		}
		if len(events) < a.batch {
			return done, nil
		}
	}
}

// feeShare records the referrer's share of one business fee.
func (a *Accruer) feeShare(ctx context.Context, cur Settings, e feeEvent) (int, error) {
	t, err := termsOf(ctx, a.db, e.Link)
	if err != nil {
		return 0, err
	}
	fee, err := businessFee(ctx, a.db, e.TxnID)
	if err != nil {
		return 0, err
	}
	g := grant{
		link: e.Link, to: recipient{e.ReferrerCustomerID, RoleReferrer}, trigger: TriggerFeeShare,
		sourceRef: e.TxnID.String(), amount: t.share(fee),
	}
	return a.record(ctx, cur, []grant{g})
}

// businessFee returns what one business_fee transaction credited to the business's fee revenue.
func businessFee(ctx context.Context, db bun.IDB, txnID uuid.UUID) (model.Amount, error) {
	var fee model.Amount
	err := db.NewSelect().TableExpr("ledger_entry AS e").
		Join("JOIN ledger_account AS a ON a.id = e.ledger_account_id").
		ColumnExpr("coalesce(sum(e.amount), 0)").
		Where("e.ledger_transaction_id = ?", txnID).
		Where("a.kind = ?", ledger.AccountBusinessFeeRevenue).Where("e.direction = ?", ledger.Credit).
		Scan(ctx, &fee)
	if err != nil {
		return model.Amount{}, fmt.Errorf("referral: read business fee: %w", err)
	}
	return fee, nil
}

// record writes the grants under the business's advisory lock, cutting each to what the caps leave, and returns
// how many rows it added; a grant already recorded is skipped.
func (a *Accruer) record(ctx context.Context, cur Settings, grants []grant) (int, error) {
	added := 0
	err := store.InTx(ctx, a.db, func(ctx context.Context, tx bun.Tx) error {
		added = 0
		if err := lock.AdvisoryXact(ctx, tx, appLock(cur.AppID)); err != nil {
			return err
		}
		for _, g := range grants {
			row, err := a.capped(ctx, tx, cur, g)
			if err != nil {
				return err
			}
			res, err := tx.NewInsert().Model(&row).
				On("conflict (app_id, referral_id, recipient_customer_id, trigger, source_ref) do nothing").Exec(ctx)
			if err != nil {
				return store.Wrap(err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			}
		}
		return nil
	})
	return added, err
}

// capped builds the reward row for a grant, cut to what the business's monthly cap and the referrer's lifetime cap leave.
func (a *Accruer) capped(ctx context.Context, tx bun.Tx, cur Settings, g grant) (Reward, error) {
	row := Reward{
		AppID: cur.AppID, ReferralID: g.link.ID, RecipientCustomerID: g.to.customerID, RecipientRole: g.to.role,
		Trigger: g.trigger, SourceRef: g.sourceRef, Amount: g.amount, SettingsVersion: g.link.SettingsVersion,
		Status: StatusPending, HoldUntil: time.Now().Add(time.Duration(cur.HoldDays) * 24 * time.Hour),
	}
	left := g.amount
	if cur.AppMonthlyCapUSD != nil {
		used, err := sumRewards(ctx, tx, tx.NewSelect().Where("app_id = ?", cur.AppID).
			Where("created_at >= date_trunc('month', now(), 'UTC')"))
		if err != nil {
			return Reward{}, err
		}
		left = least(left, baseUnits(cur.AppMonthlyCapUSD).Sub(used))
	}
	if g.to.role == RoleReferrer && cur.ReferrerCapUSD != nil {
		used, err := sumRewards(ctx, tx, tx.NewSelect().Where("app_id = ?", cur.AppID).
			Where("recipient_customer_id = ?", g.to.customerID).Where("recipient_role = ?", RoleReferrer))
		if err != nil {
			return Reward{}, err
		}
		left = least(left, baseUnits(cur.ReferrerCapUSD).Sub(used))
	}
	if left.Sign() < 0 {
		left = model.NewAmount(0)
	}
	if left.Cmp(g.amount) < 0 {
		row.CappedFrom, row.Amount = &g.amount, left
	}
	switch {
	case row.Amount.Sign() > 0:
	case row.CappedFrom != nil:
		cancel(&row, reasonCap, systemActorID)
	default:
		cancel(&row, reasonTooSmall, systemActorID)
	}
	return row, nil
}

// sumRewards adds up the amounts of the rewards a query selects that are not cancelled.
func sumRewards(ctx context.Context, tx bun.Tx, q *bun.SelectQuery) (model.Amount, error) {
	var total model.Amount
	err := q.Model((*Reward)(nil)).ColumnExpr("coalesce(sum(amount), 0)").Where("status <> ?", StatusCancelled).Scan(ctx, &total)
	if err != nil {
		return model.Amount{}, fmt.Errorf("referral: sum rewards: %w", err)
	}
	return total, nil
}

// least returns the smaller of two amounts.
func least(x, y model.Amount) model.Amount {
	if y.Cmp(x) < 0 {
		return y
	}
	return x
}

// cancel marks a reward row cancelled for a reason, by whoever is named.
func cancel(w *Reward, reason, by string) {
	now := time.Now()
	w.Status, w.CancelledAt, w.CancelReason, w.CancelledBy = StatusCancelled, &now, &reason, &by
}

// cancelVoided cancels every unpaid reward of a voided link, sending each one's webhook, and returns how many.
func (a *Accruer) cancelVoided(ctx context.Context) (int, error) {
	var ids []uuid.UUID
	err := a.db.NewSelect().Model((*Reward)(nil)).Column("w.id").
		Join("JOIN referral AS r ON r.app_id = w.app_id AND r.id = w.referral_id").
		Where("r.status = ?", linkVoid).Where("w.status IN (?)", bun.In([]string{StatusPending, StatusPayable})).
		Order("w.id").Limit(int64(a.batch)).Scan(ctx, &ids)
	if err != nil {
		return 0, fmt.Errorf("referral: list voided rewards: %w", err)
	}
	done := 0
	for _, id := range ids {
		_, changed, err := cancelReward(ctx, a.db, cancelRequest{id: id, reason: reasonVoid, actor: systemActor, from: []string{StatusPending, StatusPayable}})
		if err != nil {
			return done, err
		}
		if changed {
			done++
		}
	}
	return done, nil
}

// cancelRequest names a reward to cancel, why, by whom, from which states, and optionally the business it must belong to.
type cancelRequest struct {
	id     uuid.UUID
	appID  int
	reason string
	actor  audit.Actor
	from   []string
}

// cancelReward cancels one reward if it is still in one of the given states, writing its webhook and audit event,
// and returns the reward as it now is and whether it changed it.
func cancelReward(ctx context.Context, db *bun.DB, r cancelRequest) (Reward, bool, error) {
	var w Reward
	changed := false
	err := store.InTx(ctx, db, func(ctx context.Context, tx bun.Tx) error {
		changed = false
		q := tx.NewSelect().Model(&w).Where("w.id = ?", r.id).For("UPDATE")
		if r.appID != 0 {
			q = q.Where("w.app_id = ?", r.appID)
		}
		if err := q.Scan(ctx); err != nil {
			return store.Wrap(err)
		}
		if !slices.Contains(r.from, w.Status) {
			return nil
		}
		before := w
		cancel(&w, r.reason, r.actor.ID)
		_, err := tx.NewUpdate().Model(&w).Column("status", "cancelled_at", "cancel_reason", "cancelled_by").
			Set("updated_at = now()").WherePK().Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		changed = true
		return announce(ctx, tx, w, TopicCancelled, ActionCancelled, r.actor, &before)
	})
	return w, changed, err
}

// appLock names the advisory lock a business's rewards are recorded under.
func appLock(appID int) string {
	return "referral:app:" + strconv.Itoa(appID)
}
