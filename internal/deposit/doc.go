// Package deposit decides what a confirmed transfer that none of our movements
// explains means, and shows a business the funds it sent that were not
// credited.
//
// # How it works
//
// The chain reader calls Processor.OnConfirmed inside the transaction that
// confirms the transfer, so everything below commits together or not at all:
//
//   - USDC arriving at a business deposit address is credited. The transfer is
//     marked matched, deposit.credited is queued for the business, the Sweeper
//     is asked to move the coins to the reserve, and business_deposit is posted
//     last: Dr wallet_holding of the deposit address, Cr business_treasury.
//   - Anything else arriving at one of our addresses (another token, a native
//     coin token, USDC at a till or a customer wallet) is unattributed. If the
//     asset is one we know, unattributed_receipt is posted: Dr wallet_holding,
//     Cr unattributed. The business is told with deposit.unattributed when the
//     address belongs to one. It is never credited automatically.
//   - A transfer leaving one of our addresses that no movement leg sent is
//     marked unattributed and logged as an error for staff.
//
// Every ledger key, outbox dedupe key and sweep request is built from the
// on-chain transfer's id, so confirming the same transfer twice changes
// nothing. GET /v1/treasury/unattributed lists the business's unattributed
// transfers, newest first.
package deposit
