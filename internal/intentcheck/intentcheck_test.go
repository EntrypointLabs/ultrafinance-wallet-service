// Tests for the intent checker against a real database: intents a crash left open are settled from their target
// row, live work is flagged once it is stuck, undecidable intents become unknown with one alert, and six replicas
// running at once settle each intent exactly once.

package intentcheck

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// alerts records every alert raised.
type alerts struct {
	mu  sync.Mutex
	got []Alert
}

// Intent records one alert.
func (a *alerts) Intent(_ context.Context, al Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, al)
	return nil
}

// codes returns the code of every alert raised so far.
func (a *alerts) codes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.got))
	for _, al := range a.got {
		out = append(out, al.Code)
	}
	return out
}

// fixture holds a database with one app, one movement and helpers to add legs and intents.
type fixture struct {
	t     *testing.T
	d     testdb.DB
	app   model.App
	mv    model.Movement
	alert *alerts
}

// newFixture builds a database with a till, a venue account and one movement between them.
func newFixture(t *testing.T) fixture {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	address, privy := "0x00000000000000000000000000000000000000c1", "privy-till"
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "till",
		Address: &address, PrivyWalletID: &privy, Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d1"}
	_, err = d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
	require.NoError(t, err)
	mv := model.Movement{
		AppID: &app.AppID, CustomerID: &customer.ID, Kind: movement.KindFundCustomer, AssetID: assets.USDCHyperCore,
		Amount: model.NewAmount(5), Route: movement.RouteHyperCoreAction, FromPlatformWalletID: &till.ID, ToVenueAccountID: &va.ID, IdempotencyKey: "mv",
	}
	_, err = d.Admin.NewInsert().Model(&mv).Returning("*").Exec(ctx)
	require.NoError(t, err)
	return fixture{t: t, d: d, app: app, mv: mv, alert: &alerts{}}
}

// leg inserts a leg of the movement in the given state.
func (f fixture) leg(seq int16, status string, txHash *string) model.MovementLeg {
	l := model.MovementLeg{MovementID: f.mv.ID, Seq: seq, ChainID: testdb.ChainHyperCore, Action: "hypercore_send", SignerAddress: "0x00000000000000000000000000000000000000c1", Status: status, TxHash: txHash}
	if status == "confirmed" {
		l.ConfirmedAt = ledger.Ptr(time.Now())
	}
	_, err := f.d.Admin.NewInsert().Model(&l).Returning("*").Exec(context.Background())
	require.NoError(f.t, err)
	return l
}

// intent writes a business intent, as a run that crashed right after committing it would leave it.
func (f fixture) intent(key, target string, id *uuid.UUID) model.ProviderCall {
	call, err := providercall.Begin(context.Background(), f.d.App, providercall.Intent{
		AppID: &f.app.AppID, Provider: providercall.ProviderSigner, Operation: "sign", IdempotencyKey: key, Request: key, TargetType: target, TargetID: id,
	})
	require.NoError(f.t, err)
	return call
}

// status reads an intent's state and provider reference.
func (f fixture) status(id uuid.UUID) (string, *string) {
	var row model.ProviderCall
	require.NoError(f.t, f.d.Admin.NewSelect().Model(&row).Where("id = ?", id).Scan(context.Background()))
	return row.Status, row.ProviderRef
}

// checker returns a Checker whose clock is the given time after now.
func (f fixture) checker(ahead time.Duration) *Checker {
	c := New(f.d.App.DB, f.alert, zap.NewNop(), 15*time.Minute, 2*time.Hour)
	c.now = func() time.Time { return time.Now().Add(ahead) }
	return c
}

