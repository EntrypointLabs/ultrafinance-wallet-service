// Records the intents of staff platform setup in platform_provider_call through the shared providercall package.
// Platform setup marks an intent by its key alone, so this adapter looks the row up by provider and key; every
// platform setup call names one provider, which Begin keeps on the row.

package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/platformsetup"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
)

// platformIntents stores platform setup's intents in platform_provider_call.
type platformIntents struct {
	db bun.IDB
}

// Begin records the intent, or finds the one a crashed run left, before platform setup calls the provider.
func (p platformIntents) Begin(ctx context.Context, in platformsetup.Intent) error {
	if in.Provider != providercall.ProviderPrivy {
		return fmt.Errorf("platform setup intent for %q: only %q intents can be marked by key", in.Provider, providercall.ProviderPrivy)
	}
	intent := providercall.Intent{
		Provider: in.Provider, Operation: in.Operation, IdempotencyKey: in.IdempotencyKey, Request: in.Request, TargetType: in.TargetType,
	}
	if in.TargetID != uuid.Nil {
		intent.TargetID = &in.TargetID
	}
	_, err := providercall.Begin(ctx, p.db, intent)
	return err
}

// MarkSucceeded records the provider's id for the call made under the key.
func (p platformIntents) MarkSucceeded(ctx context.Context, key, providerRef string) error {
	call, err := providercall.FindPlatform(ctx, p.db, providercall.ProviderPrivy, key)
	if err != nil {
		return err
	}
	return providercall.MarkSucceeded(ctx, p.db, call, providerRef)
}

// MarkFailed records the provider's refusal of the call made under the key.
func (p platformIntents) MarkFailed(ctx context.Context, key, reason string) error {
	call, err := providercall.FindPlatform(ctx, p.db, providercall.ProviderPrivy, key)
	if err != nil {
		return err
	}
	return providercall.MarkFailed(ctx, p.db, call, errors.New(reason))
}
