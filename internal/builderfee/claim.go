// The claim worker: under one advisory lock across replicas, it reads the builder wallet's unclaimed rewards and,
// once they reach the minimum, has the builder wallet sign claimRewards (and nothing else) and submits it. The ledger
// already holds the fees, so a claim posts nothing; a platform audit event records each claim sent.

package builderfee

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// claimLock names the advisory lock that lets one replica claim at a time.
const claimLock = "builder_claim"

// ClaimVenue is the part of the Hyperliquid client the claimer needs; *hyperliquid.Client is one.
type ClaimVenue interface {
	UnclaimedRewards(ctx context.Context, account string) (string, error)
	ClaimRewards(account string, nonce int64) (hyperliquid.L1Action, error)
	SubmitL1(ctx context.Context, a hyperliquid.L1Action, sig hyperliquid.Signature) error
}

// TypedSigner signs EIP-712 typed data for one of our wallets; *signing.AddressSigner is one.
type TypedSigner interface {
	SignTypedData(ctx context.Context, account string, typedDataJSON []byte) ([]byte, error)
}

// Claimer collects the builder wallet's fees from Hyperliquid.
type Claimer struct {
	db     *bun.DB
	venue  ClaimVenue
	signer TypedSigner
	min    decimal.Decimal
	now    func() time.Time
	log    *zap.Logger
}

// NewClaimer returns a claimer that claims once at least min USDC is unclaimed; db must connect as a uf_app member.
func NewClaimer(db *bun.DB, v ClaimVenue, s TypedSigner, min decimal.Decimal, log *zap.Logger) *Claimer {
	if log == nil {
		log = zap.NewNop()
	}
	return &Claimer{db: db, venue: v, signer: s, min: min, now: time.Now, log: log}
}

// RunOnce claims the builder's rewards when they reach the minimum and returns 1 when a claim was accepted.
func (c *Claimer) RunOnce(ctx context.Context) (int, error) {
	claimed := 0
	_, err := lock.TryAdvisory(ctx, c.db, claimLock, func(ctx context.Context) error {
		var err error
		claimed, err = c.claim(ctx)
		return err
	})
	return claimed, err
}

// claim does the work of RunOnce while the lock is held.
func (c *Claimer) claim(ctx context.Context) (int, error) {
	builder, err := signing.ActiveBuilder(ctx, c.db)
	if err != nil || builder == "" {
		return 0, err
	}
	raw, err := c.venue.UnclaimedRewards(ctx, builder)
	if err != nil {
		return 0, fmt.Errorf("builderfee: read unclaimed rewards: %w", err)
	}
	unclaimed, err := decimal.NewFromString(raw)
	if err != nil {
		return 0, fmt.Errorf("builderfee: unclaimed rewards %q: %w", raw, err)
	}
	if !unclaimed.IsPositive() || unclaimed.LessThan(c.min) {
		return 0, nil
	}
	action, err := c.venue.ClaimRewards(builder, c.now().UnixMilli())
	if err != nil {
		return 0, err
	}
	sctx := signing.ExpectAction(signing.WithMeta(ctx, signing.Meta{Purpose: signing.PurposeBuilderClaim}), action.ConnectionID)
	sig, err := c.signer.SignTypedData(sctx, builder, action.TypedData)
	if err != nil {
		return 0, fmt.Errorf("builderfee: sign claim: %w", err)
	}
	split, err := hyperliquid.SplitSignature(sig)
	if err != nil {
		return 0, err
	}
	err = c.venue.SubmitL1(ctx, action, split)
	if errors.Is(err, venue.ErrUnconfirmed) {
		c.log.Warn("builderfee: claim outcome unknown; the next pass reads what is still unclaimed", zap.Error(err))
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("builderfee: submit claim: %w", err)
	}
	after := map[string]any{"builder": builder, "unclaimed_usdc": unclaimed.String(), "nonce": action.Nonce}
	event := audit.Platform(workerActor, "builder_fee.claimed", "platform_wallet", builder).With(nil, after)
	return 1, audit.Record(ctx, c.db, event)
}
