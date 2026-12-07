// Runs the gas bookkeeping on every replica. Each round books gas_spend for legs that reached the chain and paid a fee,
// confirmed or reverted, charges business legs not yet charged or waiting (an unpriced one is parked in
// gas_charge_pending), then retries the waiting legs, leaving any whose coin still has no price. Every post is keyed
// by the leg id, so replicas racing on one leg post it once. Each pass pages on the leg id, carrying on after its last
// page and starting over after a short one, so legs it cannot finish never hold up the legs behind them.

package gas

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// defaultBatch is how many legs one round books at most, per pass.
const defaultBatch = 100

// Worker books gas_spend and gas_charge for legs in rounds, each pass carrying on from where its last round stopped.
type Worker struct {
	rec          *Recorder
	log          *zap.Logger
	batch        int
	spendAfter   cursor
	chargeAfter  cursor
	pendingAfter cursor
}

// cursor is the id of the last leg a pass looked at; the zero cursor starts from the first leg.
type cursor uuid.UUID

// advance moves the cursor to the last leg of a page, or back to the start once a page comes back short.
func (c *cursor) advance(ids []uuid.UUID, limit int) {
	if len(ids) < limit {
		*c = cursor{}
		return
	}
	*c = cursor(ids[len(ids)-1])
}

// settled are the leg states whose gas is known: the transaction reached the chain, landed or reverted.
var settled = []string{"confirmed", "failed", "dropped", "replaced"}

// NewWorker returns a worker that books through rec.
func NewWorker(rec *Recorder, log *zap.Logger) *Worker {
	return &Worker{rec: rec, log: log, batch: defaultBatch}
}

// unbooked is a leg that paid a fee, with that fee.
type unbooked struct {
	ID         uuid.UUID    `bun:"id"`
	FeeAssetID int          `bun:"fee_asset_id"`
	FeeAmount  model.Amount `bun:"fee_amount"`
}

// ids returns the leg ids of a page.
func ids(page []unbooked) []uuid.UUID {
	out := make([]uuid.UUID, len(page))
	for i, l := range page {
		out[i] = l.ID
	}
	return out
}

// RunOnce books gas_spend for up to one batch of legs and then charges up to one batch, returning how many it posted.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	var spend []unbooked
	err := w.rec.db.NewRaw(`
		select l.id, l.fee_asset_id, l.fee_amount
		from movement_leg l
		where l.status in (?) and l.fee_amount > 0 and l.id > ?
		  and not exists (select 1 from ledger_transaction t where t.idempotency_key = ? || l.id::text)
		order by l.id
		limit ?`, bun.List(settled), uuid.UUID(w.spendAfter), ledger.KindGasSpend+":", w.batch).Scan(ctx, &spend)
	if err != nil {
		return 0, err
	}
	w.spendAfter.advance(ids(spend), w.batch)
	done := 0
	for _, l := range spend {
		if err := w.rec.RecordFee(ctx, l.ID, l.FeeAssetID, l.FeeAmount); err != nil && !errors.Is(err, ledger.ErrKeyReused) {
			w.log.Error("gas spend not booked", zap.String("leg", l.ID.String()), zap.Error(err))
			continue
		}
		done++
	}
	charged, err := w.charge(ctx)
	if err != nil {
		return done + charged, err
	}
	waited, err := w.chargePending(ctx)
	return done + charged + waited, err
}

// charge posts gas_charge for business legs whose gas_spend is booked and that are not already waiting for a price.
func (w *Worker) charge(ctx context.Context) (int, error) {
	var legs []uuid.UUID
	err := w.rec.db.NewRaw(`
		select l.id
		from movement_leg l
		join movement m on m.id = l.movement_id
		where l.status in (?) and l.fee_amount > 0 and m.app_id is not null and l.id > ?
		  and exists (select 1 from ledger_transaction t where t.idempotency_key = ? || l.id::text)
		  and not exists (select 1 from ledger_transaction t where t.idempotency_key = ? || l.id::text)
		  and not exists (select 1 from gas_charge_pending p where p.movement_leg_id = l.id)
		  and not exists (select 1 from audit_event a
		                  where a.scope_type = 'app' and a.scope_id = m.app_id and a.target_type = ? and a.target_id = ? || l.id::text)
		order by l.id
		limit ?`, bun.List(settled), uuid.UUID(w.chargeAfter), ledger.KindGasSpend+":", ledger.KindGasCharge+":", fees.ShortfallTarget, ledger.KindGasCharge+":", w.batch).Scan(ctx, &legs)
	if err != nil {
		return 0, err
	}
	w.chargeAfter.advance(legs, w.batch)
	return w.chargeEach(ctx, legs, "gas charge not posted"), nil
}

// chargePending charges legs waiting for a price, a page at a time, and leaves those whose coin still has none for a later round.
func (w *Worker) chargePending(ctx context.Context) (int, error) {
	var legs []uuid.UUID
	err := w.rec.db.NewSelect().Model((*model.GasChargePending)(nil)).Column("movement_leg_id").
		Where("charged_at is null").Where("movement_leg_id > ?", uuid.UUID(w.pendingAfter)).
		OrderExpr("movement_leg_id").
		Limit(int64(w.batch)).
		Scan(ctx, &legs)
	if err != nil {
		return 0, err
	}
	w.pendingAfter.advance(legs, w.batch)
	return w.chargeEach(ctx, legs, "waiting gas charge not posted"), nil
}

// chargeEach charges each leg, skipping those whose coin has no price yet, and returns how many it charged.
func (w *Worker) chargeEach(ctx context.Context, legs []uuid.UUID, failure string) int {
	done := 0
	for _, id := range legs {
		err := w.rec.Charge(ctx, id)
		if errors.Is(err, fees.ErrPriceUnavailable) {
			continue
		}
		if err != nil {
			w.log.Error(failure, zap.String("leg", id.String()), zap.Error(err))
			continue
		}
		done++
	}
	return done
}
