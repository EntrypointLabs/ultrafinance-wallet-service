// Package provisioning creates the wallets a business and its customers need,
// the first time they need them.
//
// # How it works
//
// A business gets one USDC deposit address per chain (Base and Solana) when it
// first asks for its deposit addresses. A customer gets a Privy EVM wallet,
// its Hyperliquid account and a place on the HyperCore till's allowlist the
// first time the business allocates to them. The wallet itself signs the
// customer's trades; there is no separate agent key;
// EnsureCustomerReady does all of it and is safe to call on every allocation.
// The first funding for a Solana venue (jupiter, phoenix or world) instead
// gives the customer one Privy Solana wallet shared by all three, an account
// row on each, and their USDC token account on the Solana till's allowlist;
// EnsureCustomerVenue picks the path by venue.
//
// Every outside call is written to provider_call first and committed, then
// made. Privy wallets carry an external id built from our own ids, and a
// retry looks the wallet up by that id before creating, so a crash or a
// replayed Privy error never makes a second wallet. Each step writes its
// result before the intent is marked done, so a rerun skips finished steps.
package provisioning
