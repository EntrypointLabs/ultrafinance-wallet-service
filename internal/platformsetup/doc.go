// Package platformsetup is how platform staff set up the wallets that belong
// to UltraFinance itself: the reserves, the tills, the gas wallets, the
// builder wallet that collects businesses' trading fees, the reserve
// signers, the spending limits that let a till pull from its reserve, and how
// much each till holds.
//
// # How it works
//
// Every route is under /admin/v1/platform and needs a signed-in, active staff
// member; the role stored for them decides what they may change. Engineers and
// admins set things up, risk, engineers and admins pause and resume wallets,
// and every staff member can read. Each write records an audit event in the
// platform trail in the same transaction.
//
// The service never holds a reserve key and never signs for a reserve:
//
//   - A reserve is a 2-of-3 multisig: a Safe on EVM chains, a Squads v4
//     multisig on Solana. Creating one stores the row with its predicted
//     address and its proposed signers, and returns what staff must submit
//     themselves: the factory call for a Safe, or a transaction already
//     signed by the create key for Squads. Activating reads the multisig back
//     from the chain and refuses unless its owners and threshold are exactly
//     the stored ones.
//   - Tills and gas wallets are Privy wallets. They are created with a policy
//     that allows nothing, and only become active once a real policy is
//     applied. The Base till's policy always includes the rule that lets it
//     pull from the Safe reserve only to itself.
//   - A spending limit is proposed as a reserve transaction for the signers,
//     then synced from the chain: it becomes active only when the chain holds
//     exactly the stored amount and period, and drift is stamped otherwise.
//     Revoking returns the reserve transaction that removes it, and marks it
//     revoked only once the chain no longer holds it.
//   - Signers of a live reserve change the same way: adding, removing or
//     swapping one returns the Safe owner change or Squads config transaction
//     for the current signers, and SyncSigners marks signers active or
//     removed only when the multisig read back from the chain shows it.
//   - The builder wallet is a Privy wallet on HyperCore, one at a time. Its
//     policy allows Hyperliquid L1 actions (the service signs only its fee
//     claim) and usdSend only to the recipients given, and denies every other
//     user-signed action.
//   - The Solana gas wallet's policy lets it sign only transactions made of
//     our own programs' instructions, never the system program, so it cannot
//     send its SOL. HyperCore has no gas wallet.
//
// Retries are safe. The reserve's address follows from its deploy salt, so a
// second create finds the same row; Privy wallets are found again by their
// external id before a new one is made; limits and float rules are upserts on
// their natural keys. Every outside call is preceded by an intent recorded
// through IntentRecorder, which the caller supplies.
package platformsetup
