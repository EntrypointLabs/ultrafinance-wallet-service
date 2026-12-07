// Package apikey signs businesses in to the wallet service's /v1 routes with
// the same API keys the main service issues.
//
// # How it works
//
// Guard reads the bearer token and hands it to the kit's apikey.Verifier,
// which checks the key against the shared api_key table and loads the key's
// app. A refused key gets 401, a key whose app or agent cannot be used gets
// 403. On success the app and key are saved on the request; handlers read
// them back with Caller, and RequireScope stops a route unless the key holds
// the named permission. IdempotencyCaller names the app and key for the kit's
// retry-key store, so retries are kept per app and per key.
package apikey
