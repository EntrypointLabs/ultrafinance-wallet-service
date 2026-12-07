// Package main is the wallet service program: it serves the HTTP API for
// treasuries, customer allocations, movements, payouts and the ledger, and it
// can also bring the wallet tables up to date.
//
// # How it works
//
// The program reads its settings from the environment (package config), sets
// up logging and connects to Postgres. A missing or invalid setting stops it
// before anything else happens.
//
// Run with the single argument "migrate", it reads only the server and
// database settings, logs in as MIGRATE_POSTGRES_USER and applies every wallet
// migration not applied yet, holding the wallet migration lock. The vendoring
// service's migrations must have run first, and that login must be able to
// create roles and change table owners.
//
// Run with "verify-checkpoints", it loads only the database, reconciler and
// anchor settings, recomputes every ledger and signature record checkpoint,
// checks each chain of checkpoints and compares each anchored digest with S3, exiting 1 on the first
// difference.
//
// Run with no argument, it refuses to start unless its login is a uf_app member
// that is not a superuser, owns no table and holds no ledger_owner or
// uf_platform role. It opens two more pools, one as a uf_platform member and
// one as a uf_reconciler member, builds the outside clients (Privy, the EVM and
// Solana nodes, Hyperliquid, Circle's Iris, Redis for shared rate limits) and
// every service, and starts every background worker on this replica through
// the kit's worker loop, which backs off and alerts staff when a round keeps
// failing: chain readers per chain, movements, transit, payouts and the till
// payout allowlist, the reserve, unattributed returns, deposit sweep retries,
// gas, fee release, float refills and ceilings, settlement, builder fee approvals and claims, referral accrual and payouts, the intent check,
// reconciliation, housekeeping and the reclaim of Solana burn event accounts.
// Each claims its work with locks, so any number of replicas can run them. It
// then fetches the public keys for staff and service tokens, builds the web
// server and its guards (a secret API key with a scope for every /v1 route, an
// active staff member for /admin/v1, a service token for /internal/v1, and a
// per-caller rate limit shared through Redis), hands each domain package its
// routers, mounts the fiat webhook and the API reference at /docs, and listens
// until an interrupt or terminate signal. On a signal /readyz turns red, no new
// worker round starts, running requests get the shutdown timeout and running
// rounds get half of it.
//
// Parts that are not built yet fail closed instead of pretending to succeed:
// housekeeping.NotConfiguredStore when no anchor bucket is set (refused on
// mainnet), and fees.NoPrices until the price service exists, so gas is not
// held up front and business gas charges wait in gas_charge_pending.
//
// Any failure is logged and the program exits with code 1.
package main
