// Writes the intent row before the service asks an outside provider to create or move something: in 001's
// provider_call for a business's call, in platform_provider_call for our own. Begin inserts the row with the key that
// will be sent (or finds the one a crashed run left) and refuses a key reused for a different request; the caller
// commits, calls the provider with that key, then records the outcome. Lock serialises replicas on one intent.

package providercall

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the providers an intent may name.
const (
	ProviderPrivy       = "privy"
	ProviderHyperliquid = "hyperliquid"
	ProviderKYB         = "kyb"
	ProviderKMS         = "kms"
	ProviderSafe        = "safe"
	ProviderSquads      = "squads"
	ProviderCCTP        = "cctp"
	ProviderFiat        = "fiat"
	ProviderSigner      = "signer"
)

// These are the states of an intent.
const (
	StatusPending   = "pending"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusUnknown   = "unknown"
)

// platformTable is where intents for UltraFinance's own calls live.
const platformTable = "platform_provider_call"

var ErrKeyReused = errors.New("providercall: idempotency key already used for a different request")

// Intent describes one call about to be made to an outside provider; a nil AppID makes it a platform intent.
type Intent struct {
	AppID          *int
	Provider       string
	Operation      string
	IdempotencyKey string
	Request        any
	TargetType     string
	TargetID       *uuid.UUID
}

// LockName is the advisory lock name for an intent, the same for every replica making the same call.
func LockName(in Intent) string {
	app := "platform"
	if in.AppID != nil {
		app = fmt.Sprint(*in.AppID)
	}
	return "provider_call:" + app + ":" + in.Provider + ":" + in.IdempotencyKey
}

// Lock holds a transaction-scoped advisory lock on the intent, so replicas making the same call queue.
func Lock(ctx context.Context, tx bun.IDB, in Intent) error {
	return lock.AdvisoryXact(ctx, tx, LockName(in))
}

// Begin records the intent, or returns the one already recorded for the same owner, provider and key.
func Begin(ctx context.Context, db bun.IDB, in Intent) (model.ProviderCall, error) {
	raw, err := json.Marshal(in.Request)
	if err != nil {
		return model.ProviderCall{}, fmt.Errorf("providercall: encode request: %w", err)
	}
	hash := sha256.Sum256(raw)
	row := model.ProviderCall{
		ID:             store.NewID(),
		Platform:       in.AppID == nil,
		Provider:       in.Provider,
		Operation:      in.Operation,
		IdempotencyKey: in.IdempotencyKey,
		RequestHash:    hash[:],
		TargetID:       in.TargetID,
	}
	if in.AppID != nil {
		row.AppID = *in.AppID
	}
	if in.TargetType != "" {
		row.TargetType = &in.TargetType
	}
	insert := db.NewInsert().Model(&row)
	if row.Platform {
		insert = insert.ModelTableExpr(platformTable).ExcludeColumn("app_id").On("conflict (provider, idempotency_key) do nothing")
	} else {
		insert = insert.On("conflict (app_id, provider, idempotency_key) do nothing")
	}
	if _, err := insert.Exec(ctx); err != nil {
		return model.ProviderCall{}, fmt.Errorf("providercall: insert: %w", err)
	}
	found := model.ProviderCall{Platform: row.Platform}
	read := db.NewSelect().Model(&found).Where("provider = ?", in.Provider).Where("idempotency_key = ?", in.IdempotencyKey)
	if row.Platform {
		read = read.ModelTableExpr(platformTable + " AS provider_call").ExcludeColumn("app_id")
	} else {
		read = read.Where("app_id = ?", row.AppID)
	}
	if err := read.Scan(ctx); err != nil {
		return model.ProviderCall{}, fmt.Errorf("providercall: read: %w", err)
	}
	found.Platform = row.Platform
	if subtle.ConstantTimeCompare(found.RequestHash, hash[:]) != 1 || found.Operation != in.Operation {
		return model.ProviderCall{}, ErrKeyReused
	}
	return found, nil
}

// MarkSucceeded records that the provider did the work and the id it gave the result.
func MarkSucceeded(ctx context.Context, db bun.IDB, call model.ProviderCall, providerRef string) error {
	return mark(ctx, db, call, StatusSucceeded, &providerRef, nil)
}

