package copytrade_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/copytrade"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// fixture is one business with a trader and a copier who each hold a Hyperliquid account.
type fixture struct {
	d       testdb.DB
	assets  testdb.Assets
	app     model.App
	trader  model.Customer
	copier  model.Customer
	traderV model.VenueAccount
	copierV model.VenueAccount
}

// newFixture builds a business with a trader and a copier, each with a Hyperliquid account.
func newFixture(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	f := fixture{d: d, assets: testdb.Seed(t, d.Admin), app: testdb.App(t, d.Admin)}
	f.trader = testdb.Customer(t, d.Admin, f.app)
	f.copier = testdb.Customer(t, d.Admin, f.app)
	f.traderV = venueAccount(t, d, f.app, f.trader, "0x00000000000000000000000000000000000000e1")
	f.copierV = venueAccount(t, d, f.app, f.copier, "0x00000000000000000000000000000000000000e2")
	return f
}

// venueAccount inserts a Hyperliquid account for the customer.
func venueAccount(t *testing.T, d testdb.DB, app model.App, c model.Customer, address string) model.VenueAccount {
	t.Helper()
	va := model.VenueAccount{AppID: app.AppID, CustomerID: c.ID, Venue: "hyperliquid", AccountAddress: address}
	_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return va
}

// profit posts a realised profit of amount base units onto the customer's balance, as settlement would.
func (f fixture) profit(t *testing.T, va model.VenueAccount, ref string, amount int64) {
	t.Helper()
	ctx := context.Background()
	holding, err := ledger.EnsureAccount(ctx, f.d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &f.assets.USDCHyperCore, AppID: &f.app.AppID, VenueAccountID: &va.ID})
	require.NoError(t, err)
	balance, err := ledger.EnsureAccount(ctx, f.d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &f.app.AppID, CustomerID: &va.CustomerID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, f.d.App, ledger.PostRequest{
		Kind: ledger.KindTradeSettlement, AppID: &f.app.AppID, CustomerID: &va.CustomerID, IdempotencyKey: "test:" + ref, ExternalRef: ref,
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: balance.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// fill inserts one recorded fill for the venue account.
func (f fixture) fill(t *testing.T, va model.VenueAccount, ref, side, size, price string, start *string, notional int64, at time.Time) {
	t.Helper()
	_, err := f.d.Admin.NewRaw(`insert into venue_fill (app_id, external_ref, venue_account_id, customer_id, venue, symbol, side, size, price, notional, start_position, filled_at)
		values (?, ?, ?, ?, 'hyperliquid', 'BTC', ?, ?, ?, ?, ?, ?)`, f.app.AppID, ref, va.ID, va.CustomerID, side, size, price, notional, start, at).Exec(context.Background())
	require.NoError(t, err)
}

// TestFillsPageInRecordedOrder reads the feed one page at a time and gets every fill once, oldest recorded first, with its side and starting position.
func TestFillsPageInRecordedOrder(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	svc := copytrade.NewService(f.d.App.DB)
	now := time.Now().UTC()
	zero, half := "0", "0.5"
	f.fill(t, f.traderV, "hl:fill:1", "buy", "0.5", "100000", &zero, 50_000_000_000, now)
	f.fill(t, f.traderV, "hl:fill:2", "sell", "0.25", "101000", &half, 25_250_000_000, now)
	f.fill(t, f.copierV, "hl:fill:3", "buy", "0.01", "100000", nil, 1_000_000_000, now)
	other := testdb.App(t, f.d.Admin)

	first, err := svc.Fills(ctx, f.app.AppID, copytrade.FillPage{Limit: 2})
	require.NoError(t, err)
	require.Len(t, first, 2)
	last := first[1]
	rest, err := svc.Fills(ctx, f.app.AppID, copytrade.FillPage{AfterAt: last.CreatedAt, AfterRef: last.ExternalRef, Limit: 2})
	require.NoError(t, err)
	require.Len(t, rest, 1)
	refs := []string{first[0].ExternalRef, first[1].ExternalRef, rest[0].ExternalRef}
	require.ElementsMatch(t, []string{"hl:fill:1", "hl:fill:2", "hl:fill:3"}, refs)
	for _, fl := range append(first, rest...) {
		switch fl.ExternalRef {
		case "hl:fill:2":
			require.Equal(t, "sell", *fl.Side)
			require.Equal(t, "0.5", *fl.StartPosition)
			require.Equal(t, "25250000000", fl.Notional.String())
		case "hl:fill:3":
			require.Nil(t, fl.StartPosition)
		}
	}
	none, err := svc.Fills(ctx, other.AppID, copytrade.FillPage{})
	require.NoError(t, err)
	require.Empty(t, none)
}

// TestSummaryAndCopyFees accrues fees from a copier, refuses one the copier cannot cover, settles them to the trader and the business once however often it is sent, and shows them in the trader's summary.
func TestSummaryAndCopyFees(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	svc := copytrade.NewService(f.d.App.DB)
	f.profit(t, f.copierV, "hl:fill:9", 5_000_000)
	f.fill(t, f.traderV, "hl:fill:10", "buy", "1", "100", nil, 100_000_000, time.Now().UTC())

	empty, err := svc.Summary(ctx, f.app.AppID, f.trader.ID, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, "0", empty.Equity.String())
	require.Equal(t, "100000000", empty.Volume30d.String())
	require.Equal(t, []string{"perps"}, empty.Products30d)

	accrual := copytrade.Accrual{Ref: "perf:follow1:close1", CustomerID: f.copier.ID, Amount: model.NewAmount(1_000_000)}
	first, err := svc.Accrue(ctx, f.app.AppID, accrual)
	require.NoError(t, err)
	again, err := svc.Accrue(ctx, f.app.AppID, accrual)
	require.NoError(t, err)
	require.Equal(t, first.TransactionID, again.TransactionID)
	_, err = svc.Accrue(ctx, f.app.AppID, copytrade.Accrual{Ref: "perf:follow1:close2", CustomerID: f.copier.ID, Amount: model.NewAmount(9_000_000)})
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	_, err = svc.Accrue(ctx, f.app.AppID, copytrade.Accrual{Ref: "perf:x", CustomerID: uuid.New(), Amount: model.NewAmount(1)})
	require.Error(t, err)

	settlement := copytrade.Settlement{Ref: "settle:follow1:2026-12", TraderCustomerID: f.trader.ID, TraderAmount: model.NewAmount(700_000), BusinessAmount: model.NewAmount(300_000)}
	paid, err := svc.Settle(ctx, f.app.AppID, settlement)
	require.NoError(t, err)
	repeat, err := svc.Settle(ctx, f.app.AppID, settlement)
	require.NoError(t, err)
	require.Equal(t, paid.TransactionID, repeat.TransactionID)
	_, err = svc.Settle(ctx, f.app.AppID, copytrade.Settlement{Ref: "settle:more", TraderCustomerID: f.trader.ID, TraderAmount: model.NewAmount(1)})
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	for _, action := range []string{"copy_fee.accrued", "copy_fee.settled"} {
		n, err := f.d.Admin.NewSelect().Table("audit_event").Where("action = ?", action).Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, action)
	}

	trader, err := svc.Summary(ctx, f.app.AppID, f.trader.ID, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, "700000", trader.Equity.String())
	require.Equal(t, "700000", trader.CopyFeesEarned.String())
	copier, err := svc.Summary(ctx, f.app.AppID, f.copier.ID, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, "4000000", copier.Equity.String())
	require.Equal(t, "5000000", copier.RealisedPnl.String())
	require.Equal(t, "5000000", copier.RealisedPnl30d.String())
	testdb.LedgerBalanced(t, f.d)
}
