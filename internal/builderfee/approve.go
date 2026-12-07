// The approval worker: each pass lists activated Hyperliquid accounts of businesses with a trading fee whose
// approval of the current builder at the cap is not recorded, and settles each one under its own advisory lock.
// The venue is asked first, so an approval made before (or one whose answer was lost) is recorded without signing.

package builderfee

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// These are the approval statuses, the backoff key prefix, how many accounts a pass takes, and how long a stored nonce is reused.
const (
	statusPending  = "pending"
	statusSent     = "sent"
	statusApproved = "approved"
	statusFailed   = "failed"
	backoffPrefix  = "builder_approval:"
	batchSize      = 100
	nonceLifetime  = 24 * time.Hour
	alertAfter     = 5
)

// workerActor is who approval audit events are recorded as.
var workerActor = audit.Actor{Type: audit.ActorSystem, ID: "builder-fee-worker"}

// ApprovalVenue is the part of the Hyperliquid client the approver needs; *hyperliquid.Client is one.
type ApprovalVenue interface {
	ApproveBuilderFee(from, builder string, tenthBps int, nonce int64) (hyperliquid.Action, error)
	SignAndSubmit(ctx context.Context, a hyperliquid.Action) error
	MaxBuilderFee(ctx context.Context, user, builder string) (int, error)
}

// Alerter tells staff about an account whose builder approval keeps failing.
type Alerter interface {
	BuilderApprovalFailing(ctx context.Context, appID int, venueAccountID uuid.UUID, failures int, err error) error
}

// Approver records each customer account's approval of our builder, signing it where needed.
type Approver struct {
	db     *bun.DB
	venue  ApprovalVenue
	cap    int
	now    func() time.Time
	log    *zap.Logger
	alerts Alerter
}

// NewApprover returns an approver that approves the builder up to capTenthBps; db must connect as a uf_app member.
func NewApprover(db *bun.DB, v ApprovalVenue, capTenthBps int, log *zap.Logger) *Approver {
	if log == nil {
		log = zap.NewNop()
	}
	return &Approver{db: db, venue: v, cap: capTenthBps, now: time.Now, log: log}
}

// WithAlerter makes the approver tell staff, through a, about accounts that keep failing.
func (a *Approver) WithAlerter(al Alerter) *Approver {
	a.alerts = al
	return a
}

// candidate is one customer account still to approve the builder.
type candidate struct {
	AppID      int       `bun:"app_id"`
	ID         uuid.UUID `bun:"id"`
	CustomerID uuid.UUID `bun:"customer_id"`
	Address    string    `bun:"account_address"`
}

// Approval is one row of builder_approval.
type Approval struct {
	bun.BaseModel `bun:"table:builder_approval"`

	AppID          int        `bun:"app_id,pk"`
	VenueAccountID uuid.UUID  `bun:"venue_account_id,pk"`
	CustomerID     uuid.UUID  `bun:"customer_id"`
	AccountAddress string     `bun:"account_address"`
	BuilderAddress string     `bun:"builder_address"`
	MaxFee         int        `bun:"max_fee_tenth_bps"`
	Status         string     `bun:"status"`
	Nonce          *int64     `bun:"nonce"`
	Attempts       int        `bun:"attempts"`
	LastError      *string    `bun:"last_error"`
	ApprovedAt     *time.Time `bun:"approved_at"`
	CreatedAt      time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt      time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// RunOnce approves the builder for every account that still needs it and is not waiting out a failure, and returns how many it recorded as approved.
func (a *Approver) RunOnce(ctx context.Context) (int, error) {
	if a.cap < 1 {
		return 0, nil
	}
	builder, err := signing.ActiveBuilder(ctx, a.db)
	if err != nil || builder == "" {
		return 0, err
	}
	list, err := a.candidates(ctx, builder)
	if err != nil {
		return 0, err
	}
	approved := 0
	for _, c := range list {
		_, err := lock.TryAdvisory(ctx, a.db, backoffPrefix+c.ID.String(), func(ctx context.Context) error {
			ok, err := a.approve(ctx, c, builder)
			if ok {
				approved++
			}
			return err
		})
		if err != nil {
			a.failed(ctx, c, err)
		}
	}
	return approved, nil
}

// candidates lists activated Hyperliquid accounts of businesses that have set a trading fee, not yet approved for builder at the cap.
func (a *Approver) candidates(ctx context.Context, builder string) ([]candidate, error) {
	q := a.db.NewSelect().
		TableExpr("venue_account AS va").
		ColumnExpr("va.app_id, va.id, va.customer_id, va.account_address").
		Join("LEFT JOIN builder_approval AS ba ON ba.app_id = va.app_id AND ba.venue_account_id = va.id").
		Where("va.venue = 'hyperliquid'").
		Where("va.activated_at IS NOT NULL").
		Where("EXISTS (SELECT 1 FROM app_trading_fee AS f WHERE f.app_id = va.app_id AND f.perp_fee_tenth_bps > 0)").
		Where("(ba.app_id IS NULL OR ba.status <> 'approved' OR ba.builder_address <> ? OR ba.max_fee_tenth_bps < ?)", builder, a.cap).
		OrderExpr("va.app_id, va.id").
		Limit(batchSize)
	var out []candidate
	if err := backoff.Ready(q, backoffPrefix, "va.id").Scan(ctx, &out); err != nil {
		return nil, fmt.Errorf("builderfee: list accounts: %w", err)
	}
	return out, nil
}

// approve records the account approved, asking the venue first and signing approveBuilderFee only when it is not.
func (a *Approver) approve(ctx context.Context, c candidate, builder string) (bool, error) {
	row, err := a.row(ctx, c, builder)
	if err != nil {
		return false, err
	}
	have, err := a.venue.MaxBuilderFee(ctx, c.Address, builder)
	if err != nil {
		return false, fmt.Errorf("builderfee: read approved fee: %w", err)
	}
	if have >= a.cap {
		return true, a.markApproved(ctx, row)
	}
	nonce, err := a.nonce(ctx, &row)
	if err != nil {
		return false, err
	}
	action, err := a.venue.ApproveBuilderFee(c.Address, builder, a.cap, nonce)
	if err != nil {
		return false, err
	}
	ctx = signing.WithMeta(ctx, signing.Meta{Purpose: signing.PurposeBuilderApprove, AppID: &c.AppID, CustomerID: &c.CustomerID})
	err = a.venue.SignAndSubmit(ctx, action)
	switch {
	case err == nil:
		return true, a.markApproved(ctx, row)
	case errors.Is(err, venue.ErrUnconfirmed):
		return false, errors.Join(err, a.setStatus(ctx, row, statusSent, err))
	}
	return false, errors.Join(err, a.setStatus(ctx, row, statusFailed, err))
}

// row returns the account's approval row for builder at the cap, creating it or starting it over when the builder or cap changed.
func (a *Approver) row(ctx context.Context, c candidate, builder string) (Approval, error) {
	row := Approval{
		AppID: c.AppID, VenueAccountID: c.ID, CustomerID: c.CustomerID, AccountAddress: c.Address,
		BuilderAddress: builder, MaxFee: a.cap, Status: statusPending,
	}
	if _, err := a.db.NewInsert().Model(&row).On("CONFLICT (app_id, venue_account_id) DO NOTHING").Exec(ctx); err != nil {
		return row, fmt.Errorf("builderfee: create approval: %w", err)
	}
	if err := a.db.NewSelect().Model(&row).WherePK().Scan(ctx); err != nil {
		return row, fmt.Errorf("builderfee: read approval: %w", err)
	}
	if row.BuilderAddress == builder && row.MaxFee == a.cap {
		return row, nil
	}
	row.BuilderAddress, row.MaxFee, row.Status, row.Nonce, row.ApprovedAt = builder, a.cap, statusPending, nil, nil
	_, err := a.db.NewUpdate().Model(&row).
		Column("builder_address", "max_fee_tenth_bps", "status", "nonce", "approved_at").
		Set("updated_at = now()").WherePK().Exec(ctx)
	if err != nil {
		return row, fmt.Errorf("builderfee: restart approval: %w", err)
	}
	return row, nil
}

// nonce returns the stored nonce while it is less than a day old, or stores a fresh one before anything is signed.
func (a *Approver) nonce(ctx context.Context, row *Approval) (int64, error) {
	now := a.now()
	if row.Nonce != nil && now.Sub(time.UnixMilli(*row.Nonce)) < nonceLifetime {
		return *row.Nonce, nil
	}
	n := now.UnixMilli()
	row.Nonce = &n
	_, err := a.db.NewUpdate().Model(row).Column("nonce").Set("updated_at = now()").WherePK().Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("builderfee: store nonce: %w", err)
	}
	return n, nil
}