// MarkFailed records that the provider refused the call, with its error.
func MarkFailed(ctx context.Context, db bun.IDB, call model.ProviderCall, cause error) error {
	msg := cause.Error()
	return mark(ctx, db, call, StatusFailed, nil, &msg)
}

// MarkUnknown records that the call timed out or broke off, so the reconciler must ask the provider what happened.
func MarkUnknown(ctx context.Context, db bun.IDB, call model.ProviderCall, cause error) error {
	msg := cause.Error()
	return mark(ctx, db, call, StatusUnknown, nil, &msg)
}

// mark moves an unfinished intent to a new state and counts the attempt; a finished intent is left alone.
func mark(ctx context.Context, db bun.IDB, call model.ProviderCall, status string, providerRef, lastError *string) error {
	update := db.NewUpdate().Model((*model.ProviderCall)(nil)).
		Set("status = ?", status).
		Set("provider_ref = coalesce(?, provider_ref)", providerRef).
		Set("last_error = ?", lastError).
		Set("attempts = attempts + 1").
		Set("updated_at = now()").
		Where("id = ?", call.ID).
		Where("status in (?)", bun.In([]string{StatusPending, StatusUnknown}))
	if call.Platform {
		update = update.ModelTableExpr(platformTable + " AS provider_call")
	} else {
		update = update.Where("app_id = ?", call.AppID)
	}
	if _, err := update.Exec(ctx); err != nil {
		return fmt.Errorf("providercall: mark %s: %w", status, err)
	}
	return nil
}

// Open lists business intents still pending or unknown that were created before the given time, oldest first.
func Open(ctx context.Context, db bun.IDB, before time.Time, limit int64) ([]model.ProviderCall, error) {
	var rows []model.ProviderCall
	err := db.NewSelect().Model(&rows).
		Where("status in (?)", bun.In([]string{StatusPending, StatusUnknown})).
		Where("created_at < ?", before).
		Order("created_at").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("providercall: list open: %w", err)
	}
	return rows, nil
}

// OpenPlatform lists platform intents still pending or unknown that were created before the given time, oldest first.
func OpenPlatform(ctx context.Context, db bun.IDB, before time.Time, limit int64) ([]model.ProviderCall, error) {
	var rows []model.ProviderCall
	err := db.NewSelect().Model(&rows).ModelTableExpr(platformTable+" AS provider_call").ExcludeColumn("app_id").
		Where("status in (?)", bun.In([]string{StatusPending, StatusUnknown})).
		Where("created_at < ?", before).
		Order("created_at").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("providercall: list open platform: %w", err)
	}
	for i := range rows {
		rows[i].Platform = true
	}
	return rows, nil
}

// FindPlatform returns the platform intent recorded for a provider and key.
func FindPlatform(ctx context.Context, db bun.IDB, provider, key string) (model.ProviderCall, error) {
	row := model.ProviderCall{Platform: true}
	err := db.NewSelect().Model(&row).ModelTableExpr(platformTable+" AS provider_call").ExcludeColumn("app_id").
		Where("provider = ?", provider).Where("idempotency_key = ?", key).Scan(ctx)
	if err != nil {
		return model.ProviderCall{}, fmt.Errorf("providercall: find platform intent %s: %w", key, err)
	}
	row.Platform = true
	return row, nil
}

// Succeeded reports whether a business's intent is already recorded as done, so a replay can skip work only a new call needs.
func Succeeded(ctx context.Context, db bun.IDB, in Intent) (bool, error) {
	if in.AppID == nil {
		return false, errors.New("providercall: succeeded needs a business intent")
	}
	done, err := db.NewSelect().Model((*model.ProviderCall)(nil)).
		Where("app_id = ?", *in.AppID).
		Where("provider = ?", in.Provider).
		Where("idempotency_key = ?", in.IdempotencyKey).
		Where("status = ?", StatusSucceeded).
		Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("providercall: read intent %s: %w", in.IdempotencyKey, err)
	}
	return done, nil
}
