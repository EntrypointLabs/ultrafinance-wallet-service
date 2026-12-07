// Package main is walletsmoke, a command line check that walks a running wallet
// service through its real money flows on a test network, one step at a time,
// and stops at the first step that fails.
//
// # How it works
//
// It talks to the service only over its HTTP API: business routes under /v1
// with an API key, staff routes under /admin/v1 with a staff token. It holds no
// private keys and signs nothing; every transfer is made by the service itself.
//
// The steps run in this order: health and network check, platform setup
// (reserves, tills, spending limits and float rules all active), deposit
// addresses, waiting for the treasury to hold enough USDC, allocating to a test
// customer and waiting for the movement to complete, the customer balance,
// deallocating, an optional payout to a saved USDC address, recent ledger
// transactions, and a reconciliation run with no open mismatch.
//
// Every write carries an Idempotency-Key built from --run-id and the step name,
// so running the tool again with the same run id repeats nothing: the service
// returns what the first run made. A new payout destination only becomes
// usable 24 hours after it is added; the tool never works around that. Rerun
// with the same --run-id after the wait, or pass --skip-wait to stop before the
// payout.
//
// The tool refuses to run when the service says it is on mainnet, unless
// --i-know-this-is-mainnet is given. If the service does not say which network
// it is on, --network testnet must be passed to confirm it.
package main
