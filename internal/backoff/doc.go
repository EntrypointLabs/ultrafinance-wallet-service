// Package backoff lets a background worker skip a row it keeps failing on, so
// one bad row never holds up the rows queued behind it.
//
// # How it works
//
// When a worker fails on a row it calls Failed with a key naming the job and
// the row. The failure is stored in work_backoff with the time the row may be
// tried again: 30 seconds after the first failure, doubling each time, never
// more than WORK_BACKOFF_MAX (5 minutes by default), plus up to a fifth more at
// random. The worker's own list query adds Ready, which leaves out
// rows that are still waiting, so its batch fills with rows that can run.
// When the row finally succeeds the worker calls Cleared and the wait is gone.
//
// The wait only decides when a row is tried, never whether its work is done,
// so two replicas recording the same failure at once is harmless: each write
// is a single upsert and the row is retried after the later of the two waits.
package backoff
