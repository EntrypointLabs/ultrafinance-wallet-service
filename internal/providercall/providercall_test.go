// Checks the intent row as the uf_app role: a retry with the same key and request returns the same row, a key
// reused for a different request is refused, an outcome is recorded once, and finished rows leave the open list.

package providercall_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// TestBeginIsIdempotent checks replay, key reuse and the outcome marks.
func TestBeginIsIdempotent(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	app := testdb.App(t, d.Admin)
	in := providercall.Intent{AppID: &app.AppID, Provider: providercall.ProviderPrivy, Operation: "create_wallet", IdempotencyKey: "wallet:1", Request: map[string]string{"chain": "ethereum"}}

	first, err := providercall.Begin(ctx, d.App, in)
	require.NoError(t, err)
	again, err := providercall.Begin(ctx, d.App, in)
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)

	changed := in
	changed.Request = map[string]string{"chain": "solana"}
	_, err = providercall.Begin(ctx, d.App, changed)
	require.ErrorIs(t, err, providercall.ErrKeyReused)

	open, err := providercall.Open(ctx, d.App, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, open, 1)

	require.NoError(t, providercall.MarkUnknown(ctx, d.App, first, errors.New("timeout")))
	require.NoError(t, providercall.MarkSucceeded(ctx, d.App, first, "wallet-abc"))
	require.NoError(t, providercall.MarkFailed(ctx, d.App, first, errors.New("late")))
	done, err := providercall.Begin(ctx, d.App, in)
	require.NoError(t, err)
	require.Equal(t, providercall.StatusSucceeded, done.Status)
	require.Equal(t, "wallet-abc", *done.ProviderRef)
	require.Equal(t, 2, done.Attempts)

	open, err = providercall.Open(ctx, d.App, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, open)
}

// TestPlatformIntents checks platform intents live in their own table with the same replay and outcome rules.
func TestPlatformIntents(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	in := providercall.Intent{Provider: providercall.ProviderCCTP, Operation: "cctp_burn", IdempotencyKey: "leg:1", Request: map[string]int{"seq": 1}}

	first, err := providercall.Begin(ctx, d.Platform, in)
	require.NoError(t, err)
	require.True(t, first.Platform)
	again, err := providercall.Begin(ctx, d.App, in)
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)

	changed := in
	changed.Request = map[string]int{"seq": 2}
	_, err = providercall.Begin(ctx, d.App, changed)
	require.ErrorIs(t, err, providercall.ErrKeyReused)

	open, err := providercall.OpenPlatform(ctx, d.Platform, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, open, 1)
	business, err := providercall.Open(ctx, d.App, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, business)

	require.NoError(t, providercall.MarkSucceeded(ctx, d.App, first, "0xabc"))
	found, err := providercall.FindPlatform(ctx, d.Platform, providercall.ProviderCCTP, "leg:1")
	require.NoError(t, err)
	require.Equal(t, providercall.StatusSucceeded, found.Status)
	require.Equal(t, "0xabc", *found.ProviderRef)
}

// TestReplicasBeginOnce has five replicas record and settle the same intent at once, each under the intent lock.
func TestReplicasBeginOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	app := testdb.App(t, d.Admin)
	intents := []providercall.Intent{
		{AppID: &app.AppID, Provider: providercall.ProviderSigner, Operation: "agent_key", IdempotencyKey: "agent_1", Request: "a"},
		{Provider: providercall.ProviderSafe, Operation: "spending_limit_pull", IdempotencyKey: "leg:2", Request: "b"},
	}
	for _, in := range intents {
		var wg sync.WaitGroup
		errs := make(chan error, 5)
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if err := providercall.Lock(ctx, tx, in); err != nil {
						return err
					}
					call, err := providercall.Begin(ctx, tx, in)
					if err != nil {
						return err
					}
					return providercall.MarkSucceeded(ctx, tx, call, "ref")
				})
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
	}
	var business, platform, attempts int
	require.NoError(t, d.Admin.NewRaw("select count(*) from provider_call").Scan(ctx, &business))
	require.NoError(t, d.Admin.NewRaw("select count(*) from platform_provider_call").Scan(ctx, &platform))
	require.NoError(t, d.Admin.NewRaw("select sum(attempts) from (select attempts from provider_call union all select attempts from platform_provider_call) a").Scan(ctx, &attempts))
	require.Equal(t, 1, business)
	require.Equal(t, 1, platform)
	require.Equal(t, 2, attempts)
}
