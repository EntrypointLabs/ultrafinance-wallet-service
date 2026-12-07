// Package squads builds the Squads v4 multisig instructions for the Solana
// reserve: a 2-of-3 multisig whose vault holds the money, one spending limit
// that lets the Solana till pull USDC to itself only, and the vault
// transactions staff sign for everything else.
//
// # How it works
//
// Every builder returns a plain solana-go instruction; the caller puts it in
// a transaction, has it signed and sends it with pkg/solana. Nothing here
// talks to the network except FetchMultisig and FetchProgramConfig, which
// read one account through an AccountReader.
//
// Layouts follow the program's Anchor IDL, version 2.1.0 of
// SQDS4ep65T869zMMBKyuUq6aD6EgTu8psMjkvj52pCf: an 8 byte discriminator,
// sha256("global:<instruction>"), then the arguments in Borsh. The tests pin
// the discriminators to the ones the official TypeScript SDK ships.
//
// The multisig address comes from a create key, which must sign the creating
// transaction. DeriveCreateKey makes that key from a server secret and
// platform_wallet.deploy_salt, so a retried deployment signs with the same
// key and finds the same multisig. The secret matters: anyone who could
// derive the key could create the multisig at that address first with their
// own members. A retry must still read the account with FetchMultisig and
// check Matches before trusting it.
//
// Spending limit addresses come from a create key that never signs, so
// SpendingLimitKey only needs to be stable, not secret.
//
// A staff transaction goes create, propose, approve twice, execute.
// CompileVaultMessage turns the inner instructions into the compact message
// the program stores, with the vault as the paying signer, and returns the
// account list vault_transaction_execute must be given in the same order.
package squads
