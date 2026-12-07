// Turns a credited business deposit into a deposit_sweep movement from the deposit address to the reserve on the
// same chain; DepositSweeps does the same for the deposit processor, inside its crediting transaction. The first
// attempt's key is built from the on-chain transfer id and each later attempt adds its number, so asking twice
// returns the same movement and a new attempt is only written once the latest one failed; RetryFailed does that
// for failed deposit sweeps after a doubling wait. The Executor carries a sweep out and posts it when it confirms.

package transit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

var (
	ErrNotSweepable = errors.New("transit: transfer is not a confirmed arrival at a business deposit address")
	ErrNotCredited  = errors.New("transit: deposit has not been credited to the business yet")
	ErrNoReserve    = errors.New("transit: no active reserve on this chain")
)

// Sweeper creates sweep movements for credited deposits.
type Sweeper struct {
	db *bun.DB
}

// NewSweeper returns a sweeper that writes through db.
func NewSweeper(db *bun.DB) *Sweeper {
	return &Sweeper{db: db}
}

// SweepKey is the movement key of the first attempt of the sweep for one on-chain transfer.
func SweepKey(onchainTransferID uuid.UUID) string {
	return ledger.Key(KindDepositSweep, onchainTransferID)
}

// RequestSweep sweeps one confirmed, credited deposit to the reserve; asking twice returns the same movement, and after a failed attempt starts the next.
func (s *Sweeper) RequestSweep(ctx context.Context, onchainTransferID uuid.UUID) (model.Movement, error) {
	var t model.OnchainTransfer
	if err := s.db.NewSelect().Model(&t).Where("id = ?", onchainTransferID).Scan(ctx); err != nil {
		return model.Movement{}, fmt.Errorf("transit: on-chain transfer %s: %w", onchainTransferID, err)
	}
	if err := sweepable(t); err != nil {
		return model.Movement{}, err
	}
	credited, err := s.db.NewSelect().Table("ledger_transaction").
		Where("onchain_transfer_id = ?", t.ID).Where("kind = ?", ledger.KindBusinessDeposit).Exists(ctx)
	if err != nil {
		return model.Movement{}, fmt.Errorf("transit: check deposit credit: %w", err)
	}
	if !credited {
		return model.Movement{}, ErrNotCredited
	}
	return QueueSweep(ctx, s.db, t)
}

// DepositSweeps queues sweeps for the deposit processor inside the transaction that credits each deposit.
type DepositSweeps struct{}

// RequestSweep reads the confirmed transfer through tx and queues its sweep there, so the credit and the sweep commit together.
func (DepositSweeps) RequestSweep(ctx context.Context, tx bun.Tx, req deposit.SweepRequest) error {
	var t model.OnchainTransfer
	if err := tx.NewSelect().Model(&t).Where("id = ?", req.OnchainTransferID).Scan(ctx); err != nil {
		return fmt.Errorf("transit: on-chain transfer %s: %w", req.OnchainTransferID, err)
	}
	_, err := QueueSweep(ctx, tx, t)
	return err
}

// QueueSweep writes the sweep movement for a confirmed arrival at a deposit address through db, which may be the
// transaction that is crediting it; asking twice returns the same movement.
func QueueSweep(ctx context.Context, db bun.IDB, t model.OnchainTransfer) (model.Movement, error) {
	if err := sweepable(t); err != nil {
		return model.Movement{}, err
	}
	reserve, err := activeReserve(ctx, db, t.ChainID)
	if err != nil {
		return model.Movement{}, err
	}
	m := model.Movement{
		AppID: t.AppID, Kind: KindDepositSweep, AssetID: *t.AssetID, Amount: t.Amount, Route: RouteSameChain,
		FromDepositAddressID: t.DepositAddressID, ToPlatformWalletID: &reserve.ID,
		Status: MovementRequested, IdempotencyKey: SweepKey(t.ID),
	}
	return queueSweepAttempt(ctx, db, m)
}

// sweepAttemptKey is the key of attempt number attempt of the sweep whose first attempt has key first.
func sweepAttemptKey(first string, attempt int) string {
	if attempt <= 1 {
		return first
	}
	return fmt.Sprintf("%s:%d", first, attempt)
}

// sweepClosed reports whether a sweep attempt ended without moving the coins.
func sweepClosed(status string) bool {
	return status == MovementFailed || status == "cancelled"
}

