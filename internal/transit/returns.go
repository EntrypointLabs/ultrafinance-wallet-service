// Sends unattributed coins back to the exact address they came from, always out of the chain's 2-of-3 reserve and
// never from a hot wallet. A claim and a return of one transfer take the same lock and the transfer row, and each
// acts only on a transfer still unattributed with nothing claimed, so one transfer is never both credited and sent
// back. RequestReturn records the staff request and writes the first return movement, keyed by the transfer, in one
// transaction; a failed return is retried as a new movement keyed by its attempt number once every earlier attempt
// has failed and its proposal is closed. Coins outside the reserve are swept there first; the return waits until
// the latest sweep attempt completes, and a failed sweep is tried again as the next attempt of that sweep.

package transit

import (
	"context"
	"errors"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the movement kinds of an unattributed return and of the till sweep that may come before it.
const (
	KindUnattributedReturn = "unattributed_return"
	KindTillToReserve      = "till_to_reserve"
)

// These are the audit actions recorded once when staff ask for a return and once for each retry of a failed one.
const (
	ActionReturnRequested = "ledger.unattributed_return_requested"
	ActionReturnRetried   = "ledger.unattributed_return_retried"
)

// These are the attributions of a transfer nobody asked for, and of one staff credited to a business.
const (
	AttributionUnattributed = "unattributed"
	AttributionClaimed      = "claimed"
)

var (
	ErrNotReturnable     = fmt.Errorf("transit: transfer is not a confirmed unattributed arrival in a known token: %w", store.ErrInvalid)
	ErrReturnUnsupported = fmt.Errorf("transit: returns from customer wallets are not supported: %w", store.ErrInvalid)
	ErrNoReturnToRetry   = fmt.Errorf("transit: no return of this transfer was requested yet: %w", store.ErrInvalid)
	ErrAttemptOutOfOrder = fmt.Errorf("transit: a retry must name the next attempt number: %w", store.ErrConflict)
	ErrReturnInFlight    = fmt.Errorf("transit: an earlier return of this transfer has not failed: %w", store.ErrConflict)
	ErrAlreadyClaimed    = fmt.Errorf("transit: this transfer was already credited to a business, so it cannot be sent back: %w", store.ErrConflict)
)

// Returns creates the movements that send unattributed coins back to their sender.
type Returns struct {
	db *bun.DB
}

// NewReturns returns a Returns that writes through db, a uf_app connection.
func NewReturns(db *bun.DB) *Returns {
	return &Returns{db: db}
}

// ReturnKey is the movement key of the return of one on-chain transfer.
func ReturnKey(onchainTransferID uuid.UUID) string {
	return ledger.Key(KindUnattributedReturn, onchainTransferID)
}

// ReturnAttemptKey is the movement key of one attempt to return a transfer; the first attempt keeps ReturnKey.
func ReturnAttemptKey(onchainTransferID uuid.UUID, attempt int) string {
	if attempt <= 1 {
		return ReturnKey(onchainTransferID)
	}
	return ledger.Key(KindUnattributedReturn, onchainTransferID, attempt)
}

// TillSweepKey is the movement key of the first sweep that moves one unattributed till arrival to the reserve.
func TillSweepKey(onchainTransferID uuid.UUID) string {
	return ledger.Key(KindTillToReserve, onchainTransferID)
}

// UnattributedLock names the lock a claim and a return of one transfer both take, so only one of them can win.
func UnattributedLock(onchainTransferID uuid.UUID) string {
	return "unattributed:" + onchainTransferID.String()
}

// LockUnattributed takes the lock a claim and a return of a transfer share, then locks and reads the transfer row; call it first in the transaction.
func LockUnattributed(ctx context.Context, tx bun.IDB, onchainTransferID uuid.UUID) (model.OnchainTransfer, error) {
	var t model.OnchainTransfer
	if err := lock.AdvisoryXact(ctx, tx, UnattributedLock(onchainTransferID)); err != nil {
		return t, err
	}
	err := tx.NewSelect().Model(&t).Where("id = ?", onchainTransferID).For("UPDATE").Scan(ctx)
	if err != nil {
		return t, fmt.Errorf("transit: on-chain transfer %s: %w", onchainTransferID, store.Wrap(err))
	}
	return t, nil
}

// StillReturnable locks a transfer as LockUnattributed does and refuses it if it may no longer be sent back; the reserve calls it right before building a return.
func StillReturnable(ctx context.Context, tx bun.IDB, onchainTransferID uuid.UUID) error {
	t, err := LockUnattributed(ctx, tx, onchainTransferID)
	if err != nil {
		return err
	}
	return checkReturnable(ctx, tx, t)
}

// checkReturnable refuses a transfer that staff credited to a business, or that is not a confirmed unattributed arrival in a known token.
func checkReturnable(ctx context.Context, db bun.IDB, t model.OnchainTransfer) error {
	if t.Attribution == AttributionClaimed {
		return ErrAlreadyClaimed
	}
	if t.Status != "confirmed" || t.Attribution != AttributionUnattributed || t.AssetID == nil {
		return ErrNotReturnable
	}
	claimed, err := db.NewSelect().Table("ledger_transaction").
		Where("idempotency_key = ?", ledger.Key(ledger.KindUnattributedClaim, t.ID)).Exists(ctx)
	if err != nil {
		return fmt.Errorf("transit: claim of transfer %s: %w", t.ID, err)
	}
	if claimed {
		return ErrAlreadyClaimed
	}
	return nil
}

// RequestReturn records actor's request and queues the return, sweeping the coins to the reserve first, in one transaction; asking twice does nothing new.
func (r *Returns) RequestReturn(ctx context.Context, onchainTransferID uuid.UUID, actor audit.Actor, reason string) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		t, err := LockUnattributed(ctx, tx, onchainTransferID)
		if err != nil {
			return err
		}
		asked, err := tx.NewSelect().Table("movement").Where("idempotency_key = ?", ReturnKey(t.ID)).Exists(ctx)
		if err != nil || asked {
			return err
		}
		if err := checkReturnable(ctx, tx, t); err != nil {
			return err
		}
		event := audit.Platform(actor, ActionReturnRequested, "onchain_transfer", t.ID.String()).Because(reason)
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
		_, err = queueReturn(ctx, tx, t, ReturnKey(t.ID))
		return err
	})
}

