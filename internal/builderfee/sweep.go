// Staff sweeps of the builder wallet. A sweep is asked for by an admin with an amount and a reason; under one
// advisory lock it checks the ledger and the venue still leave the builder its 100 USDC minimum beyond every open
// sweep, then writes a builder_sweep movement to the active HyperCore till and its builder_sweep row in one
// transaction. The movement worker sends it like any HyperCore send; SweepCompleter books the location move.

package builderfee

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// sweepLock names the advisory lock that lets one sweep be asked for at a time across replicas.
const sweepLock = "builder_sweep"

// builderMinimumUSDC is the perps balance, in whole USDC, Hyperliquid needs a builder to keep to collect fees.
const builderMinimumUSDC = "100"

// Balances reads what a HyperCore account can send now; *movement.HyperliquidMover is one.
type Balances interface {
	Withdrawable(ctx context.Context, account string, decimals int16) (model.Amount, error)
}

// SweepInput is a staff request to sweep the builder: how much USDC, in base units, and why.
type SweepInput struct {
	Amount     model.Amount `json:"amount" binding:"required" swaggertype:"string" example:"250000000"`
	ReasonCode string       `json:"reason_code" binding:"required,max=100" example:"monthly_settlement"`
}

// Sweep is one staff sweep of the builder wallet to the HyperCore till, with its movement's progress.
type Sweep struct {
	bun.BaseModel `bun:"table:builder_sweep,alias:s"`

	ID              uuid.UUID    `bun:"id,pk" json:"id"`
	MovementID      uuid.UUID    `bun:"movement_id" json:"movement_id"`
	IdempotencyKey  string       `bun:"idempotency_key" json:"-"`
	BuilderWalletID uuid.UUID    `bun:"builder_wallet_id" json:"builder_wallet_id"`
	TillWalletID    uuid.UUID    `bun:"till_wallet_id" json:"till_wallet_id"`
	Amount          model.Amount `bun:"amount,type:numeric" json:"amount" swaggertype:"string"`
	ReasonCode      string       `bun:"reason_code" json:"reason_code"`
	RequestedBy     uuid.UUID    `bun:"requested_by" json:"requested_by"`
	CreatedAt       time.Time    `bun:"created_at" json:"created_at"`
	Status          string       `bun:"status,scanonly" json:"status"`
	FailureCode     *string      `bun:"failure_code,scanonly" json:"failure_code,omitempty"`
	CompletedAt     *time.Time   `bun:"completed_at,scanonly" json:"completed_at,omitempty"`
}

// Sweeper takes staff requests to sweep the builder wallet and reads them back.
type Sweeper struct {
	db    *bun.DB
	venue Balances
}

// NewSweeper returns a Sweeper; db must connect as a uf_app member.
func NewSweeper(db *bun.DB, venue Balances) *Sweeper {
	return &Sweeper{db: db, venue: venue}
}

// Request records a sweep and its movement, or returns the sweep already recorded under the same retry key.
func (s *Sweeper) Request(ctx context.Context, actor audit.Actor, staff uuid.UUID, key string, in SweepInput) (Sweep, error) {
	if in.Amount.Sign() <= 0 {
		return Sweep{}, httperror.BadRequest("amount must be positive")
	}
	var out Sweep
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, sweepLock); err != nil {
			return err
		}
		prior, err := s.get(ctx, tx, "s.idempotency_key = ?", key)
		if err == nil {
			if prior.Amount.Cmp(in.Amount) != 0 || prior.ReasonCode != in.ReasonCode {
				return httperror.Conflict("this Idempotency-Key was used for a different sweep")
			}
			out = prior
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		out, err = s.create(ctx, tx, actor, staff, key, in)
		return err
	})
	return out, err
}

