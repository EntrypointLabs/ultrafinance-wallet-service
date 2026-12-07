// Package solana reads the Solana chain and sends USDC transfers for the
// wallet service. It never holds a private key: signing is done by a Signer,
// which in production is Privy.
//
// # How it works
//
// Client wraps the solana-go RPC client and returns only what the wallet
// service stores: slots and block hashes for the chain cursor, signatures
// touching an address, the SPL token transfers inside one transaction, token
// account balances and the newest block hash.
//
// TokenTransfers walks every top-level and inner instruction of a confirmed
// transaction and keeps the SPL Token and Token-2022 transfers of the mints
// asked for. Each transfer gets a position that is unique and stable inside
// its transaction: the top-level instruction index times 1000, plus one more
// than the inner instruction index for transfers made by another program.
// That position is onchain_transfer.event_index, so the same transfer read
// twice is stored once.
//
// BuildTransfer makes an unsigned transaction that creates the receiver's
// associated token account if it is missing and then moves the tokens with
// TransferChecked. SignAndSend has the Signer sign it, checks the signer did
// not change it, and sends it. Confirm waits for it to land.
//
// A transaction whose block hash is too old can never land. Confirm returns
// ErrBlockhashExpired in that case, after checking the signature one last
// time. The caller then records a new movement_leg attempt and builds a fresh
// transaction with a new block hash; this package never retries on its own,
// so every attempt is on record.
package solana
