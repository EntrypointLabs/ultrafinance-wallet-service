// Records failures in work_backoff and filters waiting rows out of a worker's list query. Failed reads how many
// times the key failed and upserts the next count and wait, plus up to a fifth more at random so replicas spread out;
// Cleared deletes the key; Ready adds one not-exists condition naming the key prefix and the row's id column.
// SetMaxWait sets the longest wait once at start-up; it defaults to DefaultMaxWait.

package backoff

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/worker"
	"github.com/uptrace/bun"
)

// These are the first wait after a failure, the default longest wait, and the longest error message kept.
const (
	FirstWait      = 30 * time.Second
	DefaultMaxWait = 5 * time.Minute
	maxErrorChars  = 500
)

// maxWait is the longest wait after any number of failures, in nanoseconds.
var maxWait atomic.Int64

// init starts maxWait at its default.
func init() {
	maxWait.Store(int64(DefaultMaxWait))
}

// SetMaxWait sets the longest wait after any number of failures; a value below FirstWait is raised to FirstWait.
func SetMaxWait(d time.Duration) {
	maxWait.Store(int64(max(d, FirstWait)))
}

// Delay returns how long to wait after the given number of failures in a row: 30 seconds, doubling, at most the max wait.
func Delay(failures int) time.Duration {
	return worker.Backoff(FirstWait, time.Duration(maxWait.Load()), failures)
}

// Failed records that the row named by key failed with cause and returns how many times it has failed in a row.
func Failed(ctx context.Context, db bun.IDB, key string, cause error) (int, error) {
	var attempts int
	err := db.NewSelect().Table("work_backoff").Column("attempts").Where("work_key = ?", key).Scan(ctx, &attempts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("backoff: read %s: %w", key, err)
	}
	attempts++
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	if len(message) > maxErrorChars {
		message = message[:maxErrorChars]
	}
	_, err = db.NewRaw(`
		insert into work_backoff (work_key, attempts, next_attempt_at, last_error)
		values (?, ?, now() + make_interval(secs => ?), ?)
		on conflict (work_key) do update
		set attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at,
		    last_error = excluded.last_error, updated_at = now()`,
		key, attempts, worker.Jitter(Delay(attempts)).Seconds(), message).Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("backoff: record %s: %w", key, err)
	}
	return attempts, nil
}

// Cleared forgets the failures of the row named by key once it succeeded.
func Cleared(ctx context.Context, db bun.IDB, key string) error {
	if _, err := db.NewDelete().Table("work_backoff").Where("work_key = ?", key).Exec(ctx); err != nil {
		return fmt.Errorf("backoff: clear %s: %w", key, err)
	}
	return nil
}

// Ready narrows a worker's list query to rows that are not waiting out a failure; prefix and idColumn build each row's key.
func Ready(q *bun.SelectQuery, prefix, idColumn string) *bun.SelectQuery {
	return q.Where("not exists (select 1 from work_backoff b where b.work_key = ? || ?::text and b.next_attempt_at > now())",
		prefix, bun.Ident(idColumn))
}
