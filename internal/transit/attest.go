// Waiting on Circle after a burn. A mint Circle forwards is done only once Iris reports the forward complete with
// its mint transaction; until then the leg waits, and staff are told once it has waited too long or Iris reports
// a state Circle does not document. A fast mint that fails on chain with an expiring attestation asks Iris to
// attest again and drops the attempt; the next attempt waits for the new attestation before it signs.

package transit

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
)

// expiredMark starts the error of a mint attempt dropped because its attestation expired, so the next waits for a new one.
const expiredMark = "attestation expired; Circle asked to attest again: "

// maxMintAttempts bounds how often an expired fast attestation is renewed before a failed mint fails the movement.
const maxMintAttempts = 3

// forwardWaiting leaves a forwarded mint waiting and tells staff once it has waited longer than ForwardAlertAfter.
func (e *Executor) forwardWaiting(ctx context.Context, r route, leg model.MovementLeg, m cctp.IrisMessage) error {
	if time.Since(leg.UpdatedAt) < e.opts.ForwardAlertAfter {
		return nil
	}
	code := "cctp_forward_slow"
	switch m.ForwardState {
	case "", cctp.ForwardPending, cctp.ForwardComplete:
	default:
		code = "cctp_forward_unknown_state"
	}
	return e.alert(ctx, StuckLeg{MovementID: r.Movement.ID, LegID: leg.ID, Code: code, Detail: string(m.ForwardState), Since: leg.UpdatedAt})
}

// alert logs a stuck leg and passes it to staff when an alerter is set.
func (e *Executor) alert(ctx context.Context, s StuckLeg) error {
	e.log.Warn("transit: leg stuck", zap.Stringer("movement_id", s.MovementID), zap.Stringer("leg_id", s.LegID),
		zap.String("code", s.Code), zap.String("detail", s.Detail), zap.Time("since", s.Since))
	if e.opts.Alerts == nil {
		return nil
	}
	return e.opts.Alerts.StuckLeg(ctx, s)
}

// reattest handles a failed mint of a fast transfer whose attestation expires: it asks Iris to attest the message
// again and drops this attempt, reporting true, so the next attempt mints with the new attestation.
func (e *Executor) reattest(ctx context.Context, r route, leg model.MovementLeg, burn *model.MovementLeg, reason string, fee gasPaid) (bool, error) {
	if r.Movement.Route != RouteCCTPFast || leg.Attempt >= maxMintAttempts {
		return false, nil
	}
	att, err := e.attested(ctx, burn)
	if err != nil || att == nil {
		return false, err
	}
	if att.message.ExpirationBlock == nil || att.message.ExpirationBlock.Sign() == 0 {
		return false, nil
	}
	if err := e.iris.Reattest(ctx, att.iris.EventNonce); err != nil {
		return false, fmt.Errorf("transit: reattest %s: %w", att.iris.EventNonce, err)
	}
	return true, closeLeg(ctx, e.db, leg.ID, LegDropped, expiredMark+reason, fee)
}

// staleAttestation reports whether an earlier attempt of this mint was dropped with the same message, so the
// attestation Iris returns is the expired one and the leg must wait for the new one.
func (e *Executor) staleAttestation(ctx context.Context, leg model.MovementLeg, hash string) (bool, error) {
	if leg.Attempt == 1 {
		return false, nil
	}
	n, err := e.db.NewSelect().Table("movement_leg").
		Where("movement_id = ?", leg.MovementID).Where("seq = ?", leg.Seq).
		Where("status = ?", LegDropped).Where("cctp_message_hash = ?", hash).Where("starts_with(error, ?)", expiredMark).Count(ctx)
	return n > 0, err
}
