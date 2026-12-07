// Resolves intent rows in provider_call and platform_provider_call that a crash or timeout left open. It never calls
// a provider or resends anything: it reads the state of the row the intent was for and settles the intent only when
// that state decides it. Work still in progress is left to its own worker and flagged once it is stuck; anything it
// cannot decide is marked unknown, and staff are alerted when the intent could move money or change where it goes.

package intentcheck

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
)

// These are the alert codes this package raises.
const (
	CodeStuck   = "intent_stuck"
	CodeUnknown = "intent_unknown"
)

// lockName is the advisory lock that lets one replica at a time run a pass.
const lockName = "intentcheck:pass"

// batch is the most open intents of each table one pass looks at.
const batch = 500

// moneyTargets are the kinds of row whose intents can move money or change where it may go.
var moneyTargets = map[string]bool{
	"movement_leg": true, "movement": true, "payout": true, "fiat_transfer": true, "reserve_proposal": true, "payout_destination": true,
}

// openStatuses lists, per kind of row, the states in which that row's own worker is still driving it.
var openStatuses = map[string][]string{
	"movement_leg":     {"pending", "signing", "broadcast"},
	"movement":         {"requested", "queued", "in_progress"},
	"payout":           {"requested", "held", "sending"},
	"fiat_transfer":    {"pending", "processing"},
	"reserve_proposal": {"pending", "prepared", "executed"},
}

// Alert describes one intent that needs a person.
type Alert struct {
	CallID   uuid.UUID
	Platform bool
	Provider string
	Op       string
	Target   string
	Code     string
	Since    time.Time
	Detail   string
}

// Alerter tells staff about an intent that needs a person.
type Alerter interface {
	Intent(ctx context.Context, a Alert) error
}

// Checker runs passes over open intents.
type Checker struct {
	db         *bun.DB
	alert      Alerter
	log        *zap.Logger
	staleAfter time.Duration
	stuckAfter time.Duration
	now        func() time.Time
}

// New returns a Checker that leaves intents younger than staleAfter alone and flags live work older than stuckAfter.
func New(db *bun.DB, alert Alerter, log *zap.Logger, staleAfter, stuckAfter time.Duration) *Checker {
	return &Checker{db: db, alert: alert, log: log, staleAfter: staleAfter, stuckAfter: stuckAfter, now: time.Now}
}

// verdict is what the target row says about an intent.
type verdict int

// These are the verdicts.
const (
	undecided verdict = iota
	inProgress
	succeeded
	failed
)

// RunOnce does one pass unless another replica is doing one, and returns how many intents it settled.
func (c *Checker) RunOnce(ctx context.Context) (int, error) {
	settled := 0
	_, err := lock.TryAdvisory(ctx, c.db, lockName, func(ctx context.Context) error {
		var err error
		settled, err = c.pass(ctx)
		return err
	})
	return settled, err
}

// pass reads both intent tables and handles every open intent older than the grace period.
func (c *Checker) pass(ctx context.Context) (int, error) {
	before := c.now().Add(-c.staleAfter)
	business, err := providercall.Open(ctx, c.db, before, batch)
	if err != nil {
		return 0, err
	}
	platform, err := providercall.OpenPlatform(ctx, c.db, before, batch)
	if err != nil {
		return 0, err
	}
	settled := 0
	var errs []error
	for _, call := range append(business, platform...) {
		done, err := c.handle(ctx, call)
		if err != nil {
			errs = append(errs, fmt.Errorf("intent %s: %w", call.ID, err))
			continue
		}
		if done {
			settled++
		}
	}
	return settled, errors.Join(errs...)
}

// handle settles, flags or marks unknown one intent, and reports whether it settled it.
func (c *Checker) handle(ctx context.Context, call model.ProviderCall) (bool, error) {
	v, ref, err := c.judge(ctx, call)
	if err != nil {
		return false, err
	}
	target := ledger.Value(call.TargetType)
	switch v {
	case succeeded:
		return true, providercall.MarkSucceeded(ctx, c.db, call, ref)
	case failed:
		return true, providercall.MarkFailed(ctx, c.db, call, errors.New(ref))
	case inProgress:
		if c.now().Sub(call.CreatedAt) >= c.stuckAfter {
			return false, c.raise(ctx, call, CodeStuck, "its "+target+" is still in progress long after the call")
		}
		return false, nil
	}
	if call.Status != providercall.StatusPending {
		return false, nil
	}
	if err := providercall.MarkUnknown(ctx, c.db, call, errors.New("left pending; the intent checker could not tell whether the call landed")); err != nil {
		return false, err
	}
	c.log.Warn("intent marked unknown", zap.Stringer("intent", call.ID), zap.String("provider", call.Provider), zap.String("operation", call.Operation))
	if moneyTargets[target] {
		return false, c.raise(ctx, call, CodeUnknown, "nothing on our side shows whether it landed; check the provider")
	}
	return false, nil
}

// judge reads the intent's target row and decides what it says, with the provider reference or failure reason.
func (c *Checker) judge(ctx context.Context, call model.ProviderCall) (verdict, string, error) {
	target := ledger.Value(call.TargetType)
	if call.TargetID == nil || target == "" {
		return undecided, "", nil
	}
	if target == "movement_leg" {
		return c.judgeLeg(ctx, *call.TargetID)
	}
	open, ok := openStatuses[target]
	if !ok {
		return undecided, "", nil
	}
	var status string
	err := c.db.NewSelect().Table(target).Column("status").Where("id = ?", *call.TargetID).Scan(ctx, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return undecided, "", nil
	}
	if err != nil {
		return undecided, "", fmt.Errorf("read %s: %w", target, err)
	}
	switch {
	case slices.Contains(open, status):
		return inProgress, "", nil
	case target == "payout" && status == "cancelled":
		return failed, "payout cancelled before it was sent", nil
	}
	return undecided, "", nil
}

// judgeLeg decides a signing intent from its leg: a leg with a transaction was signed; a closed leg without one is
// left undecided, because a provider that signs and broadcasts in one call may have sent a transaction we never saw.
func (c *Checker) judgeLeg(ctx context.Context, id uuid.UUID) (verdict, string, error) {
	var leg model.MovementLeg
	err := c.db.NewSelect().Model(&leg).Column("status", "tx_hash").Where("id = ?", id).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return undecided, "", nil
	}
	if err != nil {
		return undecided, "", fmt.Errorf("read movement_leg: %w", err)
	}
	switch {
	case slices.Contains(openStatuses["movement_leg"], leg.Status):
		return inProgress, "", nil
	case leg.TxHash != nil:
		return succeeded, *leg.TxHash, nil
	default:
		return undecided, "", nil
	}
}

// raise sends one alert for an intent.
func (c *Checker) raise(ctx context.Context, call model.ProviderCall, code, detail string) error {
	if c.alert == nil {
		return nil
	}
	return c.alert.Intent(ctx, Alert{
		CallID: call.ID, Platform: call.Platform, Provider: call.Provider, Op: call.Operation, Target: ledger.Value(call.TargetType),
		Code: code, Since: call.CreatedAt, Detail: detail,
	})
}