// LatestSweep returns the newest attempt of the sweep whose first attempt has key first, and how many attempts were made; none is zero.
func LatestSweep(ctx context.Context, db bun.IDB, first string) (model.Movement, int, error) {
	n, err := db.NewSelect().Model((*model.Movement)(nil)).
		Where("(idempotency_key = ? or starts_with(idempotency_key, ?))", first, first+":").Count(ctx)
	attempts := int(n)
	if err != nil || attempts == 0 {
		return model.Movement{}, 0, err
	}
	var latest model.Movement
	if err := db.NewSelect().Model(&latest).Where("idempotency_key = ?", sweepAttemptKey(first, attempts)).Scan(ctx); err != nil {
		return latest, 0, fmt.Errorf("transit: read sweep %s: %w", first, err)
	}
	return latest, attempts, nil
}

// queueSweepAttempt writes sweep m as its next attempt when none exists or the latest failed, else returns the latest, so one sweep is ever live.
func queueSweepAttempt(ctx context.Context, db bun.IDB, m model.Movement) (model.Movement, error) {
	latest, attempts, err := LatestSweep(ctx, db, m.IdempotencyKey)
	if err != nil {
		return latest, err
	}
	if attempts > 0 && !sweepClosed(latest.Status) {
		return latest, nil
	}
	m.IdempotencyKey = sweepAttemptKey(m.IdempotencyKey, attempts+1)
	_, err = db.NewInsert().Model(&m).ExcludeColumn("created_at", "updated_at", "completed_at").
		On("conflict (idempotency_key) do nothing").Exec(ctx)
	if err != nil {
		return model.Movement{}, fmt.Errorf("transit: create sweep: %w", err)
	}
	var found model.Movement
	if err := db.NewSelect().Model(&found).Where("idempotency_key = ?", m.IdempotencyKey).Scan(ctx); err != nil {
		return model.Movement{}, fmt.Errorf("transit: read sweep: %w", err)
	}
	return found, nil
}

// failedSweep is the transfer behind a deposit sweep that failed.
type failedSweep struct {
	TransferID uuid.UUID `bun:"transfer_id"`
}

// RetryFailed starts the next attempt of each deposit sweep whose attempts all failed and whose wait is over, and returns how many it started.
func (s *Sweeper) RetryFailed(ctx context.Context) (int, error) {
	var due []failedSweep
	err := s.db.NewRaw(`
		select distinct split_part(m.idempotency_key, ':', 2)::uuid as transfer_id
		from movement m
		where m.kind = ? and m.status in ('failed', 'cancelled')
		  and not exists (
		    select 1 from movement other
		    where other.kind = m.kind
		      and split_part(other.idempotency_key, ':', 2) = split_part(m.idempotency_key, ':', 2)
		      and other.status not in ('failed', 'cancelled'))
		limit 100`, KindDepositSweep).Scan(ctx, &due)
	if err != nil {
		return 0, fmt.Errorf("transit: list failed sweeps: %w", err)
	}
	started := 0
	var errs []error
	for _, d := range due {
		ok, err := s.retry(ctx, d.TransferID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			started++
		}
	}
	return started, errors.Join(errs...)
}

// retry starts the next sweep attempt for one transfer if its latest failed long enough ago, and reports whether it did.
func (s *Sweeper) retry(ctx context.Context, transferID uuid.UUID) (bool, error) {
	latest, attempts, err := LatestSweep(ctx, s.db, SweepKey(transferID))
	if err != nil || attempts == 0 || !sweepClosed(latest.Status) {
		return false, err
	}
	if time.Since(latest.UpdatedAt) < backoff.Delay(attempts) {
		return false, nil
	}
	var t model.OnchainTransfer
	if err := s.db.NewSelect().Model(&t).Where("id = ?", transferID).Scan(ctx); err != nil {
		return false, fmt.Errorf("transit: on-chain transfer %s: %w", transferID, err)
	}
	_, err = QueueSweep(ctx, s.db, t)
	return err == nil, err
}

// sweepable refuses a transfer that is not a confirmed arrival at one of a business's deposit addresses.
func sweepable(t model.OnchainTransfer) error {
	if t.Status != "confirmed" || t.DepositAddressID == nil || t.AppID == nil || t.AssetID == nil {
		return ErrNotSweepable
	}
	return nil
}
