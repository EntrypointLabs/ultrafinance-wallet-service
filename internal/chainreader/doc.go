// Package chainreader reads every token transfer that touches one of our
// addresses on one chain into onchain_transfer, and confirms each one once
// the chain has buried it deep enough.
//
// # How it works
//
// A Source hides the chain: EVM logs, Solana token accounts or HyperCore
// ledger updates all come back as Observed transfers with a block number and
// block hash. Scan does one pass for one chain:
//
//  1. If the block the cursor points at has a new hash, the chain reorganised.
//     Unconfirmed rows in the last ReorgDepth blocks whose block hash no longer
//     matches are marked reorged, and the cursor steps back to the last block
//     whose hash still matches.
//  2. The next batch of blocks is read. Each transfer that touches a reserve,
//     till, gas wallet, deposit address or customer wallet is inserted once,
//     unique on chain, transaction and position; a reorged row seen again is
//     brought back. A transfer whose transaction is one of our movement legs
//     is linked to that leg. HyperCore sends are named hl:<sender>:<nonce>
//     when Hyperliquid gives the nonce, the reference the leg already holds.
//  3. The cursor moves to the last block read, only if nobody moved it first.
//  4. Rows buried by chain.confirmations_required blocks whose block hash still
//     matches are confirmed one by one, each in its own transaction, and the
//     Handler is called inside it for every row not linked to a leg. The
//     deposit package is that Handler: it credits deposits and records funds
//     nobody asked for. A transfer between two of our own addresses is never
//     handed to it: it is linked to the one open or recent leg that sent that
//     amount from that sender to that receiver, or, if there is not exactly
//     one, marked internal with nothing posted and sent to staff.
//  5. A row that fails to confirm is skipped until its wait in work_backoff is
//     over, so it never stops the rows behind it; staff hear on its first
//     failure.
//
// Every write is safe to repeat, so two readers or a crash between steps cost
// nothing but a second look. Native coin transfers leave no token event and
// are not seen here; reconciliation checks those balances.
package chainreader
