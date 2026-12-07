// The checks that run before anything is signed. Check refuses when the movement is not queued or in progress, the
// business has signing paused, the sending wallet is not active, an open reconciliation mismatch names the sending
// address, a payout destination is not yet usable or, for a till, not yet on the till's Privy allowlist, or a till
// would go past its per-transfer or 24-hour cap. The cap check holds a transaction-scoped advisory lock per till and asset, so no two replicas both fit under one cap.

package signing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

var ErrSigningPaused = errors.New("signing: business has signing paused")

var ErrWalletNotActive = errors.New("signing: sending wallet is not active")

var ErrReconciliationMismatch = errors.New("signing: sending wallet has an open reconciliation mismatch")

var ErrMovementClosed = errors.New("signing: movement is not queued or in progress")

var ErrDestinationNotReady = errors.New("signing: payout destination is not active yet")

var ErrDestinationNotAllowlisted = errors.New("signing: payout destination is not on the till's allowlist yet")

var ErrNoFloatRule = errors.New("signing: till has no float rule for this asset")

var ErrOverTransferCap = errors.New("signing: amount is over the till's per-transfer cap")

var ErrOverDailyCap = errors.New("signing: amount would take the till over its 24-hour cap")

// Party is one end of a movement: the wallet or place money leaves from or arrives at.
type Party struct {
	Address          string
	PrivyWalletID    string
	PlatformWalletID *uuid.UUID
	PlatformRole     string
	Status           string
	Kind             string
}

// Gate runs the checks that must pass before a movement leg is signed.
type Gate struct {
	now func() time.Time
	rec *Recorder
}

// NewGate returns a gate that reads the current time from the database clock's caller, normally time.Now.
func NewGate(now func() time.Time) *Gate {
	if now == nil {
		now = time.Now
	}
	return &Gate{now: now}
}

// RecordTo has the gate write every refusal it makes to the signature record through r.
func (g *Gate) RecordTo(r *Recorder) *Gate {
	g.rec = r
	return g
}

// Check refuses the leg unless every rule passes; with lockCaps it also share-locks the movement and takes the till's cap lock, so call it inside the transaction that marks the leg signing.
func (g *Gate) Check(ctx context.Context, db bun.IDB, mv model.Movement, leg model.MovementLeg, from Party, lockCaps bool) error {
	err := g.check(ctx, db, mv, leg, from, lockCaps)
	if err == nil || g.rec == nil {
		return err
	}
	w := walletRef{Address: from.Address, Kind: from.Kind, ChainID: &leg.ChainID}
	return errors.Join(err, g.rec.refuse(ForMovement(ctx, mv, leg), w, gateSigned(leg), err))
}

// check runs the gate's rules in order and returns the first refusal.
func (g *Gate) check(ctx context.Context, db bun.IDB, mv model.Movement, leg model.MovementLeg, from Party, lockCaps bool) error {
	if err := checkMovementOpen(ctx, db, mv.ID, lockCaps); err != nil {
		return err
	}
	if err := checkAppNotPaused(ctx, db, mv.AppID); err != nil {
		return err
	}
	if from.Status != "active" {
		return ErrWalletNotActive
	}
	if err := checkNoMismatch(ctx, db, leg.ChainID, from.Address); err != nil {
		return err
	}
	if err := g.checkDestination(ctx, db, mv); err != nil {
		return err
	}
	if from.PlatformRole == "till" {
		if err := checkAllowlisted(ctx, db, mv); err != nil {
			return err
		}
	}
	if from.PlatformRole == "till" && from.PlatformWalletID != nil {
		return checkTillCaps(ctx, db, mv, *from.PlatformWalletID, lockCaps)
	}
	return nil
}

// checkMovementOpen reads the movement's current status, holding a share lock when lock is set, and refuses unless it is queued or in progress.
func checkMovementOpen(ctx context.Context, db bun.IDB, movementID uuid.UUID, lock bool) error {
	var mv model.Movement
	q := db.NewSelect().Model(&mv).Column("status").Where("id = ?", movementID)
	if lock {
		q = q.For("SHARE")
	}
	if err := q.Scan(ctx); err != nil {
		return fmt.Errorf("signing: read movement: %w", err)
	}
	if mv.Status != "queued" && mv.Status != "in_progress" {
		return ErrMovementClosed
	}
	return nil
}

// checkAppNotPaused refuses when the movement belongs to a business whose signing is paused.
func checkAppNotPaused(ctx context.Context, db bun.IDB, appID *int) error {
	if appID == nil {
		return nil
	}
	var app model.App
	if err := db.NewSelect().Model(&app).Column("signing_paused_at").Where("app_id = ?", *appID).Scan(ctx); err != nil {
		return fmt.Errorf("signing: read app: %w", err)
	}
	if app.SigningPausedAt != nil {
		return ErrSigningPaused
	}
	return nil
}

