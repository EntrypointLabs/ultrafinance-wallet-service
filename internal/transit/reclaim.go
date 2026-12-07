// Gets back the rent of Solana burn event accounts once Circle's reclaim window has passed. Each burn is handled
// under its own advisory lock, so replicas never send two reclaims for one account at once. The reclaim
// transaction's signature is stored before it is sent; the account being gone from chain is what marks it done,
// and a reclaim that has not landed after a couple of minutes is sent again on a fresh blockhash.

package transit

import (
	"context"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// reclaimResend is how long a sent reclaim may take to land before it is sent again; a Solana blockhash lasts about a minute.
const reclaimResend = 2 * time.Minute

// eventReclaimer is the part of the Solana adapter that reclaims burn event accounts.
type eventReclaimer interface {
	Reclaim(ctx context.Context, leg model.MovementLeg, message, attestation []byte) (Signed, error)
	EventAccountExists(ctx context.Context, address string) (bool, error)
	Broadcast(ctx context.Context, step Step, signed Signed) error
}

// ReclaimEventAccounts reclaims the rent of every Solana burn event account past Circle's window and returns how many it moved on.
func (e *Executor) ReclaimEventAccounts(ctx context.Context) (int, error) {
	var ids []uuid.UUID
	err := e.db.NewSelect().Table("movement_leg").Column("id").
		Where("action = ?", ActionCCTPBurn).Where("status = ?", LegConfirmed).
		Where("solana_event_account is not null").Where("solana_event_reclaimed_at is null").
		Where("confirmed_at < ?", time.Now().Add(-e.opts.ReclaimAfter)).
		OrderExpr("confirmed_at").Limit(int64(e.opts.BatchSize)).Scan(ctx, &ids)
	if err != nil {
		return 0, fmt.Errorf("transit: list event accounts to reclaim: %w", err)
	}
	done := 0
	for _, id := range ids {
		var moved bool
		_, err := lock.TryAdvisory(ctx, e.db, "transit:reclaim:"+id.String(), func(ctx context.Context) error {
			var err error
			moved, err = e.reclaim(ctx, id)
			return err
		})
		if err != nil {
			e.log.Warn("transit: reclaim event account", zap.Stringer("leg_id", id), zap.Error(err))
			continue
		}
		if moved {
			done++
		}
	}
	return done, nil
}

// reclaim moves one burn's event account on: marked done once it is gone, otherwise a reclaim is signed, stored and sent.
func (e *Executor) reclaim(ctx context.Context, id uuid.UUID) (bool, error) {
	var leg model.MovementLeg
	if err := e.db.NewSelect().Model(&leg).Where("id = ?", id).Scan(ctx); err != nil {
		return false, err
	}
	if leg.SolanaEventReclaimedAt != nil || leg.SolanaEventAccount == nil {
		return false, nil
	}
	chain, ok := e.chains[leg.ChainID].(eventReclaimer)
	if !ok {
		return false, fmt.Errorf("%w: %s cannot reclaim event accounts", ErrNoChain, leg.ChainID)
	}
	exists, err := chain.EventAccountExists(ctx, *leg.SolanaEventAccount)
	if err != nil {
		return false, err
	}
	if !exists {
		_, err := e.db.NewUpdate().Table("movement_leg").
			Set("solana_event_reclaimed_at = now()").Set("updated_at = now()").
			Where("id = ?", leg.ID).Where("solana_event_reclaimed_at is null").Exec(ctx)
		return err == nil, err
	}
	if leg.SolanaEventReclaimTx != nil && time.Since(leg.UpdatedAt) < reclaimResend {
		return false, nil
	}
	att, err := e.attested(ctx, &leg)
	if err != nil || att == nil {
		return false, err
	}
	signed, err := chain.Reclaim(ctx, leg, att.raw, att.attestation)
	if err != nil {
		return false, err
	}
	res, err := e.db.NewUpdate().Table("movement_leg").
		Set("solana_event_reclaim_tx = ?", signed.TxHash).Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("solana_event_reclaimed_at is null").
		Where("solana_event_reclaim_tx is not distinct from ?", leg.SolanaEventReclaimTx).Exec(ctx)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	return true, chain.Broadcast(ctx, Step{Leg: leg}, signed)
}
