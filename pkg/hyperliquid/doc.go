// Package hyperliquid moves the wallet service's USDC inside HyperCore and reads
// what Hyperliquid's own records say happened, so the ledger can follow them.
//
// # How it works
//
// Market data, prices and order placement live in the routing service's
// hyperliquid package; this package reuses its configuration, HTTP client,
// signer contract and account reader, and adds only what money movement needs:
//
//   - User-signed transfers (usdSend, spotSend, withdraw3, sendAsset,
//     sendToEvmWithData). Each one is built as EIP-712 typed data whose
//     primary type is "HyperliquidTransaction:<Name>", signed by the sending
//     account through signer.EVM (Privy's eth_signTypedData_v4 in production),
//     then posted to /exchange. Build and Submit are split so a caller can
//     record the nonce in movement_leg before anything leaves the process.
//   - TradeAction, which checks a packed trading action the routing service
//     wants the customer's own wallet to sign (orders, cancels, modifies and
//     leverage only) and builds the "Agent" message for it; there is no
//     separate agent key. An order may name one builder and its fee.
//   - The builder fee: approveBuilderFee (user-signed, once per customer
//     account), the maxBuilderFee and referral queries, and claimRewards,
//     the L1 action the builder wallet signs to collect its fees.
//   - Readers for withdrawable balance, spot balances, account role, fills,
//     funding and non-funding ledger updates, each carrying the id that is
//     stored as ledger_transaction.external_ref.
//
// Hyperliquid rejects a second action with a nonce it has already seen from
// the same signer, so a retry that reuses the recorded nonce cannot move money
// twice. Nonces must lie within two days before and one day after the
// exchange's clock.
package hyperliquid
