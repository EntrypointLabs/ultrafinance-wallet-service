// Package evm talks to an EVM chain (Base, HyperEVM) over JSON-RPC and builds
// the unsigned transactions the wallet service sends, without ever holding a
// private key.
//
// # How it works
//
// Client wraps go-ethereum's RPC client. It reads the chain head and blocks
// for the chain reader, finds every ERC-20 Transfer log that touches one of
// our addresses (as sender or receiver), reads token and native balances for
// reconciliation, quotes EIP-1559 fees, estimates gas, broadcasts signed
// transactions and fetches receipts.
//
// Transactions are built here as unsigned EIP-1559 transactions and signed
// somewhere else through the Signer interface; in production that is Privy,
// which holds the till and gas wallet keys. After signing, VerifySigned checks
// that the signed transaction recovers to the expected sender and still carries
// exactly the fields we built, so a signer cannot swap the recipient, amount,
// nonce or calldata.
//
// Nonces are not read from the chain for sending: the caller takes them from
// the wallet_nonce table under a row lock. PendingNonce exists to seed and
// check that table.
//
// Addresses are stored lower-case in the database; AddressKey gives that form.
package evm
