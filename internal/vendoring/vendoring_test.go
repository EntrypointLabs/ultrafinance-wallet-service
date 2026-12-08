// Checks the vendoring client reads an app's prediction venue switches, treats a venue it does not name as off, keeps
// an answer for the cache time only, and never keeps a failed or malformed read.

package vendoring

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPredictionVenues checks switches are read per app, cached for the cache time, and that failures fail closed and are retried.
func TestPredictionVenues(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	body := atomic.Value{}
	body.Store(`{"items":[{"venue":"world","enabled":true},{"venue":"jupiter_pm","enabled":false}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/internal/v1/apps/7/prediction-venues" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	now := time.Unix(1_000, 0)
	c := New(srv.URL+"/", srv.Client(), 5*time.Second)
	c.now = func() time.Time { return now }

	on, err := c.Enabled(ctx, 7, "world")
	require.NoError(t, err)
	require.True(t, on)
	on, err = c.Enabled(ctx, 7, "jupiter_pm")
	require.NoError(t, err)
	require.False(t, on)
	on, err = c.Enabled(ctx, 7, "never_set")
	require.NoError(t, err)
	require.False(t, on, "a venue the reply does not name was never set")
	require.EqualValues(t, 1, hits.Load(), "the app's answer is kept for the cache time")

	now = now.Add(5 * time.Second)
	status.Store(http.StatusServiceUnavailable)
	_, err = c.Enabled(ctx, 7, "world")
	require.ErrorIs(t, err, ErrUnexpectedReply, "an expired answer is read again and a failure is not hidden")
	status.Store(http.StatusOK)
	body.Store(`{"items":null}`)
	_, err = c.Enabled(ctx, 7, "world")
	require.ErrorIs(t, err, ErrUnexpectedReply, "a reply without a list is refused")
	body.Store(`{"items":[{"venue":"world","enabled":false}]}`)
	on, err = c.Enabled(ctx, 7, "world")
	require.NoError(t, err)
	require.False(t, on, "a failed read is never kept, so the next one asks again")
	require.EqualValues(t, 4, hits.Load())

	srv.Close()
	now = now.Add(time.Minute)
	_, err = c.Enabled(ctx, 7, "world")
	require.Error(t, err, "vendoring unreachable")
}
