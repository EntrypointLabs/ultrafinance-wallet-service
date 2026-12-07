// Package httpapi builds the wallet service's web server and the plumbing
// every handler shares.
//
// # How it works
//
// NewEngine creates the gin server with request ids, crash recovery, request
// logging, compression of large replies and CORS. Register adds the health
// check and gives each domain package three routers:
//
//   - API, under /v1, for business servers calling with an API key;
//   - Admin, under /admin/v1, for platform staff with a staff token;
//   - Internal, under /internal/v1, for other UltraFinance services with a
//     service token holding wallet:read (and wallet:write for writes; the trade
//     signing route needs hyperliquid:sign, given to the routing service alone).
//
// Each group has a per-address rate limit, a request timeout and a body size
// limit, then the guard passed in Guards. NewErrorMapper turns store and
// ledger errors into replies: a posting that would take a balance below zero
// is 402 insufficient_funds. Bind, ParamID, PageOf and NewList read requests
// and build paged list replies the same way everywhere. Amounts in requests
// and replies are strings of base units.
package httpapi
