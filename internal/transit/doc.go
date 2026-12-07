// Package transit carries out on-chain movements one step at a time and books each finished step in the ledger.
//
// # What it runs
//
// The Executor handles these shapes of movement; unattributed_return itself is paid by the reserve's signers
// (see package reserve) once its sweep here has landed:
//
//   - deposit_sweep: a business deposit address sends its USDC, or coins being returned, to the reserve on the same
//     chain, booked as deposit_sweep. A failed sweep is tried again as a new movement keyed by its attempt number,
//     written only once the latest attempt failed (Sweeper.RetryFailed after a doubling wait), so one is ever live.
//   - till_to_reserve: a Privy till sends unattributed coins being returned to the reserve, booked as till_return.
//   - business_payout from a till: the till sends USDC straight to a business's payout destination once the signing
//     gate has checked the destination is past its 24-hour wait and on the till's Privy allowlist. When it confirms,
//     Options.Payouts completes the payout (payout_complete and its webhook) in the same transaction; when it fails,
//     the payout fails and its hold is released. A payout from the reserve is left to package reserve.
//   - reserve_to_till: a till pulls from the reserve through the reserve's spending limit (Safe Allowance Module on
//     Base, Squads spending limit on Solana), booked as reserve_refill.
//   - any movement routed cctp_fast or cctp_standard: a burn leg on the source chain, then a mint leg on the
//     destination. The burn is booked as transit_send; the mint as transit_receive, with the fee Circle actually
//     kept (read from the attested message) as platform_expense; and, when the movement belongs to a business,
//     that fee is recharged with fee_charge, from the fee held for it first (fees.Settle). A burn into HyperCore goes through Circle's forwarder,
//     so its mint leg is observed through Iris rather than sent by us: it is done only when Iris reports the
//     forward COMPLETE with its mint transaction, and staff are alerted when it waits longer than
//     ForwardAlertAfter or Iris reports a state Circle does not document. A plain burn names the receiving
//     wallet as destinationCaller (the address itself on an EVM chain, the owner key on Solana), so only our
//     wallet can mint it. A mint that fails on chain is first checked against the destination's used nonces: a
//     message already received is settled as received. Otherwise a fast mint with an expiring attestation asks
//     Iris to attest again, and any other mint is retried on a new attempt, up to maxMintAttempts.
//   - CCTP out of HyperCore (a HyperCore till to a Base or Solana till, till_rebalance): one signed sendToEvmWithData
//     leg (hypercore_withdraw) at a nonce taken from wallet_nonce, refused before signing unless the amount is above
//     Circle's forwarding fee from a fresh quote. Hyperliquid's reply names no transaction, so the leg is confirmed by
//     finding the matching MessageSent burn on HyperEVM (see hypercore.go) and booked as transit_send; the forwarded
//     mint is then followed through Iris like any other. A burn is claimed by one leg only.
//   - Solana burns write their message into a fresh event account that co-signs the burn; its address is kept on
//     the leg and ReclaimEventAccounts gets its rent back once Circle's window has passed.
//
// # How it stays safe to repeat
//
// The service runs as several replicas. Advance holds a Postgres session advisory lock on the movement while it
// works (pg_try_advisory_lock on a dedicated connection, released on return or when the connection dies), so only
// one replica steps a movement at a time and a busy movement is simply skipped. Underneath that, every write is
// still guarded on the current status.
//
// Every step is a row in movement_leg. A leg is claimed by moving it from pending to signing with a conditional
// update, so two workers never sign the same leg. The signing gate is asked again right before the signature, and
// anything that stops a claimed leg before its hash is stored puts it back to pending, so it is claimed again
// through the gate. A transaction is signed first and its hash stored before it is broadcast, so after a crash the
// stored hash is checked on chain instead of sending again. An EVM leg keeps the nonce it took from wallet_nonce
// for every attempt, so at most one attempt can ever land; when the nonce is used but the leg's own hash is
// unknown, the receipts of the earlier attempts at that nonce are read and the one that landed takes the result,
// the later attempt being marked replaced. A leg that cannot be signed PrepareTries times and is older than
// PrepareGiveUpAfter is given up: an EVM leg's nonce is filled with a zero-value self-transfer through the signer
// so the wallet's later legs can land, staff are alerted, and the leg fails with its movement (a mint after a burn
// is dropped and tried afresh instead). A Solana leg keeps the
// last block height its blockhash is valid for in the nonce column; once that height passes and the signature is
// unknown, the leg is dropped and a new attempt row is built. Ledger posts use keys made from the movement id, and
// are written in the same database transaction that marks the leg confirmed.
//
// RunOnce reads one page of open movements after the page it read last, starting over after a short page, so
// movements waiting on Circle at the front never starve newer ones; a movement whose step failed waits out a
// doubling delay in work_backoff, shared by all replicas. A leg the gate holds is waiting, not failing.
//
// # What it does not do
//
// Signing and broadcasting go through the Chain interface, implemented here for EVM chains (EVMChain) and Solana
// (SolanaChain) on top of pkg/evm, pkg/safe, pkg/squads and pkg/cctp, with Privy behind their Signer interfaces.
// Whether a wallet may sign at all is asked of the service's one signing gate (internal/signing) before every
// signature, and Privy is reached through the signing package's AddressSigner. Gas is recorded on each leg that
// reached the chain, confirmed or reverted (fee_asset_id, fee_amount): on EVM gas used at its price plus Base's L1
// data fee, on Solana what the fee payer spent on fees and rent. Posting gas_spend and gas_charge is left to the
// gas worker.
package transit
