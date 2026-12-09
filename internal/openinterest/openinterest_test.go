// Runs the open interest worker against a real Postgres with fake venues: racing replicas write one reading per
// business, venue and day, a reading inside the interval is skipped, a closed market drops to zero, and a venue that
// fails to read leaves the last good reading. The Hyperliquid and Phoenix readers value positions as the venues do.

package openinterest_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/openinterest"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// fakeReader serves each account the positions it was given, or fails while broken, counting the reads.
type fakeReader struct {
	mu        sync.Mutex
	positions map[string][]openinterest.Position
	broken    bool
	reads     atomic.Int32
}

// Positions returns the account's positions.
func (f *fakeReader) Positions(_ context.Context, account string) ([]openinterest.Position, error) {
	f.reads.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken {
		return nil, errors.New("venue down")
	}
	return f.positions[account], nil
}

// set replaces what the fake serves.
func (f *fakeReader) set(positions map[string][]openinterest.Position, broken bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions, f.broken = positions, broken
}

// position is one position of notional whole USDC.
func position(symbol string, long bool, usdc int64) openinterest.Position {
	return openinterest.Position{Symbol: symbol, Long: long, Notional: model.NewAmount(usdc * 1_000_000)}
}

// account inserts an activated Hyperliquid account for a new customer of app.
func account(t *testing.T, d testdb.DB, app model.App, address string) model.VenueAccount {
	t.Helper()
	customer := testdb.Customer(t, d.Admin, app)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: address, ActivatedAt: ledger.Ptr(time.Now())}
	_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return va
}

// reading returns the app's figures for a venue and day as "long short positions", and its markets the same way.
func reading(t *testing.T, d testdb.DB, appID int, day time.Time) (string, map[string]string) {
	t.Helper()
	ctx := context.Background()
	var total []string
	require.NoError(t, d.Admin.NewSelect().Table("open_interest_day").ColumnExpr("long_notional || ' ' || short_notional || ' ' || positions").
		Where("app_id = ?", appID).Where("venue = 'hyperliquid'").Where("day = ?", day).Scan(ctx, &total))
	var rows []struct {
		Symbol string `bun:"symbol"`
		Value  string `bun:"value"`
	}
	require.NoError(t, d.Admin.NewSelect().Table("open_interest_market").Column("symbol").ColumnExpr("long_notional || ' ' || short_notional || ' ' || positions AS value").
		Where("app_id = ?", appID).Where("day = ?", day).Scan(ctx, &rows))
	markets := map[string]string{}
	for _, r := range rows {
		markets[r.Symbol] = r.Value
	}
	if len(total) == 0 {
		return "", markets
	}
	return total[0], markets
}

