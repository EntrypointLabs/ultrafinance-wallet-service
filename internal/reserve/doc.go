// Package reserve gets payouts the till cannot cover signed by the reserve's signers.
//
// # How it works
//
// The payout worker queues a business_payout movement from the reserve and calls Propose, which writes one
// reserve_proposal for it (keyed by the movement, so asking twice writes one row). The worker also re-proposes any
// such movement left without a proposal by a crash.
//
// Staff then work through /admin/v1/reserve-proposals on a uf_platform connection:
//
//   - prepare: after the signing gate passes, build the transaction. On a Safe it is an ERC-20 transfer at the
//     Safe's current nonce, stored with its SafeTx hash. On Squads it is a vault transaction at the multisig's next
//     index, stored as its compiled message, plus the two instructions a signer sends to create it and open voting.
//     Each waiting transaction gets its own nonce or index, after the chain's next one and every one still open.
//   - signatures (Safe): each signer's signature is checked against the hash and the reserve's active signers;
//     once there are enough, the reply carries the execTransaction calldata anyone can send.
//   - execution (Safe): staff record the transaction that executed it.
//
// The worker, on a uf_app connection, closes proposals from what the chain shows. A Safe execution must carry an
// ExecutionSuccess for our hash from the reserve, deep enough; ExecutionFailure fails it, and anything else sends
// the proposal back to prepared. A Squads proposal is closed when its account says executed (after checking the
// stored vault transaction is ours) or rejected or cancelled; approvals are copied from it as they appear. Closing
// completes or fails the movement and the payout in one transaction, with every update guarded on the status.
//
// The worker walks every open proposal page by page each round, so one it cannot read never hides newer ones.
//
// A payout cancelled while its proposal is pending voids the proposal; once prepared, cancelling is refused.
//
// Staff can abandon a stuck proposal. It keeps its nonce or index, so nothing new is built on top of it, and the
// payout is released only once that slot is used by something else. On a Safe a zero-value cancel is built at the
// same nonce. On Squads the members are given what fits the chain: a reject while it is voted on, a cancel once it
// is approved, or, if it was never created, a do-nothing vault transaction at its index. A config change whose index
// ends up holding a vault transaction is voided rather than marked done.
package reserve
