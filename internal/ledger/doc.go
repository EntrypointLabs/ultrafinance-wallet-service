// Package ledger is the only code in the wallet service that writes to the
// double-entry ledger, and the only way it is written is ledger_post().
//
// # How it works
//
// Every coin has an owner account (a business's treasury, a customer's
// balance, our revenue) and a location account (a wallet, a venue account,
// money in transit), and for each unit (USDC, ETH, SOL, HYPE) they always add
// up. The database enforces this; this package gives it a typed Go face.
// Solana tokens a customer trades are held at cost in USDC: customer_position
// is what they own of them, position_holding where they sit. A customer's
// one Solana wallet keeps its USDC in one venue_holding, their Jupiter
// account's (SolanaWalletHolding), whichever Solana venue moves it; a venue
// account with USDC of its own, such as Phoenix collateral, is filled and
// emptied from it with PostVenueCollateral.
//
//   - EnsureAccount creates an account lazily with insert ... on conflict do
//     nothing on the account identity index, then reads it back, so two
//     callers racing to create the same account get the same row.
//   - Post sends one PostRequest to ledger_post(). The function checks that
//     the entries balance per unit, stay inside one business, are allowed for
//     the kind, are backed by the record behind them and take no balance
//     below zero. Its refusals come back as ErrInsufficientFunds,
//     ErrKeyReused, ErrAccountNotOpen, ErrStaffOnly or ErrRefused.
//   - Post is idempotent: the same key and the same request return the first
//     transaction id. Build keys with Key from the source event's ids, and
//     leave EffectiveAt empty unless the event has its own time, so a retry
//     after a crash sends exactly the same request and posts nothing new.
//   - Call Post as the last statement before commit: the balance rows it
//     touches stay locked until the transaction ends.
//
// Balance, Entries and Transactions read what was posted. SumToZero checks
// that every unit nets to zero across all entries.
package ledger
