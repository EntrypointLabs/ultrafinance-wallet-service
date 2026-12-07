// Runs the float worker against a real Postgres: refills from the reserve and over CCTP, short spending limits, a new
// refill after a failed one, tills that need nothing, ceiling sweeps back toward the reserve, and five replicas
// checking the same till at once.

package float_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/float"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

// fixedLimit says the same amount is always left on every spending limit.
type fixedLimit struct {
	left int64
}

// Remaining returns the fixed amount.
func (f fixedLimit) Remaining(context.Context, model.ReserveSpendingLimit) (model.Amount, error) {
	return model.NewAmount(f.left), nil
}

// alerts records what the worker told staff.
type alerts struct {
	mu   sync.Mutex
	seen []float.Alert
}

// Alert records one alert.
func (a *alerts) Alert(_ context.Context, al float.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, al)
	return nil
}

// env is one test database with the Base reserve, the Base till and the HyperCore till.
type env struct {
	d        testdb.DB
	a        testdb.Assets
	staff    model.PlatformUser
	reserve  model.PlatformWallet
	baseTill model.PlatformWallet
	coreTill model.PlatformWallet
}

// setup creates the database and our wallets.
func setup(t *testing.T) env {
	t.Helper()
	d := testdb.New(t)
	e := env{d: d, a: testdb.Seed(t, d.Admin), staff: testdb.PlatformUser(t, d.Admin, "engineer")}
	e.reserve = wallet(t, d, model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe",
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("reserve-1"),
	}, "0x1111111111111111111111111111111111111111")
	e.baseTill = wallet(t, d, model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainBase, Custody: "privy",
		PrivyWalletID: ledger.Ptr("pw-base"),
	}, "0x2222222222222222222222222222222222222222")
	e.coreTill = wallet(t, d, model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy",
		PrivyWalletID: ledger.Ptr("pw-core"),
	}, "0x3333333333333333333333333333333333333333")
	return e
}

// wallet inserts an active platform wallet at an address.
func wallet(t *testing.T, d testdb.DB, w model.PlatformWallet, address string) model.PlatformWallet {
	t.Helper()
	w.Label, w.Address, w.Status = w.Role+"-"+w.ChainID, &address, "active"
	_, err := d.Admin.NewInsert().Model(&w).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return w
}

// rule inserts a float rule for a till: refill below 100 USDC up to 300 USDC from the source.
func (e env) rule(t *testing.T, till, source model.PlatformWallet, assetID int) model.TillFloatRule {
	t.Helper()
	r := model.TillFloatRule{
		TillWalletID: till.ID, ChainID: till.ChainID, AssetID: assetID, SourceWalletID: source.ID,
		LowWater: model.NewAmount(100_000_000), Target: model.NewAmount(300_000_000), ChangedBy: e.staff.ID,
	}
	_, err := e.d.Admin.NewInsert().Model(&r).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return r
}

// limit records the active spending limit from the Base reserve to the Base till.
func (e env) limit(t *testing.T) {
	t.Helper()
	l := model.ReserveSpendingLimit{
		ChainID: testdb.ChainBase, ReserveWalletID: e.reserve.ID, TillWalletID: e.baseTill.ID, AssetID: e.a.USDCBase,
		Amount: model.NewAmount(1_000_000_000), PeriodSeconds: 86400, OnchainRef: ledger.Ptr("allowance-module"), Status: "active",
	}
	_, err := e.d.Admin.NewInsert().Model(&l).Exec(context.Background())
	require.NoError(t, err)
}

// seed puts our own money into a wallet with a staff equity contribution.
func (e env) seed(t *testing.T, w model.PlatformWallet, assetID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	hold, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assetID, PlatformWalletID: &w.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key("seed", w.ID), ActorType: ledger.ActorPlatformUser, ActorID: e.staff.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: hold.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// TestRefillFromReserveOnce asks the reserve for exactly the shortfall and does not ask again while it is on its way.
func TestRefillFromReserveOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.limit(t)
	r := e.rule(t, e.baseTill, e.reserve, e.a.USDCBase)
	e.seed(t, e.baseTill, e.a.USDCBase, 40_000_000)
	w := float.New(e.d.App.DB, fixedLimit{left: 1_000_000_000}, &alerts{}, nil)

	m, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.NotNil(t, m)
	require.Equal(t, transit.KindReserveToTill, m.Kind)
	require.Equal(t, transit.RouteSameChain, m.Route)
	require.Equal(t, "260000000", m.Amount.String())
	require.Equal(t, e.reserve.ID, *m.FromPlatformWalletID)
	require.Nil(t, m.AppID)

	again, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.Nil(t, again)
	testdb.LedgerBalanced(t, e.d)
}

