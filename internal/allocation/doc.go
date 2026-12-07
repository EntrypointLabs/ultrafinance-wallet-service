// Package allocation lets a business give its customers money to trade with
// and take it back, and shows what each customer holds.
//
// # How it works
//
// An allocation is two things written in one transaction: an allocate ledger
// post (business treasury to the customer's balance) and a fund_customer
// movement from the HyperCore till to the customer's own HyperCore account. If
// the treasury is short the ledger refuses and nothing is written, and the API
// answers 402 with the balance. The movement worker in package movement then
// sends the usdSend and calls this package's completer, which posts
// fund_customer (and, on the first funding, the activation fee) and emits
// allocation.completed. If the send is refused, the completer gives the
// customer's balance back to the treasury and emits allocation.failed.
//
// A deallocation first checks the customer's withdrawable USDC on Hyperliquid,
// so margin held by open positions is never taken. It then posts deallocate
// and creates a customer_return movement back to the till in one transaction;
// posting first means two deallocations racing cannot both take the same
// money. If the return is refused, the completer allocates the amount back.
//
// A request may name a venue; without one it is Hyperliquid, as above. For a Solana venue (jupiter, phoenix,
// world) the customer gets their one Solana wallet and an account row per Solana venue, and the fund_customer
// movement (route same_chain) sends USDC from the Solana till to the customer's USDC token account, creating it if
// needed, and tops their SOL up to the float in the same transaction; there is no activation fee. A Solana
// deallocation takes only the USDC the customer's wallet holds on chain, never tokens or positions, and the
// customer's wallet signs the return to the Solana till's USDC account. Ledger posts, completers and webhooks are
// the same for every venue, except that every Solana venue books against the customer's one Solana wallet holding
// (their Jupiter account's venue_holding, see ledger.SolanaWalletHolding), so money funded through one Solana venue
// can be traded on another and returned through a third.
//
// Every write is keyed by the caller's Idempotency-Key: the movement's key and
// every ledger key are built from it, so a retry finds the first movement and
// posts nothing new.
//
// # Activation fee (open: being settled on testnet)
//
// Who pays Hyperliquid's one-time activation fee for a new account, and how
// much it is, is not confirmed yet; the current behaviour is kept until
// testnet settles it. Today: Allocate charges the business 1 USDC
// (fee_charge, treasury to platform_revenue, keyed once per venue account)
// when the venue account has no activated_at at request time; when the first
// send to that account confirms, the completer sets activated_at and posts
// activation_fee (platform_expense to the customer's venue_holding), which
// assumes Hyperliquid takes the fee from the receiving account. If the sender
// pays instead, the credit belongs on the till's wallet_holding. A first
// funding that fails keeps its fee_charge; the same key stops a second charge
// and the next funding that lands posts activation_fee. Reconciliation of the
// venue account and the till shows any difference from what Hyperliquid did.
package allocation
