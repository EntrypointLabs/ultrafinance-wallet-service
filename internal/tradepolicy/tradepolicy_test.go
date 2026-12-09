// Checks the policy reader on a real Postgres as the app role: the newest version wins, an app without one reads as
// no policy, an answer is kept for the cache time only and a failed read never, plus the tier read and the helpers.

package tradepolicy

import (
	"context"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/marketclass"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// num returns a pointer to the decimal written as s.
func num(s string) *decimal.Decimal {
	d := decimal.RequireFromString(s)
	return &d
}

// text returns a pointer to s.
func text(s string) *string {
	return &s
}

// TestReaderKeepsPoliciesBriefly checks an app's policy is read once per cache time, per app, and that a failed read is returned and not kept.
func TestReaderKeepsPoliciesBriefly(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	app, other := testdb.App(t, d.Admin), testdb.App(t, d.Admin)
	now := time.Unix(1_000, 0)
	r := New(d.App.DB, DefaultTTL)
	r.now = func() time.Time { return now }

	none, err := r.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Zero(t, none.Version, "an app that saved no policy has none")
	require.Nil(t, none.MaxLeverage)

	testdb.TradingPolicy(t, d.Admin, app.AppID, map[string]any{"max_leverage": 20})
	kept, err := r.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Zero(t, kept.Version, "the answer, even no policy, is kept for the cache time")

	now = now.Add(DefaultTTL)
	fresh, err := r.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Equal(t, 1, fresh.Version)
	require.Equal(t, "20", fresh.MaxLeverage.String())

	testdb.TradingPolicy(t, d.Admin, app.AppID, map[string]any{
		"max_leverage_crypto": 50, "max_leverage_stocks": 2.5, "blocked_countries": pgdialect.Array([]string{"IR"}),
		"blocked_perps_countries": pgdialect.Array([]string{"US"}), "pinned_perps_venue": "phoenix",
	})
	now = now.Add(DefaultTTL - time.Second)
	still, err := r.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Equal(t, 1, still.Version, "a newer version is not seen before the cache time ends")
	otherPolicy, err := r.For(ctx, other.AppID)
	require.NoError(t, err)
	require.Zero(t, otherPolicy.Version, "each app has its own policy")

	now = now.Add(time.Second)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = r.For(cancelled, app.AppID)
	require.Error(t, err, "an expired answer is read again and a failed read is not hidden")
	newest, err := r.For(ctx, app.AppID)
	require.NoError(t, err, "the failure was not kept")
	require.Equal(t, 2, newest.Version, "the highest version applies")
	require.Nil(t, newest.MaxLeverage)
	require.Equal(t, map[string]string{"crypto": "50", "stocks": "2.5"}, newest.ClassCaps())
	require.Equal(t, []string{"IR"}, newest.BlockedCountries)
	require.Equal(t, map[string]string{"perps": "phoenix"}, newest.VenuePins())

	always := New(d.App.DB, 0)
	first, err := always.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Equal(t, 2, first.Version)
	testdb.TradingPolicy(t, d.Admin, app.AppID, map[string]any{})
	next, err := always.For(ctx, app.AppID)
	require.NoError(t, err)
	require.Equal(t, 3, next.Version, "a cache time of zero reads every time")
}

// TestPolicyAnswers checks the caps per asset class, the blocked answer for a country, the pins and the lowest cap.
func TestPolicyAnswers(t *testing.T) {
	p := Policy{
		MaxLeverage: num("20"), MaxLeverageCrypto: num("50"), MaxLeverageCommodities: num("5"),
		BlockedCountries: []string{"IR"}, BlockedPerpsCountries: []string{"US", "IR"},
		PinnedSpotVenue: text("jupiter"),
	}
	require.Equal(t, "50", p.SymbolCap("BTC-PERP", "").String())
	require.Equal(t, "5", p.SymbolCap("XAU-PERP", "").String())
	require.Equal(t, "5", p.SymbolCap("BTC-PERP", "Commodities").String(), "the venue's class name wins over the symbol")
	require.Nil(t, p.SymbolCap("BTC-PERP", "equities"))
	require.Equal(t, "50", p.SymbolCap("BTC-PERP", "bonds").String(), "a class name we do not know falls back to the symbol")
	require.Nil(t, p.SymbolCap("AAPLx/USDC", ""))
	require.Nil(t, p.ClassCap(marketclass.Forex))
	require.Nil(t, p.ClassCap("bonds"))
	require.Equal(t, map[string]string{"crypto": "50", "commodities": "5"}, p.ClassCaps())
	require.Empty(t, Policy{}.ClassCaps())

	require.Equal(t, BlockedAll, p.Blocked(text("IR")), "blocked from everything wins over blocked from perps")
	require.Equal(t, BlockedPerps, p.Blocked(text("US")))
	require.Equal(t, BlockedNone, p.Blocked(text("NG")))
	require.Equal(t, BlockedNone, p.Blocked(nil), "an unknown country is never blocked")
	require.Equal(t, BlockedNone, p.Blocked(text("")))
	require.Equal(t, BlockedNone, Policy{}.Blocked(text("IR")))

	require.Equal(t, map[string]string{"spot": "jupiter"}, p.VenuePins())
	require.Empty(t, Policy{}.VenuePins())

	require.Nil(t, Lowest())
	require.Nil(t, Lowest(nil, num("0")))
	require.Equal(t, "3", Lowest(num("20"), nil, num("3"), num("7.5")).String())
}

// TestTierFor checks a tier's products and cap come from its newest version in force, and that a tier with no row allows both products with no cap.
func TestTierFor(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	app := testdb.App(t, d.Admin)
	user := testdb.ConsoleUser(t, d.Admin)

	open, err := TierFor(ctx, d.App, app.AppID, 1)
	require.NoError(t, err)
	require.Equal(t, Tier{SpotEnabled: true, PerpsEnabled: true}, open)

	save := func(version int, perps bool, leverage any, effective string) {
		t.Helper()
		_, err := d.Admin.ExecContext(ctx, `insert into tier_limit (app_id, tier, version, name, max_leverage, perps_enabled, effective_at, changed_by)
			values (?, 1, ?, 'tier', ?, ?, now() + ?::interval, ?)`, app.AppID, version, leverage, perps, effective, user.ID)
		require.NoError(t, err)
	}
	save(1, false, 5, "-1 hour")
	save(2, true, nil, "1 hour")
	got, err := TierFor(ctx, d.App, app.AppID, 1)
	require.NoError(t, err)
	require.True(t, got.SpotEnabled)
	require.False(t, got.PerpsEnabled, "a version not yet in force does not apply")
	require.Equal(t, "5", got.MaxLeverage.String())
	other, err := TierFor(ctx, d.App, app.AppID, 2)
	require.NoError(t, err)
	require.Equal(t, Tier{SpotEnabled: true, PerpsEnabled: true}, other, "another tier has its own row")
}