// TestSettlesIntentsFromTheirTarget covers every verdict a crash-left intent can get.
func TestSettlesIntentsFromTheirTarget(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hash := "0xabc"
	confirmed := f.leg(1, "confirmed", &hash)
	closed := f.leg(2, "failed", nil)
	live := f.leg(3, "broadcast", ledger.Ptr("0xdef"))
	signed := f.intent("signed", "movement_leg", &confirmed.ID)
	unsigned := f.intent("unsigned", "movement_leg", &closed.ID)
	running := f.intent("running", "movement_leg", &live.ID)
	orphan := f.intent("orphan", "movement_leg", ledger.Ptr(uuid.New()))
	wallet := f.intent("wallet", "customer_wallet", nil)
	fresh := f.intent("fresh", "movement_leg", &closed.ID)

	settled, err := f.checker(0).RunOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, settled, "intents younger than the grace period are left alone")
	status, _ := f.status(fresh.ID)
	require.Equal(t, providercall.StatusPending, status)

	settled, err = f.checker(20 * time.Minute).RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, settled)
	status, ref := f.status(signed.ID)
	require.Equal(t, providercall.StatusSucceeded, status)
	require.Equal(t, hash, *ref)
	status, _ = f.status(unsigned.ID)
	require.Equal(t, providercall.StatusUnknown, status, "a closed leg without a transaction may still have been sent")
	status, _ = f.status(running.ID)
	require.Equal(t, providercall.StatusPending, status)
	status, _ = f.status(orphan.ID)
	require.Equal(t, providercall.StatusUnknown, status)
	status, _ = f.status(wallet.ID)
	require.Equal(t, providercall.StatusUnknown, status)
	require.Equal(t, []string{CodeUnknown, CodeUnknown, CodeUnknown}, f.alert.codes(), "only intents that move money alert")

	_, err = f.checker(20 * time.Minute).RunOnce(ctx)
	require.NoError(t, err)
	require.Len(t, f.alert.codes(), 3, "an intent already unknown does not alert again")

	_, err = f.checker(3 * time.Hour).RunOnce(ctx)
	require.NoError(t, err)
	require.Contains(t, f.alert.codes(), CodeStuck)

	_, err = f.d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("status = 'confirmed'").Set("confirmed_at = now()").Where("id = ?", live.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = f.checker(20 * time.Minute).RunOnce(ctx)
	require.NoError(t, err)
	status, ref = f.status(running.ID)
	require.Equal(t, providercall.StatusSucceeded, status)
	require.Equal(t, "0xdef", *ref)
}

// TestReplicasSettleEachIntentOnce runs six checkers at once over the same intents.
func TestReplicasSettleEachIntentOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var ids []uuid.UUID
	for i := range 20 {
		hash := "0x" + uuid.NewString()
		l := f.leg(int16(i+1), "confirmed", &hash)
		ids = append(ids, f.intent("k"+uuid.NewString(), "movement_leg", &l.ID).ID)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 3 {
				_, err := f.checker(20 * time.Minute).RunOnce(ctx)
				require.NoError(t, err)
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		var row model.ProviderCall
		require.NoError(t, f.d.Admin.NewSelect().Model(&row).Where("id = ?", id).Scan(ctx))
		require.Equal(t, providercall.StatusSucceeded, row.Status)
		require.Equal(t, 1, row.Attempts, "each intent is marked exactly once")
	}
}

// TestRecoversAfterConnectionsDrop kills every connection the worker role holds and shows the next pass still settles each intent once.
func TestRecoversAfterConnectionsDrop(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hash := "0x" + uuid.NewString()
	l := f.leg(1, "confirmed", &hash)
	call := f.intent("drop", "movement_leg", &l.ID)
	c := f.checker(20 * time.Minute)
	require.NoError(t, f.d.App.PingContext(ctx))
	_, err := f.d.Admin.ExecContext(ctx, "select pg_terminate_backend(pid) from pg_stat_activity where usename = ?", testdb.AppRole)
	require.NoError(t, err)
	var settled int
	require.Eventually(t, func() bool {
		n, err := c.RunOnce(ctx)
		settled += n
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, 1, settled)
	var row model.ProviderCall
	require.NoError(t, f.d.Admin.NewSelect().Model(&row).Where("id = ?", call.ID).Scan(ctx))
	require.Equal(t, providercall.StatusSucceeded, row.Status)
	require.Equal(t, 1, row.Attempts)
}
