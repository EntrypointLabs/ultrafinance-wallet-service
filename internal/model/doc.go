// Package model holds one Go struct for each table the wallet service owns
// (002) and read-only structs for the few 001 tables it reads, so the rest of
// the service can read and write rows without spelling out column names.
//
// # How it works
//
// model.go is kept by hand next to the migrations: when a migration changes a
// table, change its struct in the same change. The structs hold data only.
//
// Each struct is tagged for bun with its table and columns:
//
//   - A column that may be empty is a pointer; nil means null.
//   - A column with a database default is left out of an insert when the Go
//     value is zero, so the database fills it in.
//   - Money is Amount: a whole number of base units of any size, backed by
//     math/big, read from and written to numeric(78,0) as text and sent in
//     JSON as a quoted string. Never a float. Exchange rates, which are true
//     fractions, are decimal.Decimal.
//
// Ledger structs are for reading only. The ledger is written through package
// ledger, which calls ledger_post(); the database refuses anything else.
//
// Structs for tables that hold an app's data have AppID in their key. Code
// that queries them must always filter by app_id.
package model
