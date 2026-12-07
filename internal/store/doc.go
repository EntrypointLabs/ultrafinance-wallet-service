// Package store holds the small database helpers every package that talks to
// Postgres shares: new ids, the current time, transactions, paging and one
// common set of errors.
//
// # How it works
//
// The package has no queries of its own. Each domain package writes its own
// queries and uses these helpers so they all behave the same way:
//
//   - NewID returns a time-ordered id. Lists are sorted by id, so newer rows
//     always come later and paging stays stable.
//   - Now returns the time in UTC cut to the precision Postgres keeps, so a
//     time compares equal after it has been saved and loaded.
//   - InTx runs a function in one transaction and undoes everything if the
//     function returns an error. A change, its audit event and its outbox
//     message belong in the same InTx call.
//   - Page describes one page of a list: up to Limit rows after the row with
//     id After. Callers fetch one row more than Limit so that
//     httpapi.NewList can tell whether there is a next page.
//
// Wrap and Affected turn database errors into three plain ones. ErrNotFound
// means no row matched, ErrConflict means a unique rule was broken and
// ErrInvalid means a link or value rule was broken. The original error stays
// attached. Package httpapi maps the three to 404, 409 and 422, so handlers
// can pass them on untouched.
//
// ErrNotFound is also the right answer when a row exists but belongs to
// another app, so a caller never learns that it exists.
package store