// create checks the builder can spare the amount and writes the movement, the sweep row and its audit event.
func (s *Sweeper) create(ctx context.Context, tx bun.Tx, actor audit.Actor, staff uuid.UUID, key string, in SweepInput) (Sweep, error) {
	builder, till, err := sweepWallets(ctx, tx)
	if err != nil {
		return Sweep{}, err
	}
	usdc, err := store.USDC(ctx, tx, builder.ChainID)
	if err != nil {
		return Sweep{}, fmt.Errorf("builderfee: USDC on %s: %w", builder.ChainID, err)
	}
	if err := s.checkSpare(ctx, tx, builder, usdc, in.Amount); err != nil {
		return Sweep{}, err
	}
	mv := model.Movement{
		ID: store.NewID(), Kind: movement.KindBuilderSweep, AssetID: usdc.ID, Amount: in.Amount, Route: movement.RouteHyperCoreAction,
		FromPlatformWalletID: &builder.ID, ToPlatformWalletID: &till.ID, Status: movement.StatusRequested,
		IdempotencyKey: ledger.Key(movement.KindBuilderSweep, key),
	}
	if _, err := tx.NewInsert().Model(&mv).Exec(ctx); err != nil {
		return Sweep{}, store.Wrap(err)
	}
	sweep := Sweep{
		ID: store.NewID(), MovementID: mv.ID, IdempotencyKey: key, BuilderWalletID: builder.ID, TillWalletID: till.ID,
		Amount: in.Amount, ReasonCode: in.ReasonCode, RequestedBy: staff, Status: movement.StatusRequested,
	}
	if _, err := tx.NewInsert().Model(&sweep).ExcludeColumn("created_at").Returning("created_at").Exec(ctx); err != nil {
		return Sweep{}, store.Wrap(err)
	}
	event := audit.Platform(actor, "builder_fee.sweep_requested", "builder_sweep", sweep.ID.String()).With(nil, sweep).Because(in.ReasonCode)
	return sweep, audit.Record(ctx, tx, event)
}

// checkSpare refuses a sweep the ledger cannot cover, or one that would leave the builder under its venue minimum, counting every open sweep.
func (s *Sweeper) checkSpare(ctx context.Context, tx bun.Tx, builder model.PlatformWallet, usdc model.Asset, amount model.Amount) error {
	var open model.Amount
	err := tx.NewSelect().TableExpr("movement AS m").ColumnExpr("coalesce(sum(m.amount), 0)").
		Where("m.kind = ?", movement.KindBuilderSweep).Where("m.from_platform_wallet_id = ?", builder.ID).
		Where("m.status not in (?)", bun.In([]string{movement.StatusCompleted, movement.StatusFailed, movement.StatusCancelled})).
		Scan(ctx, &open)
	if err != nil {
		return fmt.Errorf("builderfee: sum open sweeps: %w", err)
	}
	holding, err := holdingOf(ctx, tx, builder.ID, usdc)
	if err != nil {
		return err
	}
	booked, err := ledger.Balance(ctx, tx, holding.ID)
	if err != nil {
		return err
	}
	if booked.Sub(open).Cmp(amount) < 0 {
		return httperror.Unprocessable(fmt.Sprintf("the ledger holds %s in the builder beyond open sweeps; the sweep is %s", booked.Sub(open), amount))
	}
	withdrawable, err := s.venue.Withdrawable(ctx, *builder.Address, usdc.Decimals)
	if err != nil {
		return fmt.Errorf("builderfee: read builder balance: %w", err)
	}
	minimum, err := model.ParseUnits(builderMinimumUSDC, usdc.Decimals)
	if err != nil {
		return err
	}
	if left := withdrawable.Sub(open).Sub(amount); left.Cmp(minimum) < 0 {
		return httperror.Unprocessable(fmt.Sprintf("the sweep would leave the builder %s, under its %s minimum", left, minimum))
	}
	return nil
}

// sweepWallets returns the active builder wallet and the one active HyperCore till a sweep goes to.
func sweepWallets(ctx context.Context, db bun.IDB) (model.PlatformWallet, model.PlatformWallet, error) {
	var builder model.PlatformWallet
	err := db.NewSelect().Model(&builder).
		Where("role = ?", signing.RoleBuilder).Where("status = 'active'").Where("address is not null").
		Scan(ctx)
	if errors.Is(store.Wrap(err), store.ErrNotFound) {
		return builder, model.PlatformWallet{}, httperror.Unprocessable("no builder wallet is active")
	}
	if err != nil {
		return builder, model.PlatformWallet{}, fmt.Errorf("builderfee: read builder wallet: %w", err)
	}
	var tills []model.PlatformWallet
	err = db.NewSelect().Model(&tills).
		Join("JOIN chain AS c ON c.id = platform_wallet.chain_id").
		Where("platform_wallet.role = 'till'").Where("platform_wallet.status = 'active'").Where("c.family = 'hypercore'").
		Where("platform_wallet.address is not null").
		Limit(2).Scan(ctx)
	if err != nil {
		return builder, model.PlatformWallet{}, fmt.Errorf("builderfee: read HyperCore till: %w", err)
	}
	if len(tills) != 1 {
		return builder, model.PlatformWallet{}, httperror.Conflict(fmt.Sprintf("a sweep needs exactly one active HyperCore till; there are %d", len(tills)))
	}
	return builder, tills[0], nil
}

