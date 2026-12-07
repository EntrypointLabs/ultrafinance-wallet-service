// Package migrations carries the SQL files that create the wallet service's
// tables, built into the program so it needs no files on disk.
//
// # How it works
//
// The wallet service shares one Postgres 18 database with the vendoring
// service. The vendoring service's migrations (001: organizations, apps,
// customers and shared plumbing) must run first; this service's initial schema
// file adds 002 (wallets, movements, chain reader, reconciliation, the
// signature record and the ledger) and the grants the runtime roles need on the
// 001 tables it reads or shares.
//
// NewMigrator records applied files in wallet_bun_migrations and locks with
// wallet_bun_migration_locks, so neither service's migrator ever sees the
// other's files. Apply runs the migrator and then the chain and asset seed under
// the advisory lock "wallet:migrate", so replicas that start together wait their
// turn and only the first does any work. Migrations must run as a role allowed to create roles and
// change table owners, because 002 creates ledger_owner, uf_app, uf_platform
// and uf_reconciler and hands the ledger tables to ledger_owner. The service
// itself must never connect as that role.
//
// A file must be named <14 digit timestamp>_<name>.up.sql. To change the
// schema, add a new file; never edit one that has already been applied.
//
// The rules the schema follows, which the Go code relies on:
//
//   - Amounts are whole base units in numeric(78,0), never floats.
//   - The ledger can only be written through ledger_post(); its tables refuse
//     updates, deletes and direct inserts from every runtime role.
//   - Outside the ledger the Go code owns state changes, and column grants stop
//     it rewriting addresses or payout details once written.
package migrations
