// Package housekeeping closes accounting periods and keeps the ledger's
// tamper evidence, and the signature record's, up to date.
//
// # How it works
//
// Closing a period takes two steps. Staff ask to close it: an open period
// becomes closing, and from that moment ledger_post refuses anything dated
// inside it. The Snapshotter then writes every account's balance as of the
// period's end into account_balance_snapshot. Every post holds a shared lock
// from its period check until it commits, and the Snapshotter takes that
// lock exclusively first, so a post that passed the check before the period
// became closing is always counted. Staff ask to close it again:
// once every account has its snapshot, the period becomes closed. Both
// steps are safe to repeat.
//
// The Checkpointer hashes ledger entries in seq order, each together with
// its transaction header and its account's identity, chained to the
// previous checkpoint's digest, and writes one ledger_checkpoint row per
// pass. seq has gaps and is not commit order, so a pass first notes the
// highest visible seq and the current transaction horizon, then waits until
// every transaction older than that horizon has finished. Only then are the
// entries up to that seq hashed: by then every one of them has a
// created_xid older than pg_snapshot_xmin(pg_current_snapshot()), and no
// entry still in flight can land below it later. Each digest is then copied
// to write-once storage outside the database through WriteOnceStore and
// the checkpoint is stamped with the returned reference, once.
//
// The signature record is checkpointed the same way into
// signature_checkpoint under its own lock, every column of every row hashed
// in seq order, and anchored under signature-checkpoint/ keys.
// VerifySignatures recomputes that chain as Verify does the ledger's, and the
// verify-checkpoints command runs both.
//
// Digest is exported so an independent verifier can recompute the chain.
package housekeeping