// holdingOf returns the ledger account for what a platform wallet holds of an asset.
func holdingOf(ctx context.Context, db bun.IDB, walletID uuid.UUID, asset model.Asset) (model.LedgerAccount, error) {
	return ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: asset.Unit, AssetID: &asset.ID, PlatformWalletID: &walletID})
}

// List returns one page of sweeps, newest first.
func (s *Sweeper) List(ctx context.Context, page store.Page) ([]Sweep, error) {
	var rows []Sweep
	q := sweepQuery(s.db).Model(&rows)
	if page.After != uuid.Nil {
		q = q.Where("s.id < ?", page.After)
	}
	if err := q.Order("s.id DESC").Limit(int64(page.Limit + 1)).Scan(ctx); err != nil {
		return nil, fmt.Errorf("builderfee: list sweeps: %w", err)
	}
	return rows, nil
}

// Get returns one sweep.
func (s *Sweeper) Get(ctx context.Context, id uuid.UUID) (Sweep, error) {
	return s.get(ctx, s.db, "s.id = ?", id)
}

// get returns the sweep matching where, with its movement's progress.
func (s *Sweeper) get(ctx context.Context, db bun.IDB, where string, arg any) (Sweep, error) {
	var row Sweep
	err := sweepQuery(db).Model(&row).Where(where, arg).Scan(ctx)
	return row, store.Wrap(err)
}

// sweepQuery selects sweeps with their movement's status, failure code and completion time.
func sweepQuery(db bun.IDB) *bun.SelectQuery {
	return db.NewSelect().
		ColumnExpr("s.*").ColumnExpr("m.status, m.failure_code, m.completed_at").
		Join("JOIN movement AS m ON m.id = s.movement_id")
}

// sweepActor is who the movement worker's sweep audit events are recorded as.
var sweepActor = audit.Actor{Type: audit.ActorSystem, ID: "movement-worker"}

// SweepCompleter finishes builder_sweep movements for the movement worker.
type SweepCompleter struct{}

// Confirmed books the sweep as coins moving from the builder to the till, and records it.
func (SweepCompleter) Confirmed(ctx context.Context, tx bun.Tx, m model.Movement) error {
	var asset model.Asset
	if err := tx.NewSelect().Model(&asset).Where("id = ?", m.AssetID).Scan(ctx); err != nil {
		return fmt.Errorf("builderfee: read asset: %w", err)
	}
	builder, err := holdingOf(ctx, tx, *m.FromPlatformWalletID, asset)
	if err != nil {
		return err
	}
	till, err := holdingOf(ctx, tx, *m.ToPlatformWalletID, asset)
	if err != nil {
		return err
	}
	if err := recordOutcome(ctx, tx, m, "builder_fee.sweep_completed"); err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindBuilderSweep, IdempotencyKey: ledger.Key(ledger.KindBuilderSweep, m.ID), MovementID: &m.ID,
		ActorType: ledger.ActorSystem, ActorID: sweepActor.ID,
		Entries: []ledger.Entry{
			{AccountID: till.ID, Direction: ledger.Debit, Amount: m.Amount},
			{AccountID: builder.ID, Direction: ledger.Credit, Amount: m.Amount},
		},
	})
	return err
}

// Failed records a sweep the venue refused; nothing was booked, so nothing is undone.
func (SweepCompleter) Failed(ctx context.Context, tx bun.Tx, m model.Movement, _ string) error {
	return recordOutcome(ctx, tx, m, "builder_fee.sweep_failed")
}

// Refused records a sweep that went through but whose booking the ledger refused; staff settle it by hand.
func (SweepCompleter) Refused(ctx context.Context, tx bun.Tx, m model.Movement) error {
	return recordOutcome(ctx, tx, m, "builder_fee.sweep_ledger_refused")
}

// recordOutcome writes the platform audit event for how a sweep's movement ended.
func recordOutcome(ctx context.Context, tx bun.Tx, m model.Movement, action string) error {
	after := map[string]any{"movement_id": m.ID, "amount": m.Amount, "status": m.Status, "failure_code": m.FailureCode}
	return audit.Record(ctx, tx, audit.Platform(sweepActor, action, "movement", m.ID.String()).With(nil, after))
}

// Completers returns inner with the sweep completer added under builder_sweep.
func Completers(inner map[string]movement.Completer) map[string]movement.Completer {
	out := make(map[string]movement.Completer, len(inner)+1)
	for kind, c := range inner {
		out[kind] = c
	}
	out[movement.KindBuilderSweep] = SweepCompleter{}
	return out
}
