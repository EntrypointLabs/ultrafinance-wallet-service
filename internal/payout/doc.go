// Package payout lets a business save the places it can be paid back and ask
// for its money back, and moves that money out.
//
// # How it works
//
// A payout destination is a bank account (held by the fiat provider; we keep
// its reference) or a USDC address. A new destination waits 24 hours before
// it can be used, and the app's owners are told through the outbox. Removing
// one only marks it removed, and is refused while a payout to it is open.
//
// A payout first moves the amount from the treasury or fee revenue into a
// held ledger account (payout_hold), so it cannot be spent twice. Dispatch
// then decides how it leaves:
//
//   - USDC within the reserve's spending limit is paid from the till on the
//     destination's chain: a queued movement the signing worker sends.
//   - Larger USDC payouts are queued as a reserve movement and handed to the
//     ReserveQueue, which builds the Safe or Squads transaction for the 2-of-3
//     staff signers.
//   - Bank payouts are handed to the fiat provider, keyed by the payout id,
//     and recorded as an outgoing fiat transfer. Once sent, a payout is only
//     failed when the provider refuses it for good (fiat.RejectedError);
//     any other error is retried with the same reference, whatever happened
//     to the destination since.
//
// A payout dispatch fails on one row at a time: that row waits out a doubling
// delay in work_backoff, so it never stops the payouts queued behind it.
//
// When the money has left, MovementCompleted or SettleFiat posts
// payout_complete; on failure or cancellation the hold is released with
// payout_release. Both emit payout.completed or payout.failed. Every state
// change is guarded on the current status, so running any step twice does
// nothing the second time. CheckDestination is exported so the signer can
// check the destination again immediately before it signs.
package payout
