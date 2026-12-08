// Accounting periods. Periods opens one (idempotent on its start) and Close moves it open to closing, then closing to
// closed once every account has its snapshot, under a row lock and audited, as uf_platform. The Snapshotter, as
// uf_reconciler, first takes the lock every post holds from its period check to its commit, so posts under way land
// first, then writes each account's balance from entries dated before the period's end.

package housekeeping

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the states of an accounting period.
const (
	PeriodOpen    = "open"
	PeriodClosing = "closing"
	PeriodClosed  = "closed"
)

// periodsLock is the lock every ledger post holds in shared mode from its period check until it commits.
const periodsLock = "ledger:periods"

var ErrPeriodMismatch = errors.New("housekeeping: a period with this start already exists with another end")

// Periods opens and closes accounting periods for staff.
type Periods struct {
	db bun.IDB
}

// NewPeriods returns Periods that write through db, a uf_platform connection.
func NewPeriods(db bun.IDB) *Periods {
	return &Periods{db: db}
}

// Open creates the period from startsAt to endsAt and records it, or returns the one already there; created says which.
func (p *Periods) Open(ctx context.Context, actor audit.Actor, startsAt, endsAt time.Time) (model.AccountingPeriod, bool, error) {
	startsAt, endsAt = startsAt.Truncate(time.Microsecond), endsAt.Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return model.AccountingPeriod{}, false, store.ErrInvalid
	}
	var found model.AccountingPeriod
	created := false
	err := p.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row := model.AccountingPeriod{StartsAt: startsAt, EndsAt: endsAt}
		res, err := tx.NewInsert().Model(&row).ExcludeColumn("id", "status", "closed_by", "closed_at", "created_at").
			On("conflict (starts_at) do nothing").Exec(ctx)
		if err != nil {
			return store.Wrap(err)
		}
		n, _ := res.RowsAffected()
		if err := tx.NewSelect().Model(&found).Where("starts_at = ?", startsAt).Scan(ctx); err != nil {
			return store.Wrap(err)
		}
		if !found.EndsAt.Equal(endsAt) {
			return ErrPeriodMismatch
		}
		created = n > 0
		if !created {
			return nil
		}
		return audit.Record(ctx, tx, audit.Platform(actor, "ledger.period_opened", "accounting_period", strconv.Itoa(found.ID)).With(nil, found))
	})
	return found, created, err
}

// Close takes a period one step toward closed under a row lock: open becomes closing, and closing becomes closed once every account has its snapshot; until then it stays closing. Each step taken is recorded once.
func (p *Periods) Close(ctx context.Context, actor audit.Actor, staff uuid.UUID, id int) (model.AccountingPeriod, error) {
	var period model.AccountingPeriod
	err := p.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewSelect().Model(&period).Where("id = ?", id).For("UPDATE").Scan(ctx); err != nil {
			return store.Wrap(err)
		}
		from := period.Status
		switch period.Status {
		case PeriodOpen:
			period.Status = PeriodClosing
			if _, err := tx.NewUpdate().Model(&period).Column("status").WherePK().Exec(ctx); err != nil {
				return err
			}
		case PeriodClosing:
			complete, err := snapshotsComplete(ctx, tx, period)
			if err != nil || !complete {
				return err
			}
			period.Status, period.ClosedBy, period.ClosedAt = PeriodClosed, &staff, ledger.Ptr(time.Now())
			if _, err := tx.NewUpdate().Model(&period).Column("status", "closed_by", "closed_at").WherePK().Exec(ctx); err != nil {
				return err
			}
		default:
			return nil
		}
		event := audit.Platform(actor, "ledger.period_"+period.Status, "accounting_period", strconv.Itoa(id)).
			With(map[string]string{"status": from}, map[string]string{"status": period.Status})
		return audit.Record(ctx, tx, event)
	})
	return period, err
}

// snapshotsComplete reports whether every account that existed before the period's end has a snapshot for it.
func snapshotsComplete(ctx context.Context, db bun.IDB, period model.AccountingPeriod) (bool, error) {
	missing, err := db.NewSelect().
		TableExpr("ledger_account AS a").
		Where("a.created_at < ?", period.EndsAt).
		Where("NOT EXISTS (SELECT 1 FROM account_balance_snapshot AS s WHERE s.accounting_period_id = ? AND s.ledger_account_id = a.id)", period.ID).
		Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("housekeeping: check snapshots: %w", err)
	}
	return !missing, nil
}

// Snapshotter writes the closing balance of every account for each period being closed; it runs as uf_reconciler.
type Snapshotter struct {
	db bun.IDB
}

// NewSnapshotter returns a Snapshotter that writes through db.
func NewSnapshotter(db bun.IDB) *Snapshotter {
	return &Snapshotter{db: db}
}

// Run writes the missing snapshots of every closing period and returns how many rows it added.
func (s *Snapshotter) Run(ctx context.Context) (int64, error) {
	var closing []model.AccountingPeriod
	if err := s.db.NewSelect().Model(&closing).Where("status = ?", PeriodClosing).OrderExpr("starts_at").Scan(ctx); err != nil {
		return 0, fmt.Errorf("housekeeping: list closing periods: %w", err)
	}
	var added int64
	for _, period := range closing {
		n, err := s.snapshot(ctx, period)
		if err != nil {
			return added, err
		}
		added += n
	}
	return added, nil
}

// snapshot waits for every post that passed its period check to finish, then writes, for every account created
// before the period's end, the balance of its entries dated before the end.
func (s *Snapshotter) snapshot(ctx context.Context, period model.AccountingPeriod) (int64, error) {
	var n int64
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, periodsLock); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
insert into account_balance_snapshot (accounting_period_id, ledger_account_id, balance, last_entry_seq)
select ?, a.id,
       coalesce(sum(case when e.direction = a.normal_side then e.amount else -e.amount end), 0),
       coalesce(max(e.seq), 0)
  from ledger_account a
  left join ledger_entry e on e.ledger_account_id = a.id and e.effective_at < ?
 where a.created_at < ?
 group by a.id
on conflict do nothing`, period.ID, period.EndsAt, period.EndsAt)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("housekeeping: snapshot period %d: %w", period.ID, err)
	}
	return n, nil
}