// RetryReturn starts and audits the given attempt once every earlier one failed, reporting whether it made it; asking again finds the same one.
func (r *Returns) RetryReturn(ctx context.Context, onchainTransferID uuid.UUID, attempt int, actor audit.Actor, reason string) (model.Movement, bool, error) {
	var mv model.Movement
	created := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		t, err := LockUnattributed(ctx, tx, onchainTransferID)
		if err != nil {
			return err
		}
		earlier, err := returnAttempts(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		key := ReturnAttemptKey(t.ID, attempt)
		for _, e := range earlier {
			if e.IdempotencyKey == key {
				mv = e
				return nil
			}
		}
		if err := checkReturnable(ctx, tx, t); err != nil {
			return err
		}
		if err := retryable(ctx, tx, earlier, attempt); err != nil {
			return err
		}
		if mv, err = queueReturn(ctx, tx, t, key); err != nil {
			return err
		}
		created = true
		return audit.Record(ctx, tx, audit.Platform(actor, ActionReturnRetried, "movement", mv.ID.String()).Because(reason))
	})
	return mv, created, err
}

// returnAttempts lists every return movement made for a transfer, oldest first.
func returnAttempts(ctx context.Context, db bun.IDB, onchainTransferID uuid.UUID) ([]model.Movement, error) {
	var attempts []model.Movement
	err := db.NewSelect().Model(&attempts).Where("kind = ?", KindUnattributedReturn).
		Where("return_onchain_transfer_id = ?", onchainTransferID).OrderExpr("created_at").Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("transit: returns of transfer %s: %w", onchainTransferID, err)
	}
	return attempts, nil
}

// closed reports whether every given return attempt failed or was cancelled and none still has an open reserve proposal.
func closed(ctx context.Context, db bun.IDB, attempts []model.Movement) (bool, error) {
	if len(attempts) == 0 {
		return true, nil
	}
	ids := make([]uuid.UUID, 0, len(attempts))
	for _, e := range attempts {
		if e.Status != MovementFailed && e.Status != "cancelled" {
			return false, nil
		}
		ids = append(ids, e.ID)
	}
	open, err := db.NewSelect().Table("reserve_proposal").Where("movement_id in (?)", bun.List(ids)).
		Where("status not in ('completed','failed','void')").Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("transit: open proposals of returns: %w", err)
	}
	return !open, nil
}

