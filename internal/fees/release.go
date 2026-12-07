// Gives back what is left of a hold once its payout or movement is closed and every fee under it is settled.
// Each round pages through the payouts and movements that still have money in a fee hold account; each one is
// released under its advisory lock with a key built from its id, so replicas racing on it release it once.

package fees

import (
	"context"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// defaultBatch is how many holds one round looks at most.
const defaultBatch = 100

// Releaser returns finished holds to the treasury.
type Releaser struct {
	db    *bun.DB
	log   *zap.Logger
	batch int
	stuck HoldAlerter
}

// HoldAlerter tells staff about a hold whose release keeps failing.
type HoldAlerter interface {
	FeeHoldStuck(ctx context.Context, appID int, refID uuid.UUID, err error) error
}

// WithAlerter makes the releaser tell staff about every hold it fails to release.
func (r *Releaser) WithAlerter(a HoldAlerter) *Releaser {
	r.stuck = a
	return r
}

// NewReleaser returns a releaser working on db.
func NewReleaser(db *bun.DB, log *zap.Logger) *Releaser {
	if log == nil {
		log = zap.NewNop()
	}
	return &Releaser{db: db, log: log, batch: defaultBatch}
}

// holdRow is one payout or movement that still has money in its business's fee hold account.
type holdRow struct {
	AppID    int       `bun:"app_id"`
	RefID    uuid.UUID `bun:"ref_id"`
	IsPayout bool      `bun:"is_payout"`
	FirstSeq int64     `bun:"first_seq"`
}

// ReleaseOnce looks at every hold that still has money set aside, a page at a time, releases the finished ones
// and returns how many it released.
func (r *Releaser) ReleaseOnce(ctx context.Context) (int, error) {
	done := 0
	after := int64(0)
	for {
		rows, err := r.page(ctx, after)
		if err != nil {
			return done, err
		}
		for _, h := range rows {
			after = h.FirstSeq
			ref := Ref{AppID: h.AppID, MovementID: &h.RefID}
			if h.IsPayout {
				ref = Ref{AppID: h.AppID, PayoutID: &h.RefID}
			}
			released, err := r.release(ctx, ref)
			if err != nil {
				r.log.Error("fee hold not released", zap.String("ref", h.RefID.String()), zap.Error(err))
				if r.stuck != nil {
					if alertErr := r.stuck.FeeHoldStuck(ctx, h.AppID, h.RefID, err); alertErr != nil {
						r.log.Error("fee hold alert not sent", zap.Error(alertErr))
					}
				}
				continue
			}
			if released {
				done++
			}
		}
		if len(rows) < r.batch {
			return done, nil
		}
	}
}

// page lists up to one batch of holds with money left, in the order they were first posted, after the given position.
func (r *Releaser) page(ctx context.Context, after int64) ([]holdRow, error) {
	var rows []holdRow
	err := r.db.NewRaw(`
		select t.app_id,
		       coalesce(t.payout_id, t.movement_id) as ref_id,
		       t.payout_id is not null as is_payout,
		       min(t.seq) as first_seq
		from ledger_entry e
		join ledger_account a on a.id = e.ledger_account_id
		join ledger_transaction t on t.id = e.ledger_transaction_id
		where a.kind = ?
		group by t.app_id, coalesce(t.payout_id, t.movement_id), t.payout_id is not null
		having sum(case when e.direction = 'credit' then e.amount else -e.amount end) > 0
		   and min(t.seq) > ?
		order by first_seq
		limit ?`, ledger.AccountBusinessFeeHeld, after, r.batch).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("fees: list holds: %w", err)
	}
	return rows, nil
}

// release gives back what is left of one hold if its reference is finished, reporting whether it posted.
func (r *Releaser) release(ctx context.Context, ref Ref) (bool, error) {
	posted := false
	err := store.InTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, lockName(ref)); err != nil {
			return err
		}
		key := ledger.Key(ledger.KindFeeRelease, ref.ID())
		if done, err := settled(ctx, tx, ref.AppID, key); err != nil || done {
			return err
		}
		finished, err := Finished(ctx, tx, ref)
		if err != nil || !finished {
			return err
		}
		treasury, held, err := accounts(ctx, tx, ref.AppID)
		if err != nil {
			return err
		}
		left, err := Remaining(ctx, tx, ref, held.ID)
		if err != nil || left.Sign() <= 0 {
			return err
		}
		_, err = ledger.Post(ctx, tx, ledger.PostRequest{
			Kind: ledger.KindFeeRelease, AppID: &ref.AppID, MovementID: ref.MovementID, PayoutID: ref.PayoutID,
			IdempotencyKey: key, ActorType: ledger.ActorSystem,
			Entries: []ledger.Entry{
				{AccountID: held.ID, Direction: ledger.Debit, Amount: left},
				{AccountID: treasury.ID, Direction: ledger.Credit, Amount: left},
			},
		})
		posted = err == nil
		return err
	})
	return posted, err
}

// Finished reports whether a hold's payout or movement is closed, none of its legs is still in flight, and every
// fee a confirmed leg paid has been charged or recorded as a shortfall.
func Finished(ctx context.Context, db bun.IDB, ref Ref) (bool, error) {
	if ref.PayoutID != nil {
		var p model.Payout
		if err := db.NewSelect().Model(&p).Where("app_id = ?", ref.AppID).Where("id = ?", *ref.PayoutID).Scan(ctx); err != nil {
			return false, fmt.Errorf("fees: read payout: %w", err)
		}
		if p.ClosedAt == nil {
			return false, nil
		}
	}
	movements := db.NewSelect().Table("movement").Column("id")
	if ref.PayoutID != nil {
		movements = movements.Where("payout_id = ?", *ref.PayoutID)
	} else {
		movements = movements.Where("id = ?", *ref.MovementID)
	}
	open, err := db.NewSelect().Table("movement").
		Where("id in (?)", movements).
		Where("status not in ('completed','failed','cancelled')").
		Count(ctx)
	if err != nil || open > 0 {
		return false, err
	}
	inFlight, err := db.NewSelect().Table("movement_leg").
		Where("movement_id in (?)", movements).
		Where("status in ('pending','signing','broadcast')").
		Count(ctx)
	if err != nil || inFlight > 0 {
		return false, err
	}
	uncharged, err := db.NewSelect().TableExpr("movement_leg AS l").
		Where("l.movement_id in (?)", movements).
		Where("l.status = 'confirmed'").Where("l.fee_amount > 0").
		Where("not exists (select 1 from ledger_transaction t where t.idempotency_key = ? || l.id::text)", ledger.KindGasCharge+":").
		Where("not exists (select 1 from audit_event a where a.scope_type = 'app' and a.scope_id = ? and a.target_type = ? and a.target_id = ? || l.id::text)",
			ref.AppID, ShortfallTarget, ledger.KindGasCharge+":").
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("fees: check leg fees: %w", err)
	}
	return uncharged == 0, nil
}