// checkNoMismatch refuses when reconciliation found the sending address out of step with the ledger and nobody has resolved it.
func checkNoMismatch(ctx context.Context, db bun.IDB, chainID, address string) error {
	n, err := db.NewSelect().Table("reconciliation_result").
		Where("chain_id = ?", chainID).
		Where("address = ?", address).
		Where("status = 'mismatch'").
		Count(ctx)
	if err != nil {
		return fmt.Errorf("signing: read reconciliation: %w", err)
	}
	if n > 0 {
		return ErrReconciliationMismatch
	}
	return nil
}

// checkDestination refuses a payout whose destination is not active or still inside its 24-hour wait.
func (g *Gate) checkDestination(ctx context.Context, db bun.IDB, mv model.Movement) error {
	if mv.ToPayoutDestinationID == nil || mv.AppID == nil {
		return nil
	}
	var dest model.PayoutDestination
	err := db.NewSelect().Model(&dest).
		Where("app_id = ?", *mv.AppID).
		Where("id = ?", *mv.ToPayoutDestinationID).
		Scan(ctx)
	if err != nil {
		return fmt.Errorf("signing: read payout destination: %w", err)
	}
	if dest.Status != "active" || dest.RemovedAt != nil || g.now().Before(dest.ActiveFrom) {
		return ErrDestinationNotReady
	}
	return nil
}

// TillAllowlistPrefix starts the idempotency key of every intent that adds a payout destination to a till's allowlist.
const TillAllowlistPrefix = "till_allowlist:add:"

// TillAllowlistKey is the idempotency key of the intent that adds a payout destination to its till's Privy allowlist.
func TillAllowlistKey(destinationID uuid.UUID) string {
	return TillAllowlistPrefix + destinationID.String()
}

// checkAllowlisted refuses a till payout until Privy has confirmed its destination is on the till's allowlist.
func checkAllowlisted(ctx context.Context, db bun.IDB, mv model.Movement) error {
	if mv.ToPayoutDestinationID == nil || mv.AppID == nil {
		return nil
	}
	n, err := db.NewSelect().Table("provider_call").
		Where("app_id = ?", *mv.AppID).
		Where("provider = 'privy'").
		Where("idempotency_key = ?", TillAllowlistKey(*mv.ToPayoutDestinationID)).
		Where("status = 'succeeded'").
		Count(ctx)
	if err != nil {
		return fmt.Errorf("signing: read allowlist intent: %w", err)
	}
	if n == 0 {
		return ErrDestinationNotAllowlisted
	}
	return nil
}

// checkTillCaps refuses a till send over its per-transfer cap or over its cap for the last 24 hours, counting other live sends.
func checkTillCaps(ctx context.Context, db bun.IDB, mv model.Movement, tillID uuid.UUID, lockCaps bool) error {
	if lockCaps {
		if err := lock.AdvisoryXact(ctx, db, fmt.Sprintf("till_cap:%s:%d", tillID, mv.AssetID)); err != nil {
			return fmt.Errorf("signing: lock till cap: %w", err)
		}
	}
	var rule model.TillFloatRule
	err := db.NewSelect().Model(&rule).
		Where("till_wallet_id = ?", tillID).
		Where("asset_id = ?", mv.AssetID).
		Scan(ctx)
	if err != nil {
		return ErrNoFloatRule
	}
	if rule.MaxPerTransfer != nil && mv.Amount.Cmp(*rule.MaxPerTransfer) > 0 {
		return ErrOverTransferCap
	}
	if rule.MaxPerDay == nil {
		return nil
	}
	sent, err := sentLastDay(ctx, db, tillID, mv)
	if err != nil {
		return err
	}
	if sent.Add(mv.Amount).Cmp(*rule.MaxPerDay) > 0 {
		return ErrOverDailyCap
	}
	return nil
}

// sentLastDay adds up the other movements from the till in this asset that have a leg signed, sent or confirmed in the last 24 hours.
func sentLastDay(ctx context.Context, db bun.IDB, tillID uuid.UUID, mv model.Movement) (model.Amount, error) {
	var total model.Amount
	err := db.QueryRowContext(ctx, `
		select coalesce(sum(m.amount), 0)::text
		  from movement m
		 where m.from_platform_wallet_id = ?
		   and m.asset_id = ?
		   and m.id <> ?
		   and m.status not in ('failed', 'cancelled')
		   and exists (select 1 from movement_leg l
		                where l.movement_id = m.id
		                  and l.status in ('signing', 'broadcast', 'confirmed')
		                  and l.created_at > now() - interval '24 hours')`,
		tillID, mv.AssetID, mv.ID).Scan(&total)
	if err != nil {
		return model.Amount{}, fmt.Errorf("signing: sum till sends: %w", err)
	}
	return total, nil
}
