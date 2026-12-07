// Package testdb gives each test its own empty database with the vendoring
// service's schema (001) and the wallet service's schema (002) applied, the
// way they share one database in production.
//
// # How it works
//
// New reads POSTGRES_TEST_DSN, the address of a Postgres 18 server on which
// the test user may create databases and roles. Without it the test is
// skipped. Otherwise New creates a database with a random name, applies 001
// and then 002 with their separate migration records, and drops it when the
// test ends.
//
// New returns three connections. Admin is the superuser and is only for
// fixtures. App and Platform are login roles that are members of uf_app and
// uf_platform: run the code under test through them, so the ledger's grants
// and triggers apply exactly as they do in production.
//
// Seed inserts the testnet chains and assets. App, Customer, ConsoleUser and
// PlatformUser insert one valid row each. FundTreasury credits a business
// the way real money arrives, through a completed fiat transfer and a
// fiat_deposit posting. LedgerBalanced fails the test unless every unit's
// entries net to zero; call it at the end of every suite that posts.
//
// The package is for tests only and must not be imported by service code.
package testdb
