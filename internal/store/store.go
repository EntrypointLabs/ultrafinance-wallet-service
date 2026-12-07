// Small database helpers shared by every package: time-ordered ids (UUID version 7), the current time cut to
// the microseconds Postgres keeps, a transaction wrapper, the page request used by lists, and the lookup of a
// chain's active USDC asset. Wrap and
// Affected read the Postgres error code and turn "no rows", unique, foreign key and check failures into
// ErrNotFound, ErrConflict and ErrInvalid, keeping the original error attached.

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the Postgres error codes the service reacts to.
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
	codeCheckViolation      = "23514"
)

var ErrNotFound = errors.New("not found")

var ErrConflict = errors.New("conflicts with existing data")

var ErrInvalid = errors.New("invalid values")

// Page asks for the next slice of a list: up to Limit rows that come after the row with id After.
type Page struct {
	Limit int
	After uuid.UUID
}

// NewID returns a new time-ordered row id.
func NewID() uuid.UUID {
	return uuid.Must(uuid.NewV7())
}

// Now returns the current time rounded the way Postgres stores it.
func Now() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// InTx runs fn inside one database transaction and rolls back if fn fails.
func InTx(ctx context.Context, db *bun.DB, fn func(ctx context.Context, tx bun.Tx) error) error {
	return db.RunInTx(ctx, nil, fn)
}

// Wrap turns database errors into ErrNotFound, ErrConflict or ErrInvalid and leaves other errors as they are.
func Wrap(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errors.Join(ErrNotFound, err)
	}
	var pgErr pgdriver.Error
	if errors.As(err, &pgErr) {
		switch pgErr.Field('C') {
		case codeUniqueViolation:
			return errors.Join(ErrConflict, err)
		case codeForeignKeyViolation, codeCheckViolation:
			return errors.Join(ErrInvalid, err)
		}
	}
	return err
}

// Affected returns ErrNotFound when a write that should have changed one row changed none.
func Affected(res sql.Result, err error) error {
	if err != nil {
		return Wrap(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// USDC loads the active USDC asset of one chain.
func USDC(ctx context.Context, db bun.IDB, chainID string) (model.Asset, error) {
	var a model.Asset
	err := db.NewSelect().Model(&a).Where("chain_id = ?", chainID).Where("unit = 'USDC'").Where("status = 'active'").Scan(ctx)
	return a, Wrap(err)
}
