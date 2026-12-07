// Package builderfee runs the two background jobs behind business trading fees on Hyperliquid, and the staff
// sweeps that move the collected fees to our HyperCore till.
//
// # How it works
//
// A business charges its customers a fee on every perp fill (app_trading_fee).
// Hyperliquid takes it as a builder fee and pays it to our one builder
// wallet's unclaimed rewards. The trade signer in package signing makes every
// order carry exactly the customer's builder and fee; settlement posts each
// fill's builder fee to the ledger as business_fee. This package does the rest:
//
//   - Approver: a customer's wallet must approve the builder before any order
//     may name it. For every activated Hyperliquid account of a business that
//     has ever set a fee, it asks the venue for the rate the account approved
//     (maxBuilderFee). Below the cap, it signs approveBuilderFee with the
//     customer's own Privy wallet at the cap (BUILDER_MAX_FEE_TENTH_BPS) and
//     submits it. builder_approval records the outcome. The nonce is stored
//     before signing, so a retry within a day signs the same action; an
//     unknown outcome is settled by asking the venue again on the next pass.
//     Failures wait in work_backoff, and staff are alerted after five in a
//     row. Until an account is approved, its orders carry no builder.
//   - Claimer: on its interval, the builder wallet claims its unclaimed
//     rewards once they reach BUILDER_CLAIM_MIN_USDC, with the claimRewards L1
//     action. The fees were already on the ledger at fill time, so a claim
//     moves nothing there; reconciliation counts unclaimed rewards as part of
//     the builder wallet. A claim whose outcome is unknown needs no special
//     care: the next pass reads what is still unclaimed.
//   - Sweeper: collected fees stay in the builder until a staff admin sweeps
//     them (POST /admin/v1/builder/sweeps, decided 2026-12-05; nothing sweeps
//     on its own). Under one advisory lock it refuses an amount the ledger does
//     not hold in the builder beyond open sweeps, or one that would leave the
//     builder under 100 USDC withdrawable on Hyperliquid, then writes a
//     builder_sweep movement to the one active HyperCore till and its
//     builder_sweep row in one transaction; a repeated retry key returns the
//     same sweep. The movement worker sends it like any HyperCore send, and
//     SweepCompleter books a builder_sweep location move from the builder's
//     wallet holding to the till's once it lands; a refused send books nothing.
//
// Every signature goes through signing.AddressSigner, so it is checked and
// written to signature_record: a customer wallet may approve only our active
// builder at the cap, and the builder wallet may sign only the claim this
// package built and a sweep's exact usdSend to the till its movement names. Each account, and the claim, is worked under an advisory
// lock, so replicas never do the same work at once.
package builderfee