// TestWorkerWritesOneReadingPerDay runs racing replicas over two apps and checks the day's figures, the interval, a closed market and a failing venue.
func TestWorkerWritesOneReadingPerDay(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	app, quiet := testdb.App(t, d.Admin), testdb.App(t, d.Admin)
	a := account(t, d, app, "0x00000000000000000000000000000000000000f1")
	b := account(t, d, app, "0x00000000000000000000000000000000000000f2")
	account(t, d, quiet, "0x00000000000000000000000000000000000000f3")
	reader := &fakeReader{}
	reader.set(map[string][]openinterest.Position{
		a.AccountAddress: {position("BTC", true, 100), position("ETH", false, 30)},
		b.AccountAddress: {position("BTC", false, 20)},
	}, false)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	worker := func() *openinterest.Worker {
		return openinterest.New(d.App.DB, map[string]openinterest.Reader{openinterest.VenueHyperliquid: reader}, 15*time.Minute, zap.NewNop()).
			WithClock(func() time.Time { return time.Unix(0, clock.Load()).UTC() })
	}
	run := func() {
		var wg sync.WaitGroup
		for range 4 {
			w := worker()
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}
	today := now.Truncate(24 * time.Hour)

	run()
	total, markets := reading(t, d, app.AppID, today)
	require.Equal(t, "100000000 50000000 3", total)
	require.Equal(t, map[string]string{"BTC": "100000000 20000000 2", "ETH": "0 30000000 1"}, markets)
	quietTotal, _ := reading(t, d, quiet.AppID, today)
	require.Equal(t, "0 0 0", quietTotal, "an app with nothing open is read as nothing open")
	require.EqualValues(t, 3, reader.reads.Load(), "each account read once however many replicas run")

	reader.set(map[string][]openinterest.Position{a.AccountAddress: {position("BTC", true, 80)}}, false)
	clock.Store(now.Add(5 * time.Minute).UnixNano())
	run()
	total, _ = reading(t, d, app.AppID, today)
	require.Equal(t, "100000000 50000000 3", total, "read less than an interval ago")

	clock.Store(now.Add(20 * time.Minute).UnixNano())
	run()
	total, markets = reading(t, d, app.AppID, today)
	require.Equal(t, "80000000 0 1", total)
	require.Equal(t, map[string]string{"BTC": "80000000 0 1", "ETH": "0 0 0"}, markets, "a closed market drops to zero")

	reader.set(nil, true)
	clock.Store(now.Add(40 * time.Minute).UnixNano())
	run()
	total, _ = reading(t, d, app.AppID, today)
	require.Equal(t, "80000000 0 1", total, "a failing venue keeps the last good reading")

	reader.set(map[string][]openinterest.Position{a.AccountAddress: {position("SOL", false, 7)}}, false)
	clock.Store(now.AddDate(0, 0, 1).UnixNano())
	run()
	total, _ = reading(t, d, app.AppID, today.AddDate(0, 0, 1))
	require.Equal(t, "0 7000000 1", total, "the next day gets its own reading")
	total, _ = reading(t, d, app.AppID, today)
	require.Equal(t, "80000000 0 1", total, "an earlier day is never changed")
}

// fakeStates serves one Hyperliquid account state.
type fakeStates struct {
	state venue.AccountState
}

// Balances returns the state.
func (f fakeStates) Balances(context.Context, string) (venue.AccountState, error) {
	return f.state, nil
}

// fakePhoenix serves one Phoenix trader's positions.
type fakePhoenix struct {
	positions []settlement.PhoenixPosition
}

// Positions returns the positions.
func (f fakePhoenix) Positions(context.Context, string) ([]settlement.PhoenixPosition, error) {
	return f.positions, nil
}

// TestReadersValuePositions checks Hyperliquid positions are valued at size times mark and Phoenix ones at their value, sides kept.
func TestReadersValuePositions(t *testing.T) {
	ctx := context.Background()
	hl := openinterest.Hyperliquid{States: fakeStates{state: venue.AccountState{Positions: []venue.Position{
		{Symbol: "BTC", Side: venue.Buy, Size: "0.5", MarkPrice: "90000.123"},
		{Symbol: "ETH", Side: venue.Sell, Size: "2", MarkPrice: "3000"},
		{Symbol: "DOGE", Side: venue.Buy, Size: "0"},
	}}}}
	got, err := hl.Positions(ctx, "0x1")
	require.NoError(t, err)
	require.Equal(t, []openinterest.Position{
		{Symbol: "BTC", Long: true, Notional: model.NewAmount(45_000_061_500)},
		{Symbol: "ETH", Long: false, Notional: model.NewAmount(6_000_000_000)},
	}, got)

	phx := openinterest.Phoenix{Venue: fakePhoenix{positions: []settlement.PhoenixPosition{
		{Symbol: "SOL", Value: decimal.RequireFromString("12.3456789")},
		{Symbol: "BTC", Value: decimal.RequireFromString("-3.25")},
		{Symbol: "ETH", Value: decimal.Zero},
	}}}
	got, err = phx.Positions(ctx, "AUTH")
	require.NoError(t, err)
	require.Equal(t, []openinterest.Position{
		{Symbol: "SOL", Long: true, Notional: model.NewAmount(12_345_678)},
		{Symbol: "BTC", Long: false, Notional: model.NewAmount(3_250_000)},
	}, got)
}
