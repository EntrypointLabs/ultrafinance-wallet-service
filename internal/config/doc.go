// Package config reads every setting the wallet service needs from
// environment variables and refuses to start with settings that are missing
// or make no sense.
//
// # How it works
//
// Settings are grouped into sections: Server, Postgres, Auth (who may issue
// staff and service tokens), Privy (app credentials and the server's
// authorization key), Chains (network and RPC addresses, worker intervals),
// CCTP (Circle's attestation service), Hyperliquid and Secrets.
//
// Load fills every section and asks each to check itself; LoadDatabase reads
// only Server and Postgres, so "migrate" needs no keys. CHAIN_NETWORK is
// testnet by default: the sandbox is a separate deployment and database on
// Base Sepolia, Solana devnet and Hyperliquid testnet.
//
// AUTH_STAFF_ALGORITHMS lists the signing methods staff tokens may use,
// EdDSA,ES256 by default for the local dev issuer. RS256 is accepted only
// when listed there, and only for the staff issuer, because the Stytch staff
// project signs its session JWTs with RS256; symmetric methods and none are
// refused. A staff token's sub is matched to platform_user.subject.
//
// The Postgres user the service runs as must be a member of uf_app (staff
// tools: uf_platform), never a superuser, a table owner or ledger_owner.
package config
