// Runs one outside call behind a provider_call intent, under an advisory lock on the intent's key so only one
// replica makes the call at a time: the intent is written and committed first, a finished intent is not called
// again, and the outcome is recorded after the caller has saved the result. A Privy answer Privy would replay
// for the same key is recorded as unknown, so the next attempt sends a fresh key while the lookup by external id
// stops a second wallet being made.

package provisioning

import (
	"context"
	"errors"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

var ErrProviderRefused = errors.New("provisioning: provider refused the request")

// step is one outside call: what to record, how to make it, and how to save what it returned.
type step struct {
	intent providercall.Intent
	call   func(ctx context.Context, key string) (string, error)
	save   func(ctx context.Context, ref string) error
}

// run makes the call once per intent, one replica at a time, and returns the provider's id for the result.
func run(ctx context.Context, db *bun.DB, s step) (string, error) {
	var ref string
	err := lock.Advisory(ctx, db, providercall.LockName(s.intent), func(ctx context.Context) error {
		var err error
		ref, err = call(ctx, db, s)
		return err
	})
	return ref, err
}

// call makes the call behind its intent while the intent's lock is held.
func call(ctx context.Context, db bun.IDB, s step) (string, error) {
	row, err := providercall.Begin(ctx, db, s.intent)
	if err != nil {
		return "", err
	}
	switch row.Status {
	case providercall.StatusSucceeded:
		if row.ProviderRef != nil {
			return *row.ProviderRef, nil
		}
	case providercall.StatusFailed:
		return "", fmt.Errorf("%w: %s %s", ErrProviderRefused, row.Provider, row.Operation)
	}
	ref, err := s.call(ctx, attemptKey(row))
	if err != nil {
		return "", record(ctx, db, row, err)
	}
	if err := s.save(ctx, ref); err != nil {
		return "", err
	}
	if err := providercall.MarkSucceeded(ctx, db, row, ref); err != nil {
		return "", err
	}
	return ref, nil
}

// attemptKey is the key sent to the provider: the intent's key, with the attempt number after a lost answer.
func attemptKey(row model.ProviderCall) string {
	if row.Attempts == 0 {
		return row.IdempotencyKey
	}
	return fmt.Sprintf("%s-r%d", row.IdempotencyKey, row.Attempts)
}

// record stores a failed call as refused or unknown and returns the error to hand back.
func record(ctx context.Context, db bun.IDB, row model.ProviderCall, cause error) error {
	var apiErr *privy.APIError
	if errors.As(cause, &apiErr) && !apiErr.Retryable() && !apiErr.NeedsNewKey() {
		if err := providercall.MarkFailed(ctx, db, row, cause); err != nil {
			return errors.Join(cause, err)
		}
		return errors.Join(ErrProviderRefused, cause)
	}
	if err := providercall.MarkUnknown(ctx, db, row, cause); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}
