// Package gas books the network fees our wallets pay and charges them on to
// the business whose movement caused them.
//
// # How it works
//
// When a movement leg lands or reverts on chain, the caller hands RecordFee
// the fee the chain reports: gas used at its price, plus Base's L1 data fee,
// or on Solana what the fee payer spent on fees and rent. RecordFee stamps it
// on the leg once and posts gas_spend:
// platform_expense is debited and the holding of the wallet that signed the
// leg is credited, in that chain's native coin. Running it again with the
// same fee does nothing; a different fee is refused.
//
// Charge then prices the fee in USDC through a Prices source and settles
// gas_charge to platform_revenue through the fees package: from the fee held
// for the movement or payout first, the business's treasury for the rest,
// and a recorded and reported shortfall for what neither covers. The rate
// and where it came from are recorded. Movements with no business (till refills
// and other platform moves) are our own cost and are not charged. A leg
// already charged is skipped before any price is fetched, so a retry never
// posts a second charge at a different rate. Amounts round up.
//
// Until the price service exists, no coin has a price (fees.NoPrices). Charge
// then parks the leg in gas_charge_pending, once per leg, and the worker
// retries the waiting legs a page at a time, carrying on after its last page,
// so a coin that never gets a price does not hold up the others; the first
// charge of a leg stamps charged_at in the same transaction as its
// gas_charge. Nothing is blocked meanwhile: the gas is already booked as
// gas_spend.
//
// Refilling the native coin our wallets pay gas with is not automated here:
// staff fund each signing wallet. gas_top_up remains a ledger kind for that.
package gas
