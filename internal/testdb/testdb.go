// Package testdb has test helpers for a real Postgres 18. New reads POSTGRES_TEST_DSN (skipping without it), creates a
// random database, applies the vendoring then the wallet migrations, and drops it afterwards; it returns a superuser
// connection for fixtures and uf_app, uf_platform and uf_reconciler logins. FundTreasury credits a business through a
// fiat transfer.
package testdb

import (
	"context"
	"maps"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	vendoring "github.com/EntrypointLabs/ultrafinance-vendoring-service/migrations"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/migrations"
)

// dsnEnv names the environment variable holding the address of a Postgres 18 server tests may create databases on.
const dsnEnv = "POSTGRES_TEST_DSN"

// These are the login roles tests run the code under test as, and the password both use.
const (
	AppRole        = "wallet_test_app"
	PlatformRole   = "wallet_test_platform"
	ReconcilerRole = "wallet_test_reconciler"
	rolePassword   = "wallet_test"
)

// These are the chain ids the seeded testnet rows use.
const (
	ChainBase      = seed.ChainBase
	ChainSolana    = seed.ChainSolana
	ChainHyperEVM  = seed.ChainHyperEVM
	ChainHyperCore = seed.ChainHyperCore
)

// DB holds the four connections to one test database.
type DB struct {
	Admin      *postgres.DB
	App        *postgres.DB
	Platform   *postgres.DB
	Reconciler *postgres.DB
}

// Assets holds the id of every seeded asset.
type Assets = seed.Assets

// New creates a fresh database with 001 and 002 applied and returns its connections; it skips without POSTGRES_TEST_DSN.
func New(t *testing.T) DB {
	t.Helper()
	admin, cfg := database(t)
	wallet, err := migrations.NewMigrator(admin.DB)
	if err != nil {
		t.Fatalf("load wallet migrations: %v", err)
	}
	run(t, context.Background(), wallet)
	createLoginRoles(t, admin)
	app := connectAs(t, cfg, AppRole)
	platform := connectAs(t, cfg, PlatformRole)
	reconciler := connectAs(t, cfg, ReconcilerRole)
	t.Cleanup(func() {
		_ = app.Close()
		_ = platform.Close()
		_ = reconciler.Close()
	})
	return DB{Admin: admin, App: app, Platform: platform, Reconciler: reconciler}
}

// Vendoring creates a fresh database with only the vendoring service's 001 applied and returns the superuser connection.
func Vendoring(t *testing.T) *postgres.DB {
	t.Helper()
	admin, _ := database(t)
	return admin
}

// database creates a randomly named database with the vendoring migrations applied and drops it when the test ends.
func database(t *testing.T) (*postgres.DB, postgres.Config) {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skip(dsnEnv + " not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse %s: %v", dsnEnv, err)
	}
	password, _ := u.User.Password()
	cfg := postgres.Config{
		Host:     u.Hostname(),
		Port:     u.Port(),
		User:     u.User.Username(),
		Password: password,
		Database: strings.TrimPrefix(u.Path, "/"),
		SSLMode:  u.Query().Get("sslmode"),
	}
	ctx := context.Background()
	root, err := postgres.New(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	name := "wtest_" + suffix(24)
	if _, err := root.ExecContext(ctx, "create database "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	cfg.Database = name
	admin, err := postgres.New(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		_ = admin.Close()
		_, _ = root.ExecContext(ctx, "drop database "+name+" with (force)")
		_ = root.Close()
	})
	list, err := vendoring.New()
	if err != nil {
		t.Fatalf("load vendoring migrations: %v", err)
	}
	run(t, ctx, migrate.NewMigrator(admin.DB, list))
	return admin, cfg
}

// run initialises a migrator's records table and applies every pending migration.
func run(t *testing.T, ctx context.Context, m *migrate.Migrator) {
	t.Helper()
	if err := m.Init(ctx); err != nil {
		t.Fatalf("init migrations: %v", err)
	}
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// createLoginRoles makes the three test login roles once per server; roles are shared by every test database.
func createLoginRoles(t *testing.T, db *postgres.DB) {
	t.Helper()
	ctx := context.Background()
	for role, member := range map[string]string{AppRole: "uf_app", PlatformRole: "uf_platform", ReconcilerRole: "uf_reconciler"} {
		_, err := db.ExecContext(ctx, `do $$ begin
			create role `+role+` login password '`+rolePassword+`' in role `+member+`;
		exception when duplicate_object or unique_violation then null;
		end $$`)
		if err != nil {
			t.Fatalf("create role %s: %v", role, err)
		}
	}
}

// connectAs opens a connection to the test database as one of the test login roles.
func connectAs(t *testing.T, cfg postgres.Config, role string) *postgres.DB {
	t.Helper()
	cfg.User, cfg.Password = role, rolePassword
	db, err := postgres.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as %s: %v", role, err)
	}
	return db
}