// ReturnsClosed reports whether no return of a transfer could still pay: none was made, or every one failed with its proposal closed.
func ReturnsClosed(ctx context.Context, db bun.IDB, onchainTransferID uuid.UUID) (bool, error) {
	attempts, err := returnAttempts(ctx, db, onchainTransferID)
	if err != nil {
		return false, err
	}
	return closed(ctx, db, attempts)
}

// retryable checks a new attempt may start: it is the next attempt, and every earlier one failed with its proposal closed.
func retryable(ctx context.Context, tx bun.Tx, earlier []model.Movement, attempt int) error {
	if len(earlier) == 0 {
		return ErrNoReturnToRetry
	}
	if attempt != len(earlier)+1 {
		return ErrAttemptOutOfOrder
	}
	done, err := closed(ctx, tx, earlier)
	if err != nil {
		return err
	}
	if !done {
		return ErrReturnInFlight
	}
	return nil
}

// queueReturn writes the return movement under key from the chain's reserve, sweeping the coins there first if needed, and returns the stored row.
func queueReturn(ctx context.Context, tx bun.Tx, t model.OnchainTransfer, key string) (model.Movement, error) {
	reserve, err := activeReserve(ctx, tx, t.ChainID)
	if err != nil {
		return model.Movement{}, err
	}
	status, err := sweepFirst(ctx, tx, t, reserve)
	if err != nil {
		return model.Movement{}, err
	}
	mv := model.Movement{
		AppID: t.AppID, Kind: KindUnattributedReturn, AssetID: *t.AssetID, Amount: t.Amount, Route: RouteSameChain,
		FromPlatformWalletID: &reserve.ID, ToExternalAddress: &t.FromAddress, ReturnOnchainTransferID: &t.ID,
		Status: status, IdempotencyKey: key,
	}
	_, err = tx.NewInsert().Model(&mv).ExcludeColumn("created_at", "updated_at", "completed_at").
		On("conflict (idempotency_key) do nothing").Exec(ctx)
	if err != nil {
		return model.Movement{}, fmt.Errorf("transit: queue return: %w", err)
	}
	var stored model.Movement
	if err := tx.NewSelect().Model(&stored).Where("idempotency_key = ?", key).Scan(ctx); err != nil {
		return model.Movement{}, fmt.Errorf("transit: read return: %w", err)
	}
	return stored, nil
}

// sweepFirst queues the sweep that brings a transfer's coins to the reserve and returns the status the return starts in.
func sweepFirst(ctx context.Context, tx bun.Tx, t model.OnchainTransfer, reserve model.PlatformWallet) (string, error) {
	switch {
	case t.DepositAddressID != nil:
		_, err := QueueSweep(ctx, tx, t)
		return MovementRequested, err
	case t.PlatformWalletID != nil && *t.PlatformWalletID == reserve.ID:
		return MovementQueued, nil
	case t.PlatformWalletID != nil:
		var w model.PlatformWallet
		if err := tx.NewSelect().Model(&w).Where("id = ?", *t.PlatformWalletID).Scan(ctx); err != nil {
			return "", fmt.Errorf("transit: platform wallet %s: %w", *t.PlatformWalletID, err)
		}
		if w.Custody != "privy" {
			return MovementQueued, nil
		}
		sweep := model.Movement{
			Kind: KindTillToReserve, AssetID: *t.AssetID, Amount: t.Amount, Route: RouteSameChain,
			FromPlatformWalletID: &w.ID, ToPlatformWalletID: &reserve.ID, Status: MovementRequested, IdempotencyKey: TillSweepKey(t.ID),
		}
		_, err := queueSweepAttempt(ctx, tx, sweep)
		return MovementRequested, err
	}
	return "", ErrReturnUnsupported
}

// activeReserve reads the active reserve on a chain.
func activeReserve(ctx context.Context, db bun.IDB, chainID string) (model.PlatformWallet, error) {
	var reserve model.PlatformWallet
	err := db.NewSelect().Model(&reserve).
		Where("role = 'reserve'").Where("chain_id = ?", chainID).Where("status = 'active'").Limit(1).Scan(ctx)
	if err != nil {
		return reserve, errors.Join(ErrNoReserve, err)
	}
	return reserve, nil
}

// ReturnSweepKey is the key of the first attempt of the sweep a return of this transfer waits on, or "" when its coins arrived at the reserve.
func ReturnSweepKey(t model.OnchainTransfer) string {
	switch {
	case t.DepositAddressID != nil:
		return SweepKey(t.ID)
	case t.PlatformWalletID != nil:
		return TillSweepKey(t.ID)
	}
	return ""
}
