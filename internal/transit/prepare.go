// Legs that cannot be signed. Each failure to build or sign a claimed leg puts it back to pending and counts it.
// Once a leg has failed PrepareTries times and is older than PrepareGiveUpAfter, the executor stops: an EVM leg's
// nonce is filled with a zero-value self-transfer through the signer so the wallet's later legs can land, staff
// are told, and the leg fails with its movement. A mint after a burn is never failed, since the coins are already
// burned; it is dropped instead, so a fresh attempt with a new nonce follows.

package transit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// NonceFiller sends a zero-value transfer from a wallet to itself at a given nonce; *EVMChain is one. It returns
// the transaction hash, or an empty hash when the nonce is already used and needs no filling.
type NonceFiller interface {
	FillNonce(ctx context.Context, signer string, nonce int64) (string, error)
}

// prepareFailed counts a failed signing of a claimed leg, puts it back to pending and gives up on it once it has failed long enough.
func (e *Executor) prepareFailed(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, cause error) error {
	var failures int16
	err := e.db.NewUpdate().Table("movement_leg").
		Set("status = ?", LegPending).Set("error = ?", cause.Error()).Set("prepare_failures = prepare_failures + 1").Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegSigning).Where("tx_hash is null").
		Returning("prepare_failures").Scan(ctx, &failures)
	if err != nil {
		return fmt.Errorf("transit: count failed signing of leg %s: %w", leg.ID, err)
	}
	if int(failures) < e.opts.PrepareTries || time.Since(leg.CreatedAt) < e.opts.PrepareGiveUpAfter {
		return nil
	}
	return e.giveUp(ctx, r, plan, leg, cause)
}

// giveUp fills an EVM leg's nonce, then fails the leg and its movement, or drops a mint for a fresh attempt, and tells staff.
func (e *Executor) giveUp(ctx context.Context, r route, plan legPlan, leg model.MovementLeg, cause error) error {
	filled, err := e.fillNonce(ctx, r, plan, leg)
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("could not be signed after %d tries: %v", e.opts.PrepareTries, cause)
	if filled != "" {
		reason += "; nonce filled by " + filled
	}
	err = e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if plan.Action == ActionCCTPMint {
			return setLeg(ctx, tx, leg.ID, LegDropped, reason)
		}
		if err := setLeg(ctx, tx, leg.ID, LegFailed, reason); err != nil {
			return err
		}
		return e.failMovement(ctx, tx, r.Movement, "leg_failed:prepare")
	})
	if err != nil {
		return err
	}
	return e.alert(ctx, StuckLeg{MovementID: r.Movement.ID, LegID: leg.ID, Code: "leg_unsignable", Detail: reason, Since: leg.CreatedAt})
}

// fillNonce fills the nonce an EVM leg holds, after the signing gate allows its wallet to sign; other chains need nothing.
func (e *Executor) fillNonce(ctx context.Context, r route, plan legPlan, leg model.MovementLeg) (string, error) {
	family, err := chainFamily(ctx, e.db, plan.ChainID)
	if err != nil || family != "evm" || leg.Nonce == nil {
		return "", err
	}
	filler, ok := e.chains[plan.ChainID].(NonceFiller)
	if !ok {
		return "", fmt.Errorf("%w: %s cannot fill a nonce", ErrUnsupportedStep, plan.ChainID)
	}
	if err := e.recheck(ctx, r.Movement, leg); err != nil {
		return "", err
	}
	hash, err := filler.FillNonce(ctx, plan.Signer, *leg.Nonce)
	if err != nil {
		return "", errors.Join(fmt.Errorf("transit: fill nonce %d of %s: %w", *leg.Nonce, plan.Signer, err), e.noteFill(ctx, leg, err))
	}
	return hash, nil
}

// noteFill records on the leg why its nonce could not be filled yet; the next failure tries again.
func (e *Executor) noteFill(ctx context.Context, leg model.MovementLeg, cause error) error {
	_, err := e.db.NewUpdate().Table("movement_leg").Set("error = ?", "nonce fill failed: "+cause.Error()).Set("updated_at = now()").
		Where("id = ?", leg.ID).Where("status = ?", LegPending).Exec(ctx)
	return err
}
