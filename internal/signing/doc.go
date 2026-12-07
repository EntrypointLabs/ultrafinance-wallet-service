// Package signing is the only path from a movement leg, or a customer's
// trading action, to a Privy signature.
//
// # How it works
//
// Prepare runs, in one transaction: lock the leg row and claim it (only a
// pending leg, or one whose claim is over two minutes old, can be claimed,
// so with many replicas running exactly one signs each attempt); load the
// leg, its movement, chain, asset and both ends; run the Gate; reserve a nonce (the next EVM nonce from
// wallet_nonce, or a millisecond nonce for a HyperCore action) and store it
// on the leg; mark the leg signing; and, for a business's movement, write
// the provider_call intent. Only after that commits is Privy called.
//
// The claim is the leg's updated_at. MarkBroadcast only succeeds while it is
// unchanged and the movement is still queued or in progress, and the hash is
// written before sending, so a replica whose claim was taken over, or whose
// movement was cancelled, gets an error and must not send.
//
// The Gate refuses when the movement is not queued or in progress (read
// fresh, share-locked during Prepare), the business has signing paused, the sending wallet
// is not active, an open reconciliation mismatch names the sending address,
// the movement is closed, a payout destination is not active or still in its
// 24-hour wait, a till payout's destination is not yet on the till's Privy
// allowlist, or a till send would go past its float rule's per-transfer
// or rolling 24-hour cap. A till with no float rule for the asset cannot
// send at all. The cap check holds a transaction-scoped advisory lock per
// till and asset, so concurrent sends are counted one after another. The
// gate runs again, without the lock, right before each Privy call.
//
// SignEVM, SignSolana and SignTypedData use only Privy's sign-only methods
// and check what comes back: an EVM transaction must be exactly the one we
// built and recover to the sender, a Solana message must be unchanged and
// fully signed, and a typed-data signature must recover to the sender. We
// broadcast ourselves, so after a Privy server error (replayed for that key
// for a day) a fresh key is safe. The hash is recorded before sending.
//
// SendEVMTransfer, SendSolanaTransfer and SendHyperCoreUSD do the whole
// sequence for plain transfer legs; other legs (CCTP, spending-limit pulls)
// build their own transaction and call Prepare and the Sign methods.
//
// TradeSigner signs a customer's Hyperliquid trading actions (orders,
// cancels, modifies, leverage) with the customer's own Privy wallet, for the
// routing service through POST /internal/v1/apps/:app_id/customers/:id/
// hyperliquid/sign, which needs the hyperliquid:sign scope. There is no agent
// key. It refuses any other action type, a paused business, a customer who is
// not active, a customer without a live wallet and Hyperliquid account, and an
// account with an open reconciliation mismatch. TradeLimits then holds every
// order and leverage change to the business's own rules from the shared tables:
// perps approved (app_capability) and switched on (app_product), the market
// listed by us (market) and enabled by the app (app_market), no orders on a
// delisted market and only reduce-only orders on a reduce_only one, leverage no
// higher than the lowest of the venue's, our market, our perps ceiling, the
// app's market and the customer's tier (tier_limit) caps, which an opening
// order's current account leverage must also respect, and every price within
// the app's band of the venue mid (a trigger order's limit within the band of
// its trigger, and a trigger that would fire at once within the band of the
// mid). Every opening (not reduce-only) order must also move no more USDC,
// size times limit price, than the app's largest order (max_order_usdc, the
// same cap as a Solana venue order's), and a customer's opening orders on every
// venue together may not take the USDC their signed opening orders moved in
// the last 24 hours past the app's daily turnover cap (max_daily_turnover_usdc).
// That sum reads the notional_usdc each signed opening trade keeps in its
// signature_record summary, leaving out the order being retried so a replay is never refused;
// orders checked at the same moment can each pass alone, so the cap can be
// overrun by at most the orders in flight. Reduce-only orders are never refused
// by either cap, so a customer can always close. Unknown fields are refused
// while decoding. An order may name a builder only when it is our platform
// builder at exactly the customer's fee (the business's fee in force less a
// live referee discount, rounded down) and the account's approval of the
// builder is recorded; any other builder, or none when a fee is due, answers
// 422 builder_fee_mismatch (builderfee.go). Hyperliquid's modify and
// batchModify cannot name a builder: a modify cancels the order and places a
// new one, and that new order carries no builder fee. While a fee is due, each
// modified order must therefore replace an order the account still has open
// (asked of Hyperliquid's orderStatus) on the same market and side, at no
// larger size than it has left: a modify that only moves the price or shrinks
// the order is signed, one that grows it or turns it into another order
// answers 422 builder_fee_mismatch, so no fee-free size can be placed through
// a modify. With no fee due, modifies are not limited this way. Each app has a
// signing rate shared by every replica through Redis. Band, rate and both caps
// default from TRADE_* settings and staff set them per app in
// app_trading_limit through /admin/v1/apps/:app_id/trading-limits. Cancels are always allowed. Refusals
// answer 422 trade_refused, or 422 leverage_above_cap with X-Leverage-Asset and
// X-Leverage-Cap when an opening order needs the account's leverage lowered
// first; missing venue prices answer 503 and the rate 429. The routing service
// finds the customer behind an account, and the builder and fee its orders
// must carry, through GET /internal/v1/hyperliquid/accounts/:address, with the
// same scope. Privy's customer policy cannot
// see a trading action's type, so this check is the only barrier: AddressSigner
// has a customer's wallet sign nothing but usdSend back to a live HyperCore till
// and approveBuilderFee for our active builder at exactly the configured cap,
// and the builder wallet nothing but the claim the claimer built and a staff
// sweep's exact usdSend to the active HyperCore till its builder_sweep movement
// names, with the gate run again (buildersweep.go). One provider_call intent per customer
// and nonce, under its advisory lock, means a retry gets the stored signature
// back and the same nonce is never signed for a different action.
//
// AddressSigner also checks every till action itself, right before Privy is
// asked to sign. An EVM till's transaction may send no ETH and may only be a
// USDC transfer to the destination of its movement, a CCTP burn to the
// movement's destination till, the approval of Circle's TokenMessenger,
// receiving a CCTP mint, a pull from the reserve into itself through the Safe
// Allowance Module, or a 0 ETH send to itself with no data that fills a stuck
// nonce; calldata must re-encode to exactly the same bytes. A Solana till's transaction may only hold the instructions we
// build for a till (create its own USDC account, transfer-checked USDC, a
// Squads pull into itself, receive a CCTP mint, reclaim a burn's event
// account, and, when PRIVY_SOLANA_TILL_CCTP_BURNS is on, a CCTP burn). Each
// burn's domain, mint recipient, destination caller and hook must be exactly
// those of one of our live tills on another chain. Privy can only allow or
// refuse the whole CCTP program on Solana, so this check is the only control
// on where a Solana till's burn goes. Every burn, EVM or Solana, must go to
// the till its movement names. The HyperCore till may only sign usdSend
// and CCTP withdrawals, because Privy cannot cap their decimal amounts. For
// both, what leaves the till must equal the movement named by ForMovement, and
// the gate runs again with the till's cap lock held, so plain transfers and
// burns count together against the same per-transfer and 24-hour caps.
//
// Every signature is kept in signature_record, an append-only table no role
// can change, delete or truncate. Every Privy call goes through privySigner,
// which writes an attempted row, committed before Privy is asked, then a
// signed row with the transaction hash or signature, or a failed row with the
// reason, linked by attempt_id. A crash while Privy signs leaves the attempted
// row; the retry gets the same signature from Privy and the unique index on
// wallet, purpose and request_hash keeps one signed row however often it is
// replayed. request_hash is the SHA-256 of exactly what was signed, and
// summary is its decoded form (recipient and amount, burn domain and
// recipient, the orders and leverage of a trade). Refusals to sign, from the
// gate, the till checks, the customer-wallet rule and the trade limits, are
// written as refused rows, once per business, customer, wallet, purpose and
// reason in each five-minute window. A database trigger records each reserve
// proposal we build as a proposed row. The movement, leg, customer, provider
// call, calling service and request id are kept with each row. Staff read it
// at GET /admin/v1/signatures and a business reads its own, customer trades
// included, at GET /v1/signatures with movements:read. The housekeeping
// checkpointer anchors it the same way as the ledger.
package signing
