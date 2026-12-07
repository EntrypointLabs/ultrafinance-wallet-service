// Package fees sets a business's fees aside before money moves and settles them once the real fee is known.
//
// # How it works
//
// Before a business movement that will cost gas or a Circle fee is signed, the
// Estimator prices the fee in USDC with a safety margin, and Hold moves that
// amount from the business's treasury into its business_fee_held account
// (fee_hold), in the same transaction that creates the movement or payout. If
// the treasury cannot cover the amount plus the fee, ledger_post refuses and
// the request fails with 402. While no price source can price the chain's
// native coin, the gas part is not held and the movement goes ahead: the gas is
// recorded and charged once a price exists (see the gas package). Circle's fee
// is quoted in USDC, so it is always held. Any other estimate failure, such as
// the chain's RPC being down, refuses the movement with 503.
//
// A hold belongs to one reference: the payout it was made for, or else the
// movement. When a leg's real fee is known, Settle posts gas_charge or
// fee_charge, taking the fee from that reference's hold first and the rest
// from the treasury. If the treasury cannot cover the rest, Settle charges
// what it can, writes a fee.shortfall audit event and alerts staff.
//
// Once a reference is closed and every fee under it is settled, the Releaser
// gives what is left of its hold back with fee_release. Every step locks the
// reference with a transaction advisory lock and posts under a key built from
// leg, movement or payout ids, so replicas running the same work post it once.
//
// # The Prices contract
//
// Prices is what the future fiat-value service implements. Rate(ctx, from, to)
// returns the price of one whole coin of unit from (ETH, SOL, HYPE) in unit to
// (USDC) at the time of the call, and a short name of where it came from, which
// is stored as rate_source on the ledger transaction it prices. The price must
// be positive; amounts are converted with it and rounded up. When the source
// has no price for a coin it returns an error wrapping ErrPriceUnavailable:
// holds then skip gas and gas charges wait in gas_charge_pending. Any other
// error is treated as a temporary failure and retried. NoPrices is the stand-in
// that prices nothing.
package fees