// markApproved records the account approved, with its audit event, once; the work_backoff entry is cleared.
func (a *Approver) markApproved(ctx context.Context, row Approval) error {
	return a.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		now := a.now()
		res, err := tx.NewUpdate().Model((*Approval)(nil)).
			Set("status = ?", statusApproved).Set("approved_at = ?", now).Set("last_error = NULL").
			Set("attempts = attempts + 1").Set("updated_at = now()").
			Where("app_id = ?", row.AppID).Where("venue_account_id = ?", row.VenueAccountID).
			Where("status <> ?", statusApproved).Exec(ctx)
		if err != nil {
			return fmt.Errorf("builderfee: mark approved: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			after := map[string]any{"builder": row.BuilderAddress, "max_fee_tenth_bps": row.MaxFee, "account": row.AccountAddress}
			event := audit.App(row.AppID, workerActor, "builder_fee.approved", "venue_account", row.VenueAccountID.String()).With(nil, after)
			if err := audit.Record(ctx, tx, event); err != nil {
				return err
			}
		}
		return backoff.Cleared(ctx, tx, backoffPrefix+row.VenueAccountID.String())
	})
}

// setStatus records an attempt that did not end approved, with its error.
func (a *Approver) setStatus(ctx context.Context, row Approval, status string, cause error) error {
	msg := cause.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	_, err := a.db.NewUpdate().Model((*Approval)(nil)).
		Set("status = ?", status).Set("last_error = ?", msg).Set("attempts = attempts + 1").Set("updated_at = now()").
		Where("app_id = ?", row.AppID).Where("venue_account_id = ?", row.VenueAccountID).
		Where("status <> ?", statusApproved).Exec(ctx)
	if err != nil {
		return fmt.Errorf("builderfee: record attempt: %w", err)
	}
	return nil
}

// failed makes the account wait before its next try, and alerts staff when it has failed alertAfter times in a row.
func (a *Approver) failed(ctx context.Context, c candidate, cause error) {
	a.log.Warn("builderfee: approval not recorded", zap.Int("app", c.AppID), zap.Stringer("venue_account_id", c.ID), zap.Error(cause))
	n, err := backoff.Failed(ctx, a.db, backoffPrefix+c.ID.String(), cause)
	if err != nil {
		a.log.Error("builderfee: record backoff", zap.Error(err))
		return
	}
	if n == alertAfter && a.alerts != nil {
		if err := a.alerts.BuilderApprovalFailing(ctx, c.AppID, c.ID, n, cause); err != nil {
			a.log.Error("builderfee: approval alert not sent", zap.Error(err))
		}
	}
}