// TestShortLimitPullsWhatIsLeftAndAlerts never asks for more than the spending limit has left, and tells staff.
func TestShortLimitPullsWhatIsLeftAndAlerts(t *testing.T) {
	e := setup(t)
	e.limit(t)
	r := e.rule(t, e.baseTill, e.reserve, e.a.USDCBase)
	al := &alerts{}
	m, err := float.New(e.d.App.DB, fixedLimit{left: 120_000_000}, al, nil).Check(context.Background(), r)
	require.NoError(t, err)
	require.Equal(t, "120000000", m.Amount.String())
	require.Len(t, al.seen, 1)
	require.Equal(t, float.AlertLimitShort, al.seen[0].Code)
	require.Equal(t, "300000000", al.seen[0].Needed.String())
}

// TestNoLimitOrFullTillDoesNothing alerts when there is no spending limit and leaves a till above low water alone.
func TestNoLimitOrFullTillDoesNothing(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.rule(t, e.baseTill, e.reserve, e.a.USDCBase)
	al := &alerts{}
	w := float.New(e.d.App.DB, fixedLimit{left: 1_000_000_000}, al, nil)
	m, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.Nil(t, m)
	require.Equal(t, float.AlertNoSpendingLimit, al.seen[0].Code)

	e.limit(t)
	e.seed(t, e.baseTill, e.a.USDCBase, 150_000_000)
	m, err = w.Check(ctx, r)
	require.NoError(t, err)
	require.Nil(t, m)
	testdb.LedgerBalanced(t, e.d)
}

// TestHyperCoreTillRefilledFromBaseTill refills the HyperCore till from the Base till over standard CCTP, in Base USDC, recording HyperCore as the chain it lands on.
func TestHyperCoreTillRefilledFromBaseTill(t *testing.T) {
	e := setup(t)
	e.seed(t, e.baseTill, e.a.USDCBase, 1_000_000_000)
	r := e.rule(t, e.coreTill, e.baseTill, e.a.USDCHyperCore)
	m, err := float.New(e.d.App.DB, fixedLimit{}, &alerts{}, nil).Check(context.Background(), r)
	require.NoError(t, err)
	require.Equal(t, transit.KindTillRebalance, m.Kind)
	require.Equal(t, transit.RouteCCTPStandard, m.Route)
	require.Equal(t, e.a.USDCBase, m.AssetID)
	require.Equal(t, "300000000", m.Amount.String())
	require.Equal(t, e.coreTill.ChainID, *m.DestinationChainID)
	testdb.LedgerBalanced(t, e.d)
}

