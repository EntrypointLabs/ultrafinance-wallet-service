// Builds every .sql file of this directory into the program with go:embed and returns them as the list the
// bun migrator applies in file name order, together with the names of the wallet service's own bookkeeping
// tables so its migrations never mix with the vendoring service's in the shared database. Apply migrates and
// seeds under one advisory lock, so replicas starting together queue and the work is done once.

package migrations

import (
	"context"
	"embed"

	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
)

// These are the tables where the wallet service's migrator records what it applied and holds its lock.
const (
	TableName      = "wallet_bun_migrations"
	LocksTableName = "wallet_bun_migration_locks"
	lockName       = "wallet:migrate"
)

// files holds every SQL migration shipped inside the binary.
//
//go:embed *.sql
var files embed.FS

// New returns the list of migrations found in the embedded SQL files.
func New() (*migrate.Migrations, error) {
	m := migrate.NewMigrations()
	if err := m.Discover(files); err != nil {
		return nil, err
	}
	return m, nil
}

// NewMigrator returns a migrator for this service's migrations that keeps its records in the wallet tables.
func NewMigrator(db *bun.DB) (*migrate.Migrator, error) {
	list, err := New()
	if err != nil {
		return nil, err
	}
	return migrate.NewMigrator(db, list, migrate.WithTableName(TableName), migrate.WithLocksTableName(LocksTableName)), nil
}

// Apply runs every pending wallet migration and then seeds the network's chains and assets, one replica at a time.
func Apply(ctx context.Context, db *bun.DB, network string) (*migrate.MigrationGroup, error) {
	migrator, err := NewMigrator(db)
	if err != nil {
		return nil, err
	}
	return postgres.Migrate(ctx, db, lockName, migrator, func(ctx context.Context) error {
		_, err := seed.Apply(ctx, db, network)
		return err
	})
}
