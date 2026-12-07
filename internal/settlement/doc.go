// Package settlement posts each customer's realised trading results from the venue's own records.
//
// # What it posts
//
// For every funded Hyperliquid account, each pass reads three streams from the venue, starting at the time the
// last pass reached:
//
//   - fills: the realised pnl a fill closed is posted as trade_settlement, its fee as venue_fee. A negative fee (a
//     maker rebate) is added to the trade_settlement instead. Fees in anything but USDC are skipped. The fee includes
//     any builder fee: that part is the business's trading fee and is posted as business_fee instead, Dr
//     customer_balance / Cr business_fee_revenue, with the coins moved from the customer's venue_holding to the
//     builder wallet's wallet_holding. A builder fee with no builder wallet on record stops the stream like a refusal.
//   - funding: each funding payment is posted as trade_settlement, profit or loss.
//   - ledger_updates: a fee the account paid on a transfer it sent is posted as venue_fee. Deposits, sends and
//     liquidations move no profit (liquidation losses arrive as fills), so nothing else is posted.
//
// Phoenix perp accounts are settled the same way on stream phoenix_trades: each trade's realised pnl is
// trade_settlement and its fee venue_fee, keyed by Phoenix's fill id. They post to the Phoenix account's own
// venue_holding, its collateral. A second stream, phoenix_collateral, reads Phoenix's collateral history
// (collateral-history-v2) and books each USDC deposit and withdrawal of the cross-margin trader as a venue_transfer
// between the Solana wallet holding and the Phoenix one (ledger.PostVenueCollateral), keyed by the transaction
// signature and event index (slot, slot index and event index when there is no signature). Reading Phoenix rather
// than the chain books a withdrawal when Phoenix pays it out, not while it waits in Phoenix's withdraw queue.
// Phoenix's native units are taken to have 6 decimals (PhoenixCollateralDigits), still to be checked against one
// real deposit. Transfers, swaps and liquidations in that history are not booked. A third stream, phoenix_funding,
// reads Phoenix's funding history (/v1/trader/{authority}/funding-history) over every subaccount and posts each
// settled funding payment as trade_settlement on the Phoenix venue_holding, like Hyperliquid funding: a payment
// received debits the holding and credits customer_balance, a payment paid the other way round. Phoenix gives a
// payment no id of its own, so it is keyed by its market, subaccount and settlement time.
//
// Jupiter spot and World outcome trades are read from each customer's Solana wallet (stream solana_swaps, kept on
// the Jupiter account): every confirmed transaction's token balance changes per mint. One that changes a token
// other than USDC is a trade. Tokens are held at cost, per mint in solana_position:
//
//   - a buy moves its cost as position_cost: Dr customer_balance / Cr customer_position, and Dr position_holding /
//     Cr venue_holding (the customer's one Solana wallet holding, ledger.SolanaWalletHolding, whichever venue it
//     traded on; the trade is recorded against World's account when it called a World program, else Jupiter's);
//   - a sale or redemption releases the sold tokens' average cost the reverse way, and the USDC received less that
//     cost is trade_settlement, profit or loss; a token-for-token swap carries the cost over and realises nothing;
//   - USDC the transaction paid to one of our Solana wallets is our fee, posted as business_fee like a builder fee:
//     Dr customer_balance / Cr business_fee_revenue, Dr that wallet's wallet_holding / Cr venue_holding.
//
// So customer_balance plus customer_position always equals the customer's USDC on chain plus their tokens at
// cost. A transaction that calls the Phoenix or Ember program is never read as a trade: its USDC is Phoenix
// collateral, which phoenix_collateral books. Each signature is written to solana_trade with its posts and position changes in one transaction, so it is
// settled once; its posts are keyed by the signature too.
//
// Profit is Dr venue_holding / Cr customer_balance; a loss or fee is the reverse. Unrealised pnl is never posted.
// Amounts are read with the asset's decimals and cut toward zero.
//
// # How it stays safe to repeat
//
// Every post carries the venue's id for the event in external_ref (its fill, funding or ledger id, followed by the
// account address, since the venue's ids repeat across accounts) and an idempotency key built from it, so reading
// an event again posts nothing. An event's trade_settlement and venue_fee are posted in one transaction, dated at
// the venue's time; when that time falls in a period that is closing or closed, they are dated at the end of that
// period instead, with the venue time (in milliseconds) added to external_ref after an @. Once posted, a retry
// reuses the ledger's own date for the event, so it sends exactly the same request. Each account is settled under an advisory lock, so replicas never work the same
// account at once and a busy account is skipped; venue_settlement_cursor keeps, per account and stream, the time
// of the newest event posted, and the next pass starts from there. A post the ledger refuses stops that stream at
// that event, so nothing after it is skipped, while the other streams carry on; it is retried next pass. The
// first time an event stops a stream it is recorded on the cursor row and staff are alerted; GET
// /admin/v1/settlement/stalls lists stopped streams, and a later successful post clears the mark.
package settlement
