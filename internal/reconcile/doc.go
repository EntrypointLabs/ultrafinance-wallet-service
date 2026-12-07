// Package reconcile compares what the ledger says each wallet holds with what
// the chain says it holds, and stops signing for a platform wallet whose two
// numbers disagree.
//
// # How it works
//
// A run looks at every wallet_holding and venue_holding ledger account in
// its scope (everything, one chain, one platform wallet or one app), listed a
// batch at a time. For each it reads the ledger balance and its last entry
// number, reads the on-chain balance through the BalanceReader for the chain
// family (each read under a timeout), and reads the ledger again. If the
// ledger moved while the chain was read, it tries again. A difference is read
// a second time after a short wait and is only a mismatch when ledger and
// chain both show exactly what they showed the first time. A holding that is
// not compared, because a movement touching it is in flight, the ledger or
// the chain kept moving, the read failed or timed out, or its venue shows
// money the ledger has not booked yet, is skipped this run: it gets a
// reconciliation_skip row with the reason (listed with the run for staff),
// nothing is paused, and it is checked next time. Each comparison is one
// reconciliation_result row: ok when the two match, mismatch when not.
//
// On a mismatch, a platform wallet is paused (platform_wallet.status), which
// stops the signer using it, and the Alerter tells staff. Customer wallets,
// venue accounts and deposit addresses have no pause of their own, so they
// are only reported. Staff resolve a mismatch with a
// reconciliation_adjustment through package staffledger, which links the
// correcting ledger transaction back to the result.
//
// Many replicas may run the Worker. Only one run happens at a time: a run
// takes a session advisory lock on its own connection and any other replica
// gets ErrRunInProgress (the Worker skips that tick). Pausing a wallet is an
// update guarded on its current status, so it happens once.
//
// A customer's Solana wallet is shared by the Solana venues and its USDC is
// one venue_holding (ledger.SolanaWalletHolding). It is compared together
// with the customer's position_holding against the wallet's USDC plus the
// tokens it holds at cost (solana_position), so tokens bought and sold keep
// the two sides equal.
//
// # Phoenix collateral
//
// A customer's Phoenix venue_holding is compared with Phoenix's API
// (PhoenixReader, reading PHOENIX_API_URL), not the chain. The ledger books
// into it deposits and withdrawals (ledger.PostVenueCollateral, from
// Phoenix's collateral history), each trade's realised pnl less its fee and
// each settled funding payment (package settlement, streams phoenix_trades
// and phoenix_funding). So the like-for-like number on Phoenix's side is the
// trader's settled quote collateral (the collateral of /v1/trader/state),
// added up over every subaccount, so moves between the cross-margin account
// and isolated ones cancel out, compared as it is. Left out on both sides:
// unrealised pnl and funding not yet settled (in portfolio value and
// effective collateral, not in collateral, never in the ledger), and spot
// collateral such as SOL. A customer is skipped, not mismatched, while
// Phoenix shows a trade, a settled funding payment or a USDC deposit or
// withdrawal newer than the settlement cursor of its stream (a deposit in
// flight), while that stream is stalled, while a movement on the
// customer's Solana address is in flight, or when Phoenix's API fails. What
// Phoenix moves that settlement never books (liquidation and swap entries of
// the collateral history) shows as a mismatch, as it should. Other Solana
// venue holdings (World) are not compared: their USDC is the shared wallet's.
//
// HyperCore accounts are compared on their withdrawable USDC, not account
// value, because unrealised profit is never in the ledger. The builder wallet
// also counts its unclaimed rewards: its trading fees are booked at each fill
// but only reach its balance when it claims them. The Worker runs
// a full pass on a fixed interval; CheckWallet runs one wallet on demand,
// for example before a large payout.
package reconcile
