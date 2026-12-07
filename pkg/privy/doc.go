// Package privy talks to Privy's server wallet REST API: it creates and looks
// up wallets, writes the policies that limit what each wallet may sign, and
// asks Privy to sign or send transactions and typed data.
//
// # How it works
//
// A Client sends JSON over HTTPS to https://api.privy.io with the app id and
// app secret as basic auth and the privy-app-id header. It never touches the
// database: callers record a provider_call row first and pass the same
// idempotency key on every retry, which this package sends as the
// privy-idempotency-key header.
//
// Wallets we create are owned by our own P-256 authorization key. Requests that
// act for such a wallet (signing, updating wallets, policies and condition
// sets) carry a privy-authorization-signature header: the request is turned
// into canonical JSON (RFC 8785) and signed with each configured key, and the
// signatures are joined with commas. A privy-request-expiry header limits how
// long a signed request may be replayed.
//
// Privy keeps a 5xx answer for wallet create and RPC calls against the
// idempotency key for 24 hours, so retrying with the same key returns the same
// failure. APIError.NeedsNewKey reports this case; before creating a wallet
// again with a new key, look it up by its external id with
// FindWalletByExternalID so a retry never makes a second wallet.
//
// Policy templates (TillEVMPolicy, TillSolanaPolicy, TillHyperCorePolicy, CustomerWalletPolicy and
// CustomerSolanaWalletPolicy) render the rules UltraFinance puts on its tills and on
// customer wallets: allowed recipients only, a cap per transfer and, where
// Privy supports it, a rolling daily cap through an aggregation.
package privy