// TestReplicasStartOneRefill has five replicas check the same empty till at once and expects one refill.
func TestReplicasStartOneRefill(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.limit(t)
	e.rule(t, e.baseTill, e.reserve, e.a.USDCBase)
	var wg sync.WaitGroup
	for range 5 {
		w := float.New(e.d.App.DB, fixedLimit{left: 1_000_000_000}, &alerts{}, nil)
		wg.Go(func() {
			_, err := w.RunOnce(ctx)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	n, err := e.d.Admin.NewSelect().Table("movement").Where("to_platform_wallet_id = ?", e.baseTill.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

// TestFailedRefillIsFollowedByANewOne fails a refill while the till's balance is unchanged, then has five replicas
// check the till at once and expects exactly one new live refill, and no further one while it is open.
func TestFailedRefillIsFollowedByANewOne(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.limit(t)
	e.rule(t, e.baseTill, e.reserve, e.a.USDCBase)
	w := float.New(e.d.App.DB, fixedLimit{left: 1_000_000_000}, &alerts{}, nil)
	n, err := w.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, err = e.d.Admin.NewUpdate().Table("movement").Set("status = 'failed'").Set("failure_code = 'leg_failed:test'").
		Where("to_platform_wallet_id = ?", e.baseTill.ID).Exec(ctx)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 5 {
		replica := float.New(e.d.App.DB, fixedLimit{left: 1_000_000_000}, &alerts{}, nil)
		wg.Go(func() {
			_, err := replica.RunOnce(ctx)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	_, err = w.RunOnce(ctx)
	require.NoError(t, err)

	live, err := e.d.Admin.NewSelect().Table("movement").Where("to_platform_wallet_id = ?", e.baseTill.ID).
		Where("status = ?", transit.MovementRequested).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, live)
	total, err := e.d.Admin.NewSelect().Table("movement").Where("to_platform_wallet_id = ?", e.baseTill.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
}

// ceiling sets a till's ceiling and per-transfer cap on its float rule.
func (e env) ceiling(t *testing.T, r model.TillFloatRule, high int64, perTransfer *int64) model.TillFloatRule {
	t.Helper()
	r.HighWater = ledger.Ptr(model.NewAmount(high))
	if perTransfer != nil {
		r.MaxPerTransfer = ledger.Ptr(model.NewAmount(*perTransfer))
	}
	_, err := e.d.Admin.NewUpdate().Model(&r).Column("high_water", "max_per_transfer").WherePK().Exec(context.Background())
	require.NoError(t, err)
	return r
}

// TestCeilingSweepsSurplusToReserve sends a Base till's surplus down to target to its reserve, and only once while on its way.
func TestCeilingSweepsSurplusToReserve(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ceiling(t, e.rule(t, e.baseTill, e.reserve, e.a.USDCBase), 500_000_000, nil)
	e.seed(t, e.baseTill, e.a.USDCBase, 900_000_000)
	w := float.New(e.d.App.DB, fixedLimit{}, &alerts{}, nil)

	m, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.NotNil(t, m)
	require.Equal(t, transit.KindTillToReserve, m.Kind)
	require.Equal(t, transit.RouteSameChain, m.Route)
	require.Equal(t, "600000000", m.Amount.String())
	require.Equal(t, e.baseTill.ID, *m.FromPlatformWalletID)
	require.Equal(t, e.reserve.ID, *m.ToPlatformWalletID)
	require.Nil(t, m.AppID)

	again, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.Nil(t, again)
	testdb.LedgerBalanced(t, e.d)
}

// TestCeilingSweepIsCappedPerTransfer sweeps at most the per-transfer cap and leaves a till at its ceiling alone.
func TestCeilingSweepIsCappedPerTransfer(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ceiling(t, e.rule(t, e.baseTill, e.reserve, e.a.USDCBase), 500_000_000, ledger.Ptr(int64(250_000_000)))
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	w := float.New(e.d.App.DB, fixedLimit{}, &alerts{}, nil)
	m, err := w.Check(ctx, r)
	require.NoError(t, err)
	require.Nil(t, m)

	e.seedMore(t, e.baseTill, e.a.USDCBase, 400_000_000)
	m, err = w.Check(ctx, r)
	require.NoError(t, err)
	require.Equal(t, "250000000", m.Amount.String())
	testdb.LedgerBalanced(t, e.d)
}

// TestHyperCoreCeilingSweepsToBaseTill sends the HyperCore till's surplus to the Base till over standard CCTP, recording Base as the chain it lands on.
func TestHyperCoreCeilingSweepsToBaseTill(t *testing.T) {
	e := setup(t)
	r := e.ceiling(t, e.rule(t, e.coreTill, e.baseTill, e.a.USDCHyperCore), 500_000_000, nil)
	e.seed(t, e.coreTill, e.a.USDCHyperCore, 700_000_000)
	m, err := float.New(e.d.App.DB, fixedLimit{}, &alerts{}, nil).Check(context.Background(), r)
	require.NoError(t, err)
	require.Equal(t, transit.KindTillRebalance, m.Kind)
	require.Equal(t, transit.RouteCCTPStandard, m.Route)
	require.Equal(t, e.a.USDCHyperCore, m.AssetID)
	require.Equal(t, e.coreTill.ID, *m.FromPlatformWalletID)
	require.Equal(t, e.baseTill.ID, *m.ToPlatformWalletID)
	require.Equal(t, "400000000", m.Amount.String())
	var stored model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&stored).Where("id = ?", m.ID).Scan(context.Background()))
	require.NotNil(t, stored.DestinationChainID, "the HyperCore withdrawal's signing check needs the chain it lands on")
	require.Equal(t, testdb.ChainBase, *stored.DestinationChainID)
	testdb.LedgerBalanced(t, e.d)
}

// TestReplicasStartOneSweepAndOneAfterFailure has five replicas start one sweep, and one new sweep after it fails.
func TestReplicasStartOneSweepAndOneAfterFailure(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.ceiling(t, e.rule(t, e.baseTill, e.reserve, e.a.USDCBase), 500_000_000, nil)
	e.seed(t, e.baseTill, e.a.USDCBase, 900_000_000)
	replicas := func() {
		var wg sync.WaitGroup
		for range 5 {
			w := float.New(e.d.App.DB, fixedLimit{}, &alerts{}, nil)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}
	out := func() int {
		n, err := e.d.Admin.NewSelect().Table("movement").Where("from_platform_wallet_id = ?", e.baseTill.ID).Count(ctx)
		require.NoError(t, err)
		return int(n)
	}
	replicas()
	require.Equal(t, 1, out())
	_, err := e.d.Admin.NewUpdate().Table("movement").Set("status = 'failed'").Set("failure_code = 'leg_failed:test'").
		Where("from_platform_wallet_id = ?", e.baseTill.ID).Exec(ctx)
	require.NoError(t, err)
	replicas()
	replicas()
	require.Equal(t, 2, out())
	testdb.LedgerBalanced(t, e.d)
}

// seedMore adds more of our own money to a wallet that was already seeded.
func (e env) seedMore(t *testing.T, w model.PlatformWallet, assetID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	hold, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assetID, PlatformWalletID: &w.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key("seed-more", w.ID), ActorType: ledger.ActorPlatformUser, ActorID: e.staff.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: hold.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}
