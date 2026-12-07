// Package movement reads movements for the API and runs the worker that carries
// out movements made of one HyperCore action, such as funding a customer or a
// staff sweep of the builder wallet to the HyperCore till.
//
// # How it works
//
// A movement is one instruction to move coins from one place to one place.
// The code that owns a kind (allocations, deallocations, builder sweeps) inserts the movement row and its
// own ledger post in one transaction; this package then does the rest:
//
//   - The worker picks open movements on the hypercore_action route. For each
//     one it opens a leg attempt in a transaction: it takes a Hyperliquid nonce
//     for the sending address from wallet_nonce, stores it on the leg with the
//     leg's reference hl:<sender>:<nonce> (the name the chain reader gives the
//     same send, so it links the transfer instead of calling it unattributed),
//     runs the signing gate and writes the provider_call intent, then commits.
//   - Only after that commit does it send the usdSend, and every send, a resend
//     included, runs the signing gate again first: a business paused after the
//     first try is never signed for again. A retry of the same attempt reuses
//     the stored nonce, so Hyperliquid can apply it at most once.
//   - If the send's outcome is unknown, or Privy was busy or unreachable while
//     signing (nothing was sent), the leg stays broadcast. The next pass looks
//     for the transfer in the sender's ledger updates before it sends again,
//     still with the same nonce. An update matches by nonce; without a nonce it
//     matches only when it is the one send of that amount to that destination.
//     When it is found by hash, the leg keeps that hash as its reference.
//   - On success the leg, the movement and the owner's Completer (which posts
//     the ledger and the webhook) are written in one transaction. On a clear
//     refusal the leg and movement fail and the Completer undoes its effect.
//
// With WithSolana set, the worker also carries out fund_customer and customer_return movements on the same_chain
// route on Solana (see solana.go): one transfer leg signed through the signer, its signature and blockhash height
// stored before it is broadcast, checked rather than resent, and dropped for a new attempt once the blockhash
// expires unseen. A till-paid leg keeps its fee payer's spend, fees, rent and the SOL float, as its gas for package gas.
//
// A movement whose pass fails waits in work_backoff (package backoff) before it
// is listed again, so a stuck movement never holds up the ones behind it.
//
// Every step is guarded on the current status, so running the worker twice, or
// after a crash at any point, finishes each movement once.
package movement