// Seed inserts the testnet chains and their USDC and native assets, exactly as a sandbox deployment does, and returns the asset ids.
func Seed(t *testing.T, db bun.IDB) Assets {
	t.Helper()
	assets, err := seed.Apply(context.Background(), db, seed.Testnet)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return assets
}

// App inserts an organization and a live app in it and returns the app.
func App(t *testing.T, db bun.IDB) model.App {
	t.Helper()
	ctx := context.Background()
	var orgID int
	err := db.QueryRowContext(ctx,
		"insert into organization (slug, legal_name, display_name, country_of_registration, status) values (?, 'Test Org Ltd', 'Test Org', 'NG', 'active') returning id",
		"org-"+suffix(12)).Scan(&orgID)
	if err != nil {
		t.Fatalf("insert organization: %v", err)
	}
	app := model.App{OrganizationID: orgID, Name: "Test App", Slug: "app-" + suffix(12), Status: "live"}
	insert(t, db, &app)
	return app
}

// Customer inserts an active end customer of the app and returns it.
func Customer(t *testing.T, db bun.IDB, app model.App) model.Customer {
	t.Helper()
	c := model.Customer{AppID: app.AppID, RefHMAC: []byte(suffix(32))}
	insert(t, db, &c)
	return c
}

// ConsoleUser inserts an active console user with a unique email and returns it.
func ConsoleUser(t *testing.T, db bun.IDB) model.ConsoleUser {
	t.Helper()
	u := model.ConsoleUser{Email: "user-" + suffix(12) + "@example.com", FullName: "Test User"}
	insert(t, db, &u)
	return u
}

// TradingPolicy saves the next version of the app's trading policy with the given columns set and returns its version.
func TradingPolicy(t *testing.T, db bun.IDB, appID int, columns map[string]any) int {
	t.Helper()
	ctx := context.Background()
	var last int
	err := db.NewSelect().Table("app_trading_policy").ColumnExpr("coalesce(max(version), 0)").Where("app_id = ?", appID).Scan(ctx, &last)
	if err != nil {
		t.Fatalf("read trading policy version: %v", err)
	}
	row := map[string]any{"app_id": appID, "version": last + 1, "changed_by_actor": "test"}
	maps.Copy(row, columns)
	if _, err := db.NewInsert().Model(&row).TableExpr("app_trading_policy").Exec(ctx); err != nil {
		t.Fatalf("insert trading policy: %v", err)
	}
	return last + 1
}

// PlatformUser inserts an active staff member with the given role and returns it.
func PlatformUser(t *testing.T, db bun.IDB, role string) model.PlatformUser {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	u := model.PlatformUser{ID: id, Subject: id.String(), Email: "staff-" + suffix(12) + "@example.com", FullName: "Test Staff", Role: role}
	insert(t, db, &u)
	return u
}

// FundTreasury credits the app's USDC treasury with amount through a completed fiat transfer, posted as the app role, and returns the treasury account.
func FundTreasury(t *testing.T, d DB, app model.App, assetID int, amount model.Amount) model.LedgerAccount {
	t.Helper()
	ctx := context.Background()
	fiat := model.FiatTransfer{
		AppID: app.AppID, Direction: "in", Provider: "test", ProviderRef: suffix(16), Currency: "USD",
		FiatAmountMinor: 100, AssetID: &assetID, USDCAmount: &amount, Status: "completed", CompletedAt: ledger.Ptr(time.Now()),
	}
	insert(t, d.Admin, &fiat)
	transit, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountInTransit, Unit: "USDC", AssetID: &assetID, TransitRoute: ledger.Ptr(ledger.TransitFiat)})
	if err != nil {
		t.Fatalf("transit account: %v", err)
	}
	treasury, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &app.AppID})
	if err != nil {
		t.Fatalf("treasury account: %v", err)
	}
	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind:           ledger.KindFiatDeposit,
		AppID:          &app.AppID,
		IdempotencyKey: ledger.Key(ledger.KindFiatDeposit, fiat.ID),
		FiatTransferID: &fiat.ID,
		Entries: []ledger.Entry{
			{AccountID: transit.ID, Direction: ledger.Debit, Amount: amount},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: amount},
		},
	})
	if err != nil {
		t.Fatalf("fund treasury: %v", err)
	}
	return treasury
}

// LedgerBalanced fails the test unless every unit's ledger entries net to zero; call it at the end of each suite.
func LedgerBalanced(t *testing.T, d DB) {
	t.Helper()
	if err := ledger.SumToZero(context.Background(), d.Admin); err != nil {
		t.Fatal(err)
	}
}

// insert writes one row and reads back the values the database filled in.
func insert(t *testing.T, db bun.IDB, row any) {
	t.Helper()
	if _, err := db.NewInsert().Model(row).Returning("*").Exec(context.Background()); err != nil {
		t.Fatalf("insert fixture: %v", err)
	}
}

// suffix returns random lowercase hex text of the given length, at most 32, for unique fixture values.
func suffix(n int) string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:n]
}
