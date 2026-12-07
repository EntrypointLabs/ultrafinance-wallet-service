// Checks the wait doubles from 30 seconds to the configured cap, and, as the uf_app role on a real Postgres, that a failing row
// is left out of a worker's list until its wait is over, its failures are counted, and a success clears it.

package backoff_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/worker"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// TestDelayDoubles checks the wait after each failure in a row.
func TestDelayDoubles(t *testing.T) {
	require.Equal(t, 30*time.Second, backoff.Delay(0))
	require.Equal(t, 30*time.Second, backoff.Delay(1))
	require.Equal(t, time.Minute, backoff.Delay(2))
	require.Equal(t, 2*time.Minute, backoff.Delay(3))
	require.Equal(t, 4*time.Minute, backoff.Delay(4))
	require.Equal(t, backoff.DefaultMaxWait, backoff.Delay(8))
	require.Equal(t, backoff.DefaultMaxWait, backoff.Delay(1000))
	backoff.SetMaxWait(time.Hour)
	t.Cleanup(func() { backoff.SetMaxWait(backoff.DefaultMaxWait) })
	require.Equal(t, time.Hour, backoff.Delay(1000))
	backoff.SetMaxWait(time.Second)
	require.Equal(t, backoff.FirstWait, backoff.Delay(1000))
}

// TestDelayMatchesTheKitBackoff checks Delay waits exactly as the hand-written doubling it replaced and the kit's Backoff, at every cap.
func TestDelayMatchesTheKitBackoff(t *testing.T) {
	t.Cleanup(func() { backoff.SetMaxWait(backoff.DefaultMaxWait) })
	for _, limit := range []time.Duration{backoff.DefaultMaxWait, time.Hour, 45 * time.Second, backoff.FirstWait} {
		backoff.SetMaxWait(limit)
		for failures := -1; failures <= 40; failures++ {
			wait := backoff.FirstWait
			for i := 1; i < failures && wait < limit; i++ {
				wait *= 2
			}
			require.Equal(t, min(wait, limit), backoff.Delay(failures), "limit %s, failures %d", limit, failures)
			require.Equal(t, worker.Backoff(backoff.FirstWait, limit, failures), backoff.Delay(failures))
		}
	}
}

// TestFailedRowWaits records failures for one of two rows and checks the list leaves it out until it is cleared.
func TestFailedRowWaits(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	_, err := d.Admin.ExecContext(ctx, "create table backoff_probe (id text primary key)")
	require.NoError(t, err)
	_, err = d.Admin.ExecContext(ctx, "insert into backoff_probe values ('a'), ('b')")
	require.NoError(t, err)
	_, err = d.Admin.ExecContext(ctx, "grant select on backoff_probe to uf_app")
	require.NoError(t, err)
	ready := func() []string {
		var ids []string
		q := d.App.NewSelect().Table("backoff_probe").Column("id").OrderExpr("id")
		require.NoError(t, backoff.Ready(q, "probe:", "backoff_probe.id").Scan(ctx, &ids))
		return ids
	}
	require.Equal(t, []string{"a", "b"}, ready())

	n, err := backoff.Failed(ctx, d.App, "probe:a", errors.New("boom"))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = backoff.Failed(ctx, d.App, "probe:a", errors.New("boom again"))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, []string{"b"}, ready())
	var lastError string
	require.NoError(t, d.Admin.NewSelect().Table("work_backoff").Column("last_error").Where("work_key = 'probe:a'").Scan(ctx, &lastError))
	require.Equal(t, "boom again", lastError)

	_, err = d.Admin.ExecContext(ctx, "update work_backoff set next_attempt_at = now() - interval '1 second'")
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, ready())
	require.NoError(t, backoff.Cleared(ctx, d.App, "probe:a"))
	count, err := d.Admin.NewSelect().Table("work_backoff").Count(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
}

// TestFailedWaitIsJittered checks a recorded failure waits its Delay plus at most the kit's Jitter of a fifth more.
func TestFailedWaitIsJittered(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	for attempt := 1; attempt <= 3; attempt++ {
		_, err := backoff.Failed(ctx, d.App, "probe:jitter", errors.New("boom"))
		require.NoError(t, err)
		var wait float64
		require.NoError(t, d.Admin.NewSelect().Table("work_backoff").
			ColumnExpr("extract(epoch from next_attempt_at - updated_at)").Where("work_key = 'probe:jitter'").Scan(ctx, &wait))
		delay := backoff.Delay(attempt).Seconds()
		require.GreaterOrEqual(t, wait, delay-0.001, "attempt %d", attempt)
		require.LessOrEqual(t, wait, delay*1.2+0.001, "attempt %d", attempt)
	}
}
