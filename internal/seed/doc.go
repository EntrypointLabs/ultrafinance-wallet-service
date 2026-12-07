// Package seed writes the chain and asset rows one deployment needs, for
// either mainnet or testnet, so the two never share a database by mistake.
//
// # How it works
//
// Production and the sandbox are separate databases with the same chain ids
// (base, solana, hyperevm, hypercore): 002's checks name "solana" and
// "hypercore" directly, so testnet rows keep those ids and differ only in
// network, EVM chain id and token addresses. Apply inserts each chain and
// each asset with "on conflict do nothing", so running it again changes
// nothing, then returns the asset ids. USDC addresses come from pkg/cctp,
// which was checked against Circle's published list. EVM addresses are
// stored in lower case, as every other address the service writes.
package seed
