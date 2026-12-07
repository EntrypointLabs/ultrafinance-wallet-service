// Package staffledger holds what platform staff may do to the ledger, and the
// ledger statements a business can read.
//
// # How it works
//
// Staff routes live under /admin/v1. Every staff-only posting goes through
// ledger_post on a uf_platform connection, because the function checks the
// database login, not a field in the request. Each write records an
// audit_event in the same transaction, and builds its ledger idempotency key
// from the thing it acts on, so repeating a request posts nothing new:
//
//   - freeze, unfreeze or close an account (ledger_set_account_status);
//   - claim unattributed funds into a business treasury, or ask for them to
//     be sent back to their sender, never both: both take the transfer's
//     lock, a claim marks it claimed and is refused while a return could
//     still pay, and a return is refused once it is claimed (the request is
//     recorded and the movement made in one transaction by whoever
//     implements ReturnRequester; PostReturns records each return once it
//     completes, naming the staff member who asked, and a return that fails
//     to post waits out a growing delay without holding up the others);
//   - retry a failed return (POST /unattributed/:id/return/retry with the
//     next attempt number): a new movement keyed by the transfer and the
//     attempt, started only when every earlier attempt failed and its
//     reserve proposal is closed, audited once per attempt;
//   - reverse a transaction with its exact mirror;
//   - record an equity contribution or a reserve withdrawal (keyed by the
//     Idempotency-Key header);
//   - resolve a reconciliation mismatch with a reconciliation_adjustment
//     against reconciliation_difference, and link it to the result;
//   - start a reconciliation run, list open mismatches;
//   - open and close accounting periods.
//
// Business routes live under /v1 and only ever show the caller's own app:
// treasury balances, ledger transactions (with only the entries on the
// business's own accounts) and one account's entries, paged newest first.
package staffledger
