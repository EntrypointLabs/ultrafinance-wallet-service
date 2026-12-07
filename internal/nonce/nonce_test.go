// Checks transaction numbers as the uf_app role: they start at 0 and count up, a rolled back send gives its
// number back, AtLeast only ever raises the counter, and parallel senders on one address never share a number.

package nonce_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/nonce"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// take runs Take in its own transaction, rolling back when rollback is true.
func take(t *testing.T, db *bun.DB, rollback bool) int64 {
	t.Helper()
	var n int64
	err := db.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		n, err = nonce.Take(ctx, tx, testdb.ChainBase, "0xabc")
		if err == nil && rollback {
			return errors.New("roll back")
		}
		return err
	})
	if !rollback {
		require.NoError(t, err)
	}
	return n
}

// TestTakeCountsUp checks ordering, give-back on rollback and the raise-only sync.
func TestTakeCountsUp(t *testing.T) {
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	require.Equal(t, int64(0), take(t, d.App.DB, false))
	require.Equal(t, int64(1), take(t, d.App.DB, true))
	require.Equal(t, int64(1), take(t, d.App.DB, false))
	require.NoError(t, nonce.AtLeast(context.Background(), d.App, testdb.ChainBase, "0xabc", 10))
	require.NoError(t, nonce.AtLeast(context.Background(), d.App, testdb.ChainBase, "0xabc", 3))
	require.Equal(t, int64(10), take(t, d.App.DB, false))
}

// TestTakeNeverRepeats checks that twenty parallel senders get twenty different numbers.
func TestTakeNeverRepeats(t *testing.T) {
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	var mu sync.Mutex
	seen := map[int64]bool{}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			var n int64
			err := d.App.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
				var err error
				n, err = nonce.Take(ctx, tx, testdb.ChainBase, "0xabc")
				return err
			})
			mu.Lock()
			defer mu.Unlock()
			assert.NoError(t, err)
			assert.False(t, seen[n])
			seen[n] = true
		})
	}
	wg.Wait()
	require.Len(t, seen, 20)
}
