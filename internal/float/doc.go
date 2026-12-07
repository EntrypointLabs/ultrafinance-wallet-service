// Package float keeps every till between the low and high marks of its till_float_rule.
//
// # How it works
//
// The Worker reads each till's USDC balance from the ledger. When it is below low_water and no refill is already
// on its way, it creates one movement that brings the till back to target:
//
//   - a till whose source is the reserve on the same chain pulls through the reserve's spending limit
//     (reserve_to_till, same_chain): the Safe Allowance Module on Base, a Squads spending limit on Solana;
//   - a till whose source is another till (the HyperCore till, fed by the Base till) is refilled over CCTP at
//     standard speed (till_rebalance, cctp_standard), into HyperCore through Circle's forwarder.
//
// It never asks for more than the spending limit has left. When the limit, or the source till, cannot cover the
// refill it pulls what it can and alerts staff through the Alerter. The movement's key is built from the till's
// last ledger entry and the number of its refills that failed or were cancelled, so a failed refill is followed by a
// new one even while the balance is unchanged. Creation holds a Postgres transaction advisory lock on the till and
// checks again for an open refill, so any number of replicas, or a rerun, keep one live refill per till. The
// transit.Executor carries the movement out and books it; refills are our own cost and are never charged to a business.
//
// When a till's balance is above its high_water, the Worker instead sends the surplus, down to target and at most the
// till's max_per_transfer at once, back toward the 2-of-3 reserve: a Base or Solana till straight to the active
// reserve on its chain (till_to_reserve, same_chain), the HyperCore till to the till it refills from over CCTP
// (till_rebalance, cctp_standard), whose own ceiling then sends it on to the reserve. Sweeps share the till's lock
// with refills, so a till never has a refill and a sweep, or two sweeps, on their way at once; a failed sweep is
// followed by a new one under a key that counts failed sweeps. A till with no high_water is never swept.
package float
