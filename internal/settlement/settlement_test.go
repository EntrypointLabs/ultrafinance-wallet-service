// Runs the settlement worker against a real Postgres with fake venues: Hyperliquid fills, funding and transfer
// fees, Phoenix trades, collateral moves and funding and Solana wallet swaps are settled by racing replicas, posted once each,
// even when read again, with tokens held at cost so the customer's balances reconcile with the fake chain.

package settlement_test

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// usdc is one USDC in base units.
const usdc = 1_000_000

// worldPrograms are World's prediction and DFlow programs, as SOLANA_VENUE_PROGRAMS_WORLD names them by default.
var worldPrograms = []sol.PublicKey{
	sol.MustPublicKeyFromBase58("prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM"),
	sol.MustPublicKeyFromBase58("DF1ow4tspfHX9JwWJsAb9epbkA8hmpSEAtxXy1V27QBH"),
}

// pmPrograms is the Jupiter prediction market program, as SOLANA_VENUE_PROGRAMS_JUPITER_PM names it by default.
var pmPrograms = []sol.PublicKey{sol.MustPublicKeyFromBase58("3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp")}

// fakeVenue serves the same history for every account, from the start time asked for.
type fakeVenue struct {
	at int64
}

// Fills returns three fills: a profit with a fee, a loss with a rebate, and a spot fill whose fee is not USDC.
func (f *fakeVenue) Fills(_ context.Context, _ string, start, _ time.Time) ([]hyperliquid.Fill, error) {
	return since(start, []hyperliquid.Fill{
		{Tid: 1, Time: f.at + 1000, Coin: "ETH", Sz: "0.5", Px: "3000.25", Side: "A", StartPosition: "0", Oid: 77, ClosedPnl: "3.5", Fee: "0.25", FeeToken: "USDC"},
		{Tid: 2, Time: f.at + 2000, Coin: "ETH", Sz: "1", Px: "2", Side: "B", StartPosition: "-0.5", ClosedPnl: "-1.25", Fee: "-0.01", FeeToken: "USDC"},
		{Tid: 3, Time: f.at + 3000, Coin: "PURR/USDC", Sz: "10", Px: "0.1", ClosedPnl: "0.0", Fee: "0.1", FeeToken: "PURR"},
	}, func(x hyperliquid.Fill) int64 { return x.Time }), nil
}

// FundingPayments returns one funding payment the account paid.
func (f *fakeVenue) FundingPayments(_ context.Context, _ string, start, _ time.Time) ([]hyperliquid.Funding, error) {
	p := hyperliquid.Funding{Time: f.at + 1500}
	p.Delta.Type, p.Delta.Coin, p.Delta.Usdc = "funding", "BTC", "-0.5"
	return since(start, []hyperliquid.Funding{p}, func(x hyperliquid.Funding) int64 { return x.Time }), nil
}

// LedgerUpdates returns a send whose fee this account paid and a deposit with no fee.
func (f *fakeVenue) LedgerUpdates(_ context.Context, account string, start, _ time.Time) ([]hyperliquid.LedgerUpdate, error) {
	send, _ := json.Marshal(map[string]string{"type": "send", "user": account, "destination": "0x01", "amount": "2", "fee": "1"})
	deposit, _ := json.Marshal(map[string]string{"type": "deposit", "usdc": "5"})
	return since(start, []hyperliquid.LedgerUpdate{
		{Time: f.at + 2500, Hash: "0xsend", Delta: send},
		{Time: f.at + 2600, Hash: "0xdeposit", Delta: deposit},
	}, func(x hyperliquid.LedgerUpdate) int64 { return x.Time }), nil
}

// since keeps the rows at or after start, as the venue does.
func since[T any](start time.Time, rows []T, at func(T) int64) []T {
	var out []T
	for _, r := range rows {
		if at(r) >= start.UnixMilli() {
			out = append(out, r)
		}
	}
	return out
}

// funded creates a customer of a new app with amount allocated and sent to an activated venue account.
func funded(t *testing.T, d testdb.DB, assets testdb.Assets, till model.PlatformWallet, n int, amount int64) (model.VenueAccount, model.LedgerAccount) {
	t.Helper()
	ctx := context.Background()
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(amount))
	va := model.VenueAccount{
		AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", ActivatedAt: ledger.Ptr(time.Now()),
		AccountAddress: "0x00000000000000000000000000000000000000a" + string(rune('0'+n)), CreatedAt: time.Now().Add(-time.Hour),
	}
	_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
	require.NoError(t, err)
	balance, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCHyperCore, AppID: &app.AppID, VenueAccountID: &va.ID})
	require.NoError(t, err)
	tillHolding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCHyperCore, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	post := func(kind string, debit, credit model.LedgerAccount) {
		_, err := ledger.Post(ctx, d.App, ledger.PostRequest{
			Kind: kind, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: ledger.Key(kind, va.ID),
			Entries: []ledger.Entry{
				{AccountID: debit.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
				{AccountID: credit.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
			},
		})
		require.NoError(t, err)
	}
	post(ledger.KindAllocate, treasury, balance)
	post(ledger.KindFundCustomer, holding, tillHolding)
	return va, holding
}

// seededTill inserts the HyperCore till and puts our own coins in it.
func seededTill(t *testing.T, d testdb.DB, assets testdb.Assets) model.PlatformWallet {
	t.Helper()
	ctx := context.Background()
	address := "0x00000000000000000000000000000000000000c1"
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "core till", Address: &address,
		PrivyWalletID: ledger.Ptr("privy-core-till"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCHyperCore, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(1_000 * usdc)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(1_000 * usdc)},
		},
	})
	require.NoError(t, err)
	return till
}

// TestReplicasPostEachEventOnce settles two accounts sharing venue ids from five replicas at once, twice over.
func TestReplicasPostEachEventOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := seededTill(t, d, assets)
	first, firstHolding := funded(t, d, assets, till, 1, 20*usdc)
	_, secondHolding := funded(t, d, assets, till, 2, 20*usdc)
	venue := &fakeVenue{at: time.Now().UnixMilli()}

	for range 2 {
		var wg sync.WaitGroup
		for range 5 {
			w := settlement.New(d.App.DB, venue, testdb.ChainHyperCore, zap.NewNop())
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	count := func(kind string) int {
		n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Count(ctx)
		require.NoError(t, err)
		return int(n)
	}
	require.Equal(t, 6, count(ledger.KindTradeSettlement))
	require.Equal(t, 4, count(ledger.KindVenueFee))
	for _, holding := range []model.LedgerAccount{firstHolding, secondHolding} {
		b, err := ledger.Balance(ctx, d.App, holding.ID)
		require.NoError(t, err)
		require.Equal(t, "20510000", b.String())
	}
	var cursor model.VenueSettlementCursor
	require.NoError(t, d.Admin.NewSelect().Model(&cursor).
		Where("venue_account_id = ?", first.ID).Where("stream = ?", settlement.StreamFills).Scan(ctx))
	require.Equal(t, venue.at+3000, cursor.SyncedToMS)
	var refs []string
	require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("external_ref").
		Where("kind = ?", ledger.KindVenueFee).Where("customer_id = ?", first.CustomerID).OrderExpr("external_ref").Scan(ctx, &refs))
	require.Equal(t, []string{"hl:fill:1:" + first.AccountAddress, "hl:ledger:0xsend:send:" + first.AccountAddress}, refs)
	require.Equal(t, 6, rowCount(t, d, "venue_fill", ""))
	var notional []string
	require.NoError(t, d.Admin.NewSelect().Table("venue_fill").Column("notional").
		Where("venue_account_id = ?", first.ID).OrderExpr("filled_at").Scan(ctx, &notional))
	require.Equal(t, []string{"1500125000", "2000000", "1000000"}, notional)
	var starts []string
	require.NoError(t, d.Admin.NewSelect().Table("venue_fill").ColumnExpr("coalesce(start_position::text, '-')").
		Where("venue_account_id = ?", first.ID).OrderExpr("filled_at").Scan(ctx, &starts))
	require.Equal(t, []string{"0", "-0.5", "-"}, starts, "the position before each fill, when the venue gave it")
	feed, err := settlement.Fills(ctx, d.App, "hyperliquid", strings.ToUpper(first.AccountAddress), 2)
	require.NoError(t, err)
	require.Len(t, feed, 2, "newest first, up to the limit, the address matched ignoring case")
	require.Equal(t, "PURR/USDC", feed[0].Symbol)
	require.Equal(t, "", feed[0].Fee, "a fee not paid in USDC is not shown")
	require.Equal(t, settlement.VenueFillView{
		Venue: "hyperliquid", Symbol: "ETH", Side: "buy", Size: "1", Price: "2", Fee: "-0.01",
		TradeID: "hl:fill:2:" + first.AccountAddress, FilledAt: feed[1].FilledAt,
	}, feed[1])
	all, err := settlement.Fills(ctx, d.App, "hyperliquid", first.AccountAddress, 100)
	require.NoError(t, err)
	require.Equal(t, "sell", all[2].Side)
	require.Equal(t, "77", all[2].OrderID)
	require.Equal(t, "0.25", all[2].Fee)
	none, err := settlement.Fills(ctx, d.App, "phoenix", first.AccountAddress, 100)
	require.NoError(t, err)
	require.Empty(t, none, "the address on another venue has no fills")
	testdb.LedgerBalanced(t, d)
}

// rowCount counts the rows of a table, only those matching where when it is not empty.
func rowCount(t *testing.T, d testdb.DB, table, where string, args ...any) int {
	t.Helper()
	q := d.Admin.NewSelect().Table(table)
	if where != "" {
		q = q.Where(where, args...)
	}
	n, err := q.Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// stallAlerts counts the stall alerts the worker sends, by stream.
type stallAlerts struct {
	mu   sync.Mutex
	seen map[string]int
}

// SettlementStalled records one stall alert.
func (a *stallAlerts) SettlementStalled(_ context.Context, s settlement.Stall) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen[s.Stream]++
	return nil
}

// TestRefusedPostStallsStreamAndAlertsOnce freezes a customer's balance, settles from five replicas twice, and
// expects every stream stopped, one alert per stream, nothing posted, and everything posted once it is unfrozen.
func TestRefusedPostStallsStreamAndAlertsOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := seededTill(t, d, assets)
	va, holding := funded(t, d, assets, till, 1, 20*usdc)
	venue := &fakeVenue{at: time.Now().UnixMilli()}
	var balance model.LedgerAccount
	require.NoError(t, d.Admin.NewSelect().Model(&balance).
		Where("kind = ?", ledger.AccountCustomerBalance).Where("customer_id = ?", va.CustomerID).Scan(ctx))
	setStatus := func(status string) {
		_, err := d.Platform.ExecContext(ctx, "select ledger_set_account_status(?, ?, 'settlement test')", balance.ID, status)
		require.NoError(t, err)
	}
	alerts := &stallAlerts{seen: map[string]int{}}
	settle := func() {
		var wg sync.WaitGroup
		for range 5 {
			w := settlement.New(d.App.DB, venue, testdb.ChainHyperCore, zap.NewNop()).WithAlerter(alerts)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	setStatus("frozen")
	settle()
	settle()
	require.Equal(t, map[string]int{settlement.StreamFills: 1, settlement.StreamFunding: 1, settlement.StreamLedgerUpdates: 1}, alerts.seen)
	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Len(t, stalled, 3)
	require.Equal(t, "hl:fill:1:"+va.AccountAddress, *stalled[0].StalledRef)
	b, err := ledger.Balance(ctx, d.App, holding.ID)
	require.NoError(t, err)
	require.Equal(t, "20000000", b.String())

	setStatus("open")
	settle()
	stalled, err = settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	b, err = ledger.Balance(ctx, d.App, holding.ID)
	require.NoError(t, err)
	require.Equal(t, "20510000", b.String())
	testdb.LedgerBalanced(t, d)
}

// TestClosedPeriodEventsPostInNextOpenPeriod settles events dated inside a closed period: each is posted once at the
// period's end with its venue time kept in the reference, and settling again from an old cursor posts nothing new.
func TestClosedPeriodEventsPostInNextOpenPeriod(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := seededTill(t, d, assets)
	va, holding := funded(t, d, assets, till, 1, 20*usdc)
	venue := &fakeVenue{at: time.Now().UnixMilli()}
	staff := testdb.PlatformUser(t, d.Admin, "admin")
	ends := time.UnixMilli(venue.at).Add(time.Minute).UTC().Truncate(time.Microsecond)
	_, err := d.Admin.ExecContext(ctx, `insert into accounting_period (starts_at, ends_at, status, closed_by, closed_at)
		values (?, ?, 'closed', ?, now())`, time.UnixMilli(venue.at).Add(-time.Hour), ends, staff.ID)
	require.NoError(t, err)
	alerts := &stallAlerts{seen: map[string]int{}}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, venue, testdb.ChainHyperCore, zap.NewNop()).WithAlerter(alerts)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	require.Empty(t, alerts.seen, "an event in a closed period is moved, not stalled")
	var dates []time.Time
	require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("effective_at").
		Where("kind in (?, ?)", ledger.KindTradeSettlement, ledger.KindVenueFee).Scan(ctx, &dates))
	require.Len(t, dates, 5)
	for _, at := range dates {
		require.True(t, at.Equal(ends), "posted at %s, want %s", at, ends)
	}
	var ref string
	require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("external_ref").
		Where("kind = ?", ledger.KindVenueFee).Where("idempotency_key like '%hl:fill:1:%'").Scan(ctx, &ref))
	require.Equal(t, "hl:fill:1:"+va.AccountAddress+"@"+strconv.FormatInt(venue.at+1000, 10), ref)

	_, err = d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").Where("venue_account_id = ?", va.ID).Exec(ctx)
	require.NoError(t, err)
	settle()
	require.Empty(t, alerts.seen)
	n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind in (?, ?)", ledger.KindTradeSettlement, ledger.KindVenueFee).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 5, n)
	b, err := ledger.Balance(ctx, d.App, holding.ID)
	require.NoError(t, err)
	require.Equal(t, "20510000", b.String())
	testdb.LedgerBalanced(t, d)
}

// builderVenue serves two fills carrying a builder fee, one paying the venue and one earning a rebate, and nothing else.
type builderVenue struct {
	fakeVenue
}

// Fills returns a fill whose 0.35 fee holds a 0.1 builder fee, and a rebated fill whose builder fee is 0.05.
func (f *builderVenue) Fills(_ context.Context, _ string, start, _ time.Time) ([]hyperliquid.Fill, error) {
	return since(start, []hyperliquid.Fill{
		{Tid: 11, Time: f.at + 1000, ClosedPnl: "0.0", Fee: "0.35", BuilderFee: "0.1", FeeToken: "USDC"},
		{Tid: 12, Time: f.at + 2000, ClosedPnl: "0.0", Fee: "0.04", BuilderFee: "0.05", FeeToken: "USDC"},
	}, func(x hyperliquid.Fill) int64 { return x.Time }), nil
}

// FundingPayments returns nothing.
func (f *builderVenue) FundingPayments(context.Context, string, time.Time, time.Time) ([]hyperliquid.Funding, error) {
	return nil, nil
}

// LedgerUpdates returns nothing.
func (f *builderVenue) LedgerUpdates(context.Context, string, time.Time, time.Time) ([]hyperliquid.LedgerUpdate, error) {
	return nil, nil
}

// TestBuilderFeePostsBusinessFee expects a fill's builder fee stalled until a builder wallet exists, then posted once
// as business_fee: the business's revenue, with the coins moved from the customer's venue account to the builder.
func TestBuilderFeePostsBusinessFee(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := seededTill(t, d, assets)
	va, holding := funded(t, d, assets, till, 1, 20*usdc)
	venue := &builderVenue{fakeVenue{at: time.Now().UnixMilli()}}
	alerts := &stallAlerts{seen: map[string]int{}}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, venue, testdb.ChainHyperCore, zap.NewNop()).WithAlerter(alerts)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	require.Equal(t, map[string]int{settlement.StreamFills: 1}, alerts.seen, "a builder fee with no builder wallet stalls the stream")
	b, err := ledger.Balance(ctx, d.App, holding.ID)
	require.NoError(t, err)
	require.Equal(t, "20000000", b.String())

	address := "0x00000000000000000000000000000000000000b1"
	builder := model.PlatformWallet{
		Role: "builder", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "builder", Address: &address,
		PrivyWalletID: ledger.Ptr("privy-builder"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err = d.Admin.NewInsert().Model(&builder).Returning("*").Exec(ctx)
	require.NoError(t, err)
	settle()
	settle()

	count := func(kind string) int {
		n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Count(ctx)
		require.NoError(t, err)
		return int(n)
	}
	require.Equal(t, 2, count(ledger.KindBusinessFee))
	require.Equal(t, 1, count(ledger.KindVenueFee), "only the first fill paid the venue")
	require.Equal(t, 1, count(ledger.KindTradeSettlement), "the second fill's rebate is folded into pnl")
	b, err = ledger.Balance(ctx, d.App, holding.ID)
	require.NoError(t, err)
	require.Equal(t, "19610000", b.String(), "20 less 0.25 venue fee and 0.15 builder fees, plus a 0.01 rebate")
	var builderHolding model.LedgerAccount
	require.NoError(t, d.Admin.NewSelect().Model(&builderHolding).
		Where("kind = ?", ledger.AccountWalletHolding).Where("platform_wallet_id = ?", builder.ID).Scan(ctx))
	b, err = ledger.Balance(ctx, d.App, builderHolding.ID)
	require.NoError(t, err)
	require.Equal(t, "150000", b.String())
	var revenue model.LedgerAccount
	require.NoError(t, d.Admin.NewSelect().Model(&revenue).
		Where("kind = ?", ledger.AccountBusinessFeeRevenue).Where("app_id = ?", va.AppID).Scan(ctx))
	b, err = ledger.Balance(ctx, d.App, revenue.ID)
	require.NoError(t, err)
	require.Equal(t, "150000", b.String())
	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	testdb.LedgerBalanced(t, d)
}

// fakeChain is one Solana wallet's history: every transaction it is given is kept and its balance changes applied.
type fakeChain struct {
	txs      []settlement.SolanaTx
	balances map[[2]string]*big.Int
	at       time.Time
}

// do records a transaction one second after the last, calling programs, with each change as owner, mint, delta.
func (c *fakeChain) do(sig string, programs []string, changes ...settlement.TokenChange) {
	c.at = c.at.Add(time.Second)
	for _, ch := range changes {
		key := [2]string{ch.Owner, ch.Mint}
		if c.balances[key] == nil {
			c.balances[key] = new(big.Int)
		}
		c.balances[key].Add(c.balances[key], ch.Delta)
	}
	c.txs = append(c.txs, settlement.SolanaTx{Signature: sig, Slot: uint64(len(c.txs) + 1), Time: c.at, Programs: programs, Changes: changes})
}

// Transactions returns the owner's transactions at or after since, oldest first.
func (c *fakeChain) Transactions(_ context.Context, owner string, since time.Time) ([]settlement.SolanaTx, error) {
	var out []settlement.SolanaTx
	for _, tx := range c.txs {
		if tx.Time.Before(since) {
			continue
		}
		for _, ch := range tx.Changes {
			if ch.Owner == owner {
				out = append(out, tx)
				break
			}
		}
	}
	return out, nil
}

// balance returns what the chain says an owner holds of a mint.
func (c *fakeChain) balance(owner, mint string) *big.Int {
	if b := c.balances[[2]string{owner, mint}]; b != nil {
		return b
	}
	return new(big.Int)
}

// signature builds a well-formed transaction signature from a name.
func signature(name string) string {
	return sol.Signature(sha512.Sum512([]byte(name))).String()
}

// change builds one balance change.
func change(owner, mint string, delta int64) settlement.TokenChange {
	return settlement.TokenChange{Owner: owner, Mint: mint, Delta: big.NewInt(delta)}
}

// solanaTill inserts our Solana till with our own USDC in it and returns it.
func solanaTill(t *testing.T, d testdb.DB, assets testdb.Assets) model.PlatformWallet {
	t.Helper()
	ctx := context.Background()
	address := sol.NewWallet().PublicKey().String()
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainSolana, Custody: "privy", Label: "solana till", Address: &address,
		PrivyWalletID: ledger.Ptr("privy-sol-till"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCSolana, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(1_000 * usdc)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(1_000 * usdc)},
		},
	})
	require.NoError(t, err)
	return till
}

// solanaCustomer creates a customer of a new app with one account per venue on one Solana address, and allocates
// amount and funds it to the first venue's account from the till.
func solanaCustomer(t *testing.T, d testdb.DB, assets testdb.Assets, till model.PlatformWallet, amount int64, venues ...string) map[string]model.VenueAccount {
	t.Helper()
	ctx := context.Background()
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCSolana, model.NewAmount(amount))
	address := sol.NewWallet().PublicKey().String()
	out := map[string]model.VenueAccount{}
	for _, v := range venues {
		va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: v, AccountAddress: address, CreatedAt: time.Now().Add(-time.Hour)}
		_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
		require.NoError(t, err)
		out[v] = va
	}
	first := out[venues[0]]
	balance, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCSolana, AppID: &app.AppID, VenueAccountID: &first.ID})
	require.NoError(t, err)
	tillHolding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCSolana, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	for _, p := range []struct {
		kind          string
		debit, credit model.LedgerAccount
	}{{ledger.KindAllocate, treasury, balance}, {ledger.KindFundCustomer, holding, tillHolding}} {
		_, err := ledger.Post(ctx, d.App, ledger.PostRequest{
			Kind: p.kind, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: ledger.Key(p.kind, first.ID),
			Entries: []ledger.Entry{
				{AccountID: p.debit.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
				{AccountID: p.credit.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
			},
		})
		require.NoError(t, err)
	}
	return out
}

// balanceOf returns the balance of the one account of a kind that matches where, or 0 when there is none.
func balanceOf(t *testing.T, d testdb.DB, kind, where string, arg any) *big.Int {
	t.Helper()
	ctx := context.Background()
	var accounts []model.LedgerAccount
	require.NoError(t, d.Admin.NewSelect().Model(&accounts).Where("kind = ?", kind).Where(where, arg).Scan(ctx))
	total := new(big.Int)
	for _, a := range accounts {
		b, err := ledger.Balance(ctx, d.App, a.ID)
		require.NoError(t, err)
		total.Add(total, b.BigInt())
	}
	return total
}

// TestSolanaSwapsHoldAtCostAndReconcileWithChain settles a customer's Jupiter and World trades from racing
// replicas, twice and once more from a reset cursor, and expects each trade posted once and the customer's
// balance plus holdings at cost to match the USDC and tokens the chain shows.
func TestSolanaSwapsHoldAtCostAndReconcileWithChain(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	vas := solanaCustomer(t, d, assets, till, 20*usdc, "jupiter", "world")
	jup := vas["jupiter"]
	var usdcAsset model.Asset
	require.NoError(t, d.Admin.NewSelect().Model(&usdcAsset).Where("id = ?", assets.USDCSolana).Scan(ctx))
	usdcMint, owner, fee := *usdcAsset.ContractAddress, jup.AccountAddress, *till.Address
	bonk, cash, yes := sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String()
	world := []string{worldPrograms[0].String()}
	chain := &fakeChain{balances: map[[2]string]*big.Int{}, at: time.Now().Add(-30 * time.Minute)}
	chain.do(signature("fund"), nil, change(fee, usdcMint, -20*usdc), change(owner, usdcMint, 20*usdc))
	chain.do(signature("buy-bonk"), nil, change(owner, usdcMint, -10_100_000), change(owner, bonk, 100_000_000), change(fee, usdcMint, 100_000))
	chain.do(signature("sell-half-bonk"), nil, change(owner, bonk, -50_000_000), change(owner, usdcMint, 6_930_000), change(fee, usdcMint, 70_000))
	chain.do(signature("buy-cash"), nil, change(owner, usdcMint, -5*usdc), change(owner, cash, 5*usdc))
	chain.do(signature("cash-for-yes"), world, change(owner, cash, -4*usdc), change(owner, yes, 8*usdc))
	chain.do(signature("yes-lost"), world, change(owner, yes, -8*usdc))
	chain.do(signature("sell-rest-bonk"), nil, change(owner, bonk, -50_000_000), change(owner, usdcMint, 3*usdc))
	chain.do(signature("pm-order"), []string{pmPrograms[0].String()}, change(owner, sol.NewWallet().PublicKey().String(), 5))
	chain.txs[1].Changes[1].Decimals = 5
	signed := model.SignatureRecord{
		AttemptID: uuid.New(), AppID: &jup.AppID, CustomerID: &jup.CustomerID, WalletAddress: &owner, WalletKind: "customer",
		Purpose: "trade", Outcome: "signed", RequestHash: make([]byte, 32), Signature: ledger.Ptr(signature("buy-bonk")),
		Caller: "routing", Summary: json.RawMessage(`{"venue":"jupiter","market":"BONK/USDC"}`),
	}
	_, err := d.App.NewInsert().Model(&signed).ExcludeColumn("seq", "id", "occurred_at").Exec(ctx)
	require.NoError(t, err)
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).
				WithSolana(chain, testdb.ChainSolana, worldPrograms, pmPrograms)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	settle()
	_, err = d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").Where("venue_account_id = ?", jup.ID).Exec(ctx)
	require.NoError(t, err)
	settle()

	count := func(kind string) int {
		n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Where("customer_id = ?", jup.CustomerID).Count(ctx)
		require.NoError(t, err)
		return int(n)
	}
	require.Equal(t, 5, count(ledger.KindPositionCost), "every buy and sale, not the token-for-token swap")
	require.Equal(t, 3, count(ledger.KindTradeSettlement))
	require.Equal(t, 2, count(ledger.KindBusinessFee))
	trades, err := d.Admin.NewSelect().Table("solana_trade").Where("customer_id = ?", jup.CustomerID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 6, trades, "the funding moved no token and the prediction market order is left to its own stream")
	bought, err := settlement.Fills(ctx, d.App, "jupiter", owner, 100)
	require.NoError(t, err)
	require.Len(t, bought, 4, "every Jupiter trade, newest first")
	require.Equal(t, settlement.VenueFillView{
		Venue: "jupiter", Symbol: "BONK/USDC", Side: "buy", Size: "1000", Price: "0.01", Fee: "0.1",
		OrderID: signature("buy-bonk"), TradeID: "sol:" + signature("buy-bonk") + ":" + owner, FilledAt: bought[3].FilledAt,
	}, bought[3], "the signed order's market, whole tokens, the price before our fee")
	require.Equal(t, bonk, bought[0].Symbol, "no signed order names the market, so the mint")
	require.Equal(t, "sell", bought[0].Side)
	require.Equal(t, "0.00000006", bought[0].Price, "3 USDC for 50000000 tokens of no decimals")
	worldFills, err := settlement.Fills(ctx, d.App, "world", owner, 100)
	require.NoError(t, err)
	require.Len(t, worldFills, 2, "World trades are recorded on the World account")

	customer := jup.CustomerID
	balance := balanceOf(t, d, ledger.AccountCustomerBalance, "customer_id = ?", customer)
	owned := balanceOf(t, d, ledger.AccountCustomerPosition, "customer_id = ?", customer)
	located := balanceOf(t, d, ledger.AccountPositionHolding, "customer_id = ?", customer)
	venueUSDC := new(big.Int).Add(
		balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", jup.ID),
		balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", vas["world"].ID))
	var positions []struct {
		Mint     string       `bun:"mint"`
		Quantity model.Amount `bun:"quantity"`
		Cost     model.Amount `bun:"cost"`
	}
	require.NoError(t, d.Admin.NewSelect().Table("solana_position").Column("mint", "quantity", "cost").
		Where("customer_id = ?", customer).Scan(ctx, &positions))
	atCost := new(big.Int)
	for _, p := range positions {
		require.Zero(t, p.Quantity.BigInt().Cmp(chain.balance(owner, p.Mint)), "quantity of %s matches the chain", p.Mint)
		atCost.Add(atCost, p.Cost.BigInt())
	}
	onChain := chain.balance(owner, usdcMint)
	require.Equal(t, "14830000", onChain.String())
	require.Equal(t, "1000000", atCost.String(), "one CASH left, bought at 1 USDC")
	require.Equal(t, onChain.String(), venueUSDC.String(), "venue holdings match the USDC on chain")
	require.Equal(t, atCost.String(), owned.String())
	require.Equal(t, atCost.String(), located.String())
	require.Equal(t, new(big.Int).Add(onChain, atCost).String(), new(big.Int).Add(balance, owned).String(),
		"customer_balance plus holdings at cost equals USDC on chain plus tokens at cost")
	require.Equal(t, "170000", balanceOf(t, d, ledger.AccountBusinessFeeRevenue, "app_id = ?", jup.AppID).String())
	stalled, err = settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	testdb.LedgerBalanced(t, d)
}

// fakePhoenix serves the same trades, collateral moves and funding payments for every account, from the time asked for.
type fakePhoenix struct {
	at      time.Time
	moves   []settlement.PhoenixCollateral
	funding []settlement.PhoenixFunding
}

// Funding returns the funding payments at or after since.
func (f *fakePhoenix) Funding(_ context.Context, _ string, since time.Time) ([]settlement.PhoenixFunding, error) {
	var out []settlement.PhoenixFunding
	for _, p := range f.funding {
		if !p.Time.Before(since) {
			out = append(out, p)
		}
	}
	return out, nil
}

// Collateral returns the collateral moves at or after since.
func (f *fakePhoenix) Collateral(_ context.Context, _ string, since time.Time) ([]settlement.PhoenixCollateral, error) {
	var out []settlement.PhoenixCollateral
	for _, m := range f.moves {
		if !m.Time.Before(since) {
			out = append(out, m)
		}
	}
	return out, nil
}

// Trades returns a profit paying a fee and a loss earning a rebate.
func (f *fakePhoenix) Trades(_ context.Context, _ string, since time.Time) ([]settlement.PhoenixTrade, error) {
	var out []settlement.PhoenixTrade
	for _, tr := range []settlement.PhoenixTrade{
		{ID: "f1", Time: f.at.Add(time.Second), RealizedPnl: "3.5", Fee: "0.25", Symbol: "SOL", Size: "-2", Price: "100.5"},
		{ID: "f2", Time: f.at.Add(2 * time.Second), RealizedPnl: "-1.25", Fee: "-0.01", Symbol: "SOL", Size: "1", Price: "99"},
	} {
		if !tr.Time.Before(since) {
			out = append(out, tr)
		}
	}
	return out, nil
}

// TestPhoenixTradesPostOnce settles a Phoenix account from racing replicas, twice and again from a reset cursor,
// and expects each trade's pnl and fee posted once, with the rebate folded into pnl.
func TestPhoenixTradesPostOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	va := solanaCustomer(t, d, assets, till, 20*usdc, "phoenix")["phoenix"]
	venue := &fakePhoenix{at: time.Now().Add(-time.Minute)}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).WithPhoenix(venue, testdb.ChainSolana)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	settle()
	_, err := d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").Where("venue_account_id = ?", va.ID).Exec(ctx)
	require.NoError(t, err)
	settle()

	n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindTradeSettlement).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	n, err = d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindVenueFee).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Equal(t, "22010000", balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", va.ID).String())
	var refs []string
	require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("external_ref").
		Where("kind = ?", ledger.KindVenueFee).Scan(ctx, &refs))
	require.Equal(t, []string{"phx:trade:f1:" + va.AccountAddress}, refs)
	var sizes []string
	require.NoError(t, d.Admin.NewSelect().Table("venue_fill").ColumnExpr("size || ' ' || notional").
		Where("venue_account_id = ?", va.ID).OrderExpr("filled_at").Scan(ctx, &sizes))
	require.Equal(t, []string{"2 201000000", "1 99000000"}, sizes)
	testdb.LedgerBalanced(t, d)
}

// TestPhoenixFundingPostsOnce settles a Phoenix account's funding from racing replicas, twice and again from a
// reset cursor, and expects each payment posted once as trade_settlement on its Phoenix holding, a received payment
// debiting the holding and crediting the customer and a paid one the other way round.
func TestPhoenixFundingPostsOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	va := solanaCustomer(t, d, assets, till, 20*usdc, "phoenix")["phoenix"]
	at := time.Now().Add(-time.Minute)
	venue := &fakePhoenix{at: at, funding: []settlement.PhoenixFunding{
		{Ref: "SOL:0:1", Time: at.Add(3 * time.Second), Payment: "0.5"},
		{Ref: "BTC:1:2", Time: at.Add(4 * time.Second), Payment: "-0.2"},
	}}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).WithPhoenix(venue, testdb.ChainSolana)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	settle()
	_, err := d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").Where("venue_account_id = ?", va.ID).Exec(ctx)
	require.NoError(t, err)
	settle()

	var cursor int64
	require.NoError(t, d.Admin.NewSelect().Table("venue_settlement_cursor").Column("synced_to_ms").
		Where("venue_account_id = ?", va.ID).Where("stream = ?", settlement.StreamPhoenixFunding).Scan(ctx, &cursor))
	require.Equal(t, at.Add(4*time.Second).UnixMilli(), cursor)
	var posts []struct {
		ExternalRef string `bun:"external_ref"`
		Kind        string `bun:"kind"`
		Direction   string `bun:"direction"`
		Amount      string `bun:"amount"`
	}
	holding := d.Admin.NewSelect().Table("ledger_account").Column("id").
		Where("kind = ?", ledger.AccountVenueHolding).Where("venue_account_id = ?", va.ID)
	require.NoError(t, d.Admin.NewSelect().TableExpr("ledger_transaction AS t").
		Join("JOIN ledger_entry AS e ON e.ledger_transaction_id = t.id").
		ColumnExpr("t.external_ref, t.kind, e.direction, e.amount::text AS amount").
		Where("t.external_ref LIKE 'phx:funding:%'").Where("e.ledger_account_id IN (?)", holding).
		OrderExpr("t.external_ref").Scan(ctx, &posts))
	require.Len(t, posts, 2, "each payment posted once")
	require.Equal(t, "phx:funding:BTC:1:2:"+va.AccountAddress, posts[0].ExternalRef)
	require.Equal(t, ledger.KindTradeSettlement, posts[0].Kind)
	require.Equal(t, "credit", posts[0].Direction, "funding paid leaves the Phoenix holding")
	require.Equal(t, "200000", posts[0].Amount)
	require.Equal(t, "phx:funding:SOL:0:1:"+va.AccountAddress, posts[1].ExternalRef)
	require.Equal(t, "debit", posts[1].Direction, "funding received adds to the Phoenix holding")
	require.Equal(t, "500000", posts[1].Amount)
	require.Equal(t, "22310000", balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", va.ID).String(),
		"20 funded, the fake's trades' 2.01 net, 0.5 funding received and 0.2 paid")
	require.Equal(t, "22310000", balanceOf(t, d, ledger.AccountCustomerBalance, "customer_id = ?", va.CustomerID).String())
	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	testdb.LedgerBalanced(t, d)
}

// TestPhoenixAPIReadsFundingHistory pages Phoenix's funding history the way its API serves it and keeps every
// subaccount's payments since the cursor, named by market, subaccount and settlement time.
func TestPhoenixAPIReadsFundingHistory(t *testing.T) {
	since := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/trader/AUTH/funding-history", r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		event := func(ts, symbol string, sub int, payment string) map[string]any {
			return map[string]any{
				"timestamp": ts, "symbol": symbol, "subaccountIndex": sub, "fundingPayment": payment,
				"fundingRatePercentage": "0.001", "positionSize": "10", "positionSide": "Long",
			}
		}
		page := map[string]any{"hasMore": false}
		if r.URL.Query().Get("cursor") == "" {
			page = map[string]any{"hasMore": true, "nextCursor": "older+/=", "events": []any{
				event("2026-11-09T20:00:00Z", "SOL", 0, "-0.123"),
				event("2026-11-09T20:00:00Z", "BTC", 2, "0.5"),
			}}
		} else {
			page["events"] = []any{
				event("2026-11-09T19:00:00Z", "SOL", 0, "0.01"),
				event("2026-11-08T19:00:00Z", "SOL", 0, "9"),
			}
		}
		require.NoError(t, json.NewEncoder(w).Encode(page))
	}))
	defer srv.Close()

	got, err := settlement.PhoenixAPI{Base: srv.URL, HTTP: srv.Client()}.Funding(context.Background(), "AUTH", since)
	require.NoError(t, err)
	require.Equal(t, []string{"limit=100&pdaIndex=0", "cursor=older%2B%2F%3D&limit=100&pdaIndex=0"}, queries)
	at := time.Date(2026, 11, 9, 20, 0, 0, 0, time.UTC)
	require.Equal(t, []settlement.PhoenixFunding{
		{Ref: "SOL:0:" + strconv.FormatInt(at.UnixMilli(), 10), Time: at, Payment: "-0.123"},
		{Ref: "BTC:2:" + strconv.FormatInt(at.UnixMilli(), 10), Time: at, Payment: "0.5"},
		{Ref: "SOL:0:" + strconv.FormatInt(at.Add(-time.Hour).UnixMilli(), 10), Time: at.Add(-time.Hour), Payment: "0.01"},
	}, got)
}

// TestReadTransactionReadsTokenChanges reads a confirmed transaction's programs and its per-owner, per-mint token
// balance changes from the metadata, the way a node returns it.
func TestReadTransactionReadsTokenChanges(t *testing.T) {
	payer, program := sol.NewWallet().PublicKey(), worldPrograms[0]
	usdcMint, outcome := sol.NewWallet().PublicKey(), sol.NewWallet().PublicKey()
	tx, err := sol.NewTransaction([]sol.Instruction{sol.NewInstruction(program, sol.AccountMetaSlice{sol.Meta(payer).SIGNER().WRITE()}, []byte{1})},
		sol.Hash{}, sol.TransactionPayer(payer))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	balance := func(index uint16, mint sol.PublicKey, amount string) map[string]any {
		return map[string]any{"accountIndex": index, "owner": payer.String(), "mint": mint.String(), "uiTokenAmount": map[string]any{"amount": amount, "decimals": 6}}
	}
	body, err := json.Marshal(map[string]any{
		"slot": 42, "blockTime": 1_700_000_000,
		"transaction": []string{base64.StdEncoding.EncodeToString(raw), "base64"},
		"meta": map[string]any{
			"err": nil, "fee": 5000, "preBalances": []int{1, 1}, "postBalances": []int{1, 1},
			"preTokenBalances":  []any{balance(2, usdcMint, "5000000"), balance(3, outcome, "0")},
			"postTokenBalances": []any{balance(2, usdcMint, "1000000"), balance(3, outcome, "8000000")},
		},
	})
	require.NoError(t, err)
	var res rpc.GetTransactionResult
	require.NoError(t, json.Unmarshal(body, &res))

	got, err := settlement.ReadTransaction("sig", &res)
	require.NoError(t, err)
	require.Equal(t, uint64(42), got.Slot)
	require.Equal(t, int64(1_700_000_000), got.Time.Unix())
	require.Equal(t, []string{program.String()}, got.Programs)
	require.Len(t, got.Changes, 2)
	require.Equal(t, usdcMint.String(), got.Changes[0].Mint)
	require.Equal(t, "-4000000", got.Changes[0].Delta.String())
	require.Equal(t, outcome.String(), got.Changes[1].Mint)
	require.Equal(t, "8000000", got.Changes[1].Delta.String())
	require.Equal(t, uint8(6), got.Changes[1].Decimals)
}

// fakePredictions serves the same prediction market history for every account, from the time asked for.
type fakePredictions struct {
	events []settlement.PredictionEvent
}

// History returns the events at or after since.
func (f *fakePredictions) History(_ context.Context, _ string, since time.Time) ([]settlement.PredictionEvent, error) {
	var out []settlement.PredictionEvent
	for _, e := range f.events {
		if !e.Time.Before(since) {
			out = append(out, e)
		}
	}
	return out, nil
}

// TestJupiterPMBooksOrdersOnce checks racing and repeated settlement of Jupiter prediction market events books each one once.
func TestJupiterPMBooksOrdersOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	vas := solanaCustomer(t, d, assets, till, 20*usdc, "jupiter", "jupiter_pm")
	pm := vas["jupiter_pm"]
	p1, p2, p3, p4 := sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String()
	at := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	n := 0
	ev := func(e settlement.PredictionEvent) settlement.PredictionEvent {
		n++
		e.ID, e.Time, e.Signature, e.Owner, e.Market, e.IsYes = strconv.Itoa(n), at.Add(time.Duration(n/2)*time.Second), signature("pm"+strconv.Itoa(n)), pm.AccountAddress, "M1", true
		return e
	}
	venue := &fakePredictions{events: []settlement.PredictionEvent{
		ev(settlement.PredictionEvent{Type: "order_created", IsBuy: true, Position: p1, Order: "O1", DepositUSD: "5000000"}),
		ev(settlement.PredictionEvent{Type: "order_filled", IsBuy: true, Position: p1, Order: "O1", Filled: "12.5", FilledMicro: "12500000", AvgPriceUSD: "370000", FeeUSD: "127810", Transfer: "9560"}),
		ev(settlement.PredictionEvent{Type: "order_closed", IsBuy: true, Position: p1, Order: "O1", Transfer: "9560"}),
		ev(settlement.PredictionEvent{Type: "order_created", Position: p1, Order: "O2"}),
		ev(settlement.PredictionEvent{Type: "order_filled", Position: p1, Order: "O2", Filled: "12.5", FilledMicro: "12500000", AvgPriceUSD: "250000", FeeUSD: "90260", NetUSD: "3192240"}),
		ev(settlement.PredictionEvent{Type: "order_created", IsBuy: true, Position: p2, Order: "O3", DepositUSD: "2000000"}),
		ev(settlement.PredictionEvent{Type: "order_failed", IsBuy: true, Position: p2, Order: "O3", Transfer: "2000000"}),
		ev(settlement.PredictionEvent{Type: "order_created", IsBuy: true, Position: p3, Order: "O4", DepositUSD: "1000000"}),
		ev(settlement.PredictionEvent{Type: "order_filled", IsBuy: true, Position: p3, Order: "O4", Filled: "4", FilledMicro: "4000000", AvgPriceUSD: "250000", FeeUSD: "0", Transfer: "0"}),
		ev(settlement.PredictionEvent{Type: "position_updated", Position: p3}),
		ev(settlement.PredictionEvent{Type: "payout_claimed", Position: p3, PayoutUSD: "4000000"}),
		ev(settlement.PredictionEvent{Type: "order_created", IsBuy: true, Position: p4, Order: "O5", DepositUSD: "3000000"}),
		ev(settlement.PredictionEvent{Type: "order_filled", IsBuy: true, Position: p4, Order: "O5", Filled: "10", FilledMicro: "10000000", AvgPriceUSD: "290000", FeeUSD: "0", Transfer: "100000"}),
		ev(settlement.PredictionEvent{Type: "position_lost", Position: p4}),
	}}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).
				WithPhoenix(&fakePhoenix{at: time.Now()}, testdb.ChainSolana).WithPredictions(venue)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	settle()
	_, err := d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").Where("venue_account_id = ?", pm.ID).Exec(ctx)
	require.NoError(t, err)
	settle()

	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	require.Equal(t, 12, rowCount(t, d, "prediction_event", "venue_account_id = ?", pm.ID), "every event that moves cash or contracts, once")
	require.Equal(t, 0, rowCount(t, d, "solana_position", "customer_id = ? and cost <> 0", pm.CustomerID), "every position's cost released")
	customer := pm.CustomerID
	require.Equal(t, "18301800", balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", vas["jupiter"].ID).String(),
		"the wallet's USDC: 20 less the deposits plus what came back")
	require.Equal(t, "18301800", balanceOf(t, d, ledger.AccountCustomerBalance, "customer_id = ?", customer).String())
	require.Equal(t, "0", balanceOf(t, d, ledger.AccountCustomerPosition, "customer_id = ?", customer).String())
	require.Equal(t, "0", balanceOf(t, d, ledger.AccountPositionHolding, "customer_id = ?", customer).String())
	var closed string
	require.NoError(t, d.Admin.NewSelect().Table("prediction_event").ColumnExpr("usdc_change || ' ' || cost_change || ' ' || pnl").
		Where("event_id = '3'").Scan(ctx, &closed))
	require.Equal(t, "0 0 0", closed, "the close after a fill books nothing; the fill returned the unspent deposit")

	fills, err := settlement.Fills(ctx, d.App, "jupiter_pm", pm.AccountAddress, 100)
	require.NoError(t, err)
	require.Len(t, fills, 4)
	require.Equal(t, settlement.VenueFillView{
		Venue: "jupiter_pm", Symbol: "M1:YES", Side: "sell", Size: "12.5", Price: "0.25", Fee: "0.09026", OrderID: "O2",
		TradeID: "jpm:5:" + pm.AccountAddress, FilledAt: fills[2].FilledAt,
	}, fills[2])
	require.Equal(t, "buy", fills[3].Side)
	testdb.LedgerBalanced(t, d)
}

// TestJupiterPMAPIReadsHistory checks the history reader pages through an owner's events and returns each new one once, oldest first.
func TestJupiterPMAPIReadsHistory(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "/prediction/v1/history", r.URL.Path)
		require.Equal(t, "secret", r.Header.Get("x-api-key"))
		require.Equal(t, "owner1", r.URL.Query().Get("ownerPubkey"))
		row := func(id int64, owner string, at time.Time) string {
			return `{"id":` + strconv.FormatInt(id, 10) + `,"eventType":"order_created","timestamp":` + strconv.FormatInt(at.Unix(), 10) +
				`,"ownerPubkey":"` + owner + `","positionPubkey":"P","isBuy":true,"depositAmountUsd":"5000000","signature":"s"}`
		}
		if r.URL.Query().Get("start") == "0" {
			_, _ = w.Write([]byte(`{"data":[` + row(9, "owner1", now) + `,` + row(8, "other", now) + `,` + row(7, "owner1", now.Add(-time.Minute)) + `],"pagination":{"hasNext":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[` + row(7, "owner1", now.Add(-time.Minute)) + `,` + row(6, "owner1", now.Add(-time.Hour)) + `],"pagination":{"hasNext":true}}`))
	}))
	defer srv.Close()

	got, err := settlement.JupiterPMAPI{Base: srv.URL + "/prediction/v1", Key: "secret"}.History(context.Background(), "owner1", now.Add(-10*time.Minute))
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "7", got[0].ID)
	require.Equal(t, "9", got[1].ID)
	require.Equal(t, "5000000", got[1].DepositUSD)
	require.EqualValues(t, 2, calls.Load(), "stops at the page reaching older events")
}

// TestPhoenixCollateralBooksOnceAndIsNotASwap settles a Phoenix deposit and withdrawal from racing replicas, twice
// and again from reset cursors, and expects each booked once as a venue_transfer between the Solana wallet and
// Phoenix holdings, with the wallet transactions that call Phoenix or Ember never read as swaps.
func TestPhoenixCollateralBooksOnceAndIsNotASwap(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	vas := solanaCustomer(t, d, assets, till, 20*usdc, "jupiter", "phoenix")
	jup, phx := vas["jupiter"], vas["phoenix"]
	var usdcAsset model.Asset
	require.NoError(t, d.Admin.NewSelect().Model(&usdcAsset).Where("id = ?", assets.USDCSolana).Scan(ctx))
	usdcMint, owner, canonical := *usdcAsset.ContractAddress, jup.AccountAddress, sol.NewWallet().PublicKey().String()
	at := time.Now().Add(-10 * time.Minute)
	chain := &fakeChain{balances: map[[2]string]*big.Int{}, at: at}
	chain.do(signature("fund"), nil, change(*till.Address, usdcMint, -20*usdc), change(owner, usdcMint, 20*usdc))
	chain.do(signature("deposit"), []string{solana.EmberProgram.String(), solana.PhoenixProgram.String()},
		change(owner, usdcMint, -15*usdc), change(owner, canonical, 1))
	chain.do(signature("withdraw"), []string{solana.PhoenixProgram.String(), solana.EmberProgram.String()},
		change(owner, usdcMint, 5*usdc), change(owner, canonical, -1))
	venue := &fakePhoenix{at: at, moves: []settlement.PhoenixCollateral{
		{Ref: signature("deposit") + ":0", Time: at.Add(2 * time.Second), Amount: 15_000_000},
		{Ref: "400:1:3", Time: at.Add(3 * time.Second), Amount: -5_000_000},
	}}
	settle := func() {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).
				WithPhoenix(venue, testdb.ChainSolana).WithSolana(chain, testdb.ChainSolana, worldPrograms, pmPrograms)
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	settle()
	settle()
	_, err := d.Admin.NewUpdate().Table("venue_settlement_cursor").Set("synced_to_ms = 0").
		Where("venue_account_id in (?, ?)", jup.ID, phx.ID).Exec(ctx)
	require.NoError(t, err)
	settle()

	var refs []string
	require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("external_ref").
		Where("kind = ?", ledger.KindVenueTransfer).Where("customer_id = ?", jup.CustomerID).Order("external_ref").Scan(ctx, &refs))
	require.Equal(t, []string{"400:1:3", signature("deposit") + ":0"}, refs)
	n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindPositionCost).Where("customer_id = ?", jup.CustomerID).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	trades, err := d.Admin.NewSelect().Table("solana_trade").Where("customer_id = ?", jup.CustomerID).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, trades)
	require.Equal(t, "12010000", balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", phx.ID).String(),
		"15 in, 5 out, and the fake's trades' 2.01 net")
	require.Equal(t, chain.balance(owner, usdcMint).String(), balanceOf(t, d, ledger.AccountVenueHolding, "venue_account_id = ?", jup.ID).String(),
		"the wallet holding matches the USDC on chain")
	require.Equal(t, "22010000", balanceOf(t, d, ledger.AccountCustomerBalance, "customer_id = ?", jup.CustomerID).String())
	stalled, err := settlement.Stalled(ctx, d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled)
	testdb.LedgerBalanced(t, d)
}

// TestPhoenixAPIReadsCollateralHistory pages Phoenix's collateral history the way its API serves it and keeps only
// the cross-margin trader's USDC deposits and withdrawals since the cursor, named by signature and event index.
func TestPhoenixAPIReadsCollateralHistory(t *testing.T) {
	require.Equal(t, 6, settlement.PhoenixCollateralDigits, "check against one real deposit before changing")
	since := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/trader/AUTH/collateral-history-v2", r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		event := func(slot, eventIndex, sub int, asset int64, category string, amount int64, sig, ts string) map[string]any {
			e := map[string]any{
				"slot": slot, "slotIndex": 1, "eventIndex": eventIndex, "traderPdaIndex": 0, "traderSubaccountIndex": sub,
				"assetIndex": asset, "symbol": "USDC", "category": category, "amount": amount, "balanceAfter": 0, "excess": 0, "timestamp": ts,
			}
			if sig != "" {
				e["signature"] = sig
			}
			return e
		}
		page := map[string]any{"hasMore": false}
		if r.URL.Query().Get("nextCursor") == "" {
			page = map[string]any{"hasMore": true, "nextCursor": "older+/=", "data": []any{
				event(9, 0, 0, 4294967295, "withdrawal", -5_000_000, "sigW", "2026-11-09T20:00:03Z"),
				event(8, 2, 0, 4294967295, "transfer", 1_000_000, "sigT", "2026-11-09T20:00:02Z"),
				event(8, 1, 0, 4294901760, "deposit", 1_000_000_000, "sigS", "2026-11-09T20:00:02Z"),
				event(8, 0, 1, 4294967295, "deposit", 1_000_000, "sigI", "2026-11-09T20:00:02Z"),
			}}
		} else {
			page["data"] = []any{
				event(7, 3, 0, 4294967295, "deposit", 15_000_000, "", "2026-11-09T20:00:01Z"),
				event(6, 0, 0, 4294967295, "deposit", 99_000_000, "sigOld", "2026-11-08T20:00:00Z"),
			}
		}
		require.NoError(t, json.NewEncoder(w).Encode(page))
	}))
	defer srv.Close()

	got, err := settlement.PhoenixAPI{Base: srv.URL, HTTP: srv.Client()}.Collateral(context.Background(), "AUTH", since)
	require.NoError(t, err)
	require.Equal(t, []string{"limit=100&pdaIndex=0", "limit=100&nextCursor=older%2B%2F%3D&pdaIndex=0"}, queries)
	require.Equal(t, []settlement.PhoenixCollateral{
		{Ref: "sigW:0", Time: time.Date(2026, 11, 9, 20, 0, 3, 0, time.UTC), Amount: -5_000_000},
		{Ref: "7:1:3", Time: time.Date(2026, 11, 9, 20, 0, 1, 0, time.UTC), Amount: 15_000_000},
	}, got)
}

// TestPhoenixPagingCapKeepsTheCursor serves a trade history longer than the paging cap, then a shorter one, and
// expects the first round to book nothing and keep the cursor, and the next round to book every trade, oldest included.
func TestPhoenixPagingCapKeepsTheCursor(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := solanaTill(t, d, assets)
	va := solanaCustomer(t, d, assets, till, 20*usdc, "phoenix")["phoenix"]
	base := va.CreatedAt.Add(10 * time.Second)
	var endless atomic.Bool
	endless.Store(true)
	var tradePages atomic.Int32
	trade := func(id string, at time.Time) map[string]any {
		return map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "fees": "0", "fillId": id, "realizedPnl": "1"}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := map[string]any{"hasMore": false, "data": []any{}, "events": []any{}}
		if strings.HasSuffix(r.URL.Path, "/trades-history") {
			n := tradePages.Add(1)
			if endless.Load() {
				page = map[string]any{"hasMore": true, "nextCursor": strconv.Itoa(int(n)), "data": []any{trade("e"+strconv.Itoa(int(n)), base.Add(-time.Duration(n)*time.Millisecond))}}
			} else {
				page["data"] = []any{trade("newest", base.Add(time.Second)), trade("oldest", base.Add(-2*time.Second))}
			}
		}
		require.NoError(t, json.NewEncoder(w).Encode(page))
	}))
	defer srv.Close()
	api := settlement.PhoenixAPI{Base: srv.URL, HTTP: srv.Client()}

	trades, err := api.Trades(ctx, va.AccountAddress, va.CreatedAt)
	require.ErrorContains(t, err, "longer than 1000 pages")
	require.Nil(t, trades, "a capped read returns no partial history")
	require.EqualValues(t, 1000, tradePages.Load())

	w := settlement.New(d.App.DB, &fakeVenue{}, testdb.ChainHyperCore, zap.NewNop()).WithPhoenix(api, testdb.ChainSolana)
	_, err = w.RunOnce(ctx)
	require.NoError(t, err)
	booked := func() []string {
		var refs []string
		require.NoError(t, d.Admin.NewSelect().Table("ledger_transaction").Column("external_ref").
			Where("external_ref LIKE 'phx:trade:%'").OrderExpr("external_ref").Scan(ctx, &refs))
		return refs
	}
	require.Empty(t, booked(), "a capped round books nothing")
	var cursors []int64
	require.NoError(t, d.Admin.NewSelect().Table("venue_settlement_cursor").Column("synced_to_ms").
		Where("venue_account_id = ?", va.ID).Where("stream = ?", settlement.StreamPhoenixTrades).Scan(ctx, &cursors))
	for _, c := range cursors {
		require.Equal(t, va.CreatedAt.UnixMilli(), c, "a capped round leaves the cursor where it was")
	}

	endless.Store(false)
	_, err = w.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"phx:trade:newest:" + va.AccountAddress, "phx:trade:oldest:" + va.AccountAddress}, booked())
	testdb.LedgerBalanced(t, d)
}

// liquidatedVenue serves a fill Hyperliquid made to liquidate the account, split over two fills, and a fill the account took against another account's liquidation.
type liquidatedVenue struct {
	builderVenue
}

// Fills returns two fills closing the account's short by liquidation and one fill made by someone else's liquidation.
func (f *liquidatedVenue) Fills(_ context.Context, account string, start, _ time.Time) ([]hyperliquid.Fill, error) {
	own := &hyperliquid.FillLiquidation{LiquidatedUser: strings.ToUpper(account[:2]) + account[2:], MarkPx: "2", Method: "market"}
	other := &hyperliquid.FillLiquidation{LiquidatedUser: "0x00000000000000000000000000000000000000ff", MarkPx: "50", Method: "market"}
	return since(start, []hyperliquid.Fill{
		{Tid: 21, Time: f.at + 1000, Coin: "ETH", Sz: "1", Px: "2", StartPosition: "-1.5", ClosedPnl: "-1", Fee: "0", FeeToken: "USDC", Liquidation: own},
		{Tid: 22, Time: f.at + 1000, Coin: "ETH", Sz: "0.5", Px: "2.5", StartPosition: "-0.5", ClosedPnl: "-0.5", Fee: "0", FeeToken: "USDC", Liquidation: own},
		{Tid: 23, Time: f.at + 2000, Coin: "BTC", Sz: "1", Px: "50", StartPosition: "0", ClosedPnl: "0", Fee: "0.01", FeeToken: "USDC", Liquidation: other},
	}, func(x hyperliquid.Fill) int64 { return x.Time }), nil
}

// TestLiquidationFillsRecordedOnce checks that racing settlements record each liquidation of the account once, and none for another account's.
func TestLiquidationFillsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	till := seededTill(t, d, assets)
	va, _ := funded(t, d, assets, till, 1, 20*usdc)
	venue := &liquidatedVenue{builderVenue{fakeVenue{at: time.Now().UnixMilli()}}}
	for range 2 {
		var wg sync.WaitGroup
		for range 3 {
			w := settlement.New(d.App.DB, venue, testdb.ChainHyperCore, zap.NewNop())
			wg.Go(func() {
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			})
		}
		wg.Wait()
	}

	require.Equal(t, 3, rowCount(t, d, "venue_fill", ""))
	var got []string
	require.NoError(t, d.Admin.NewSelect().Table("venue_liquidation").ColumnExpr("external_ref || ' ' || side || ' ' || size || ' ' || notional").
		Where("venue_account_id = ?", va.ID).OrderExpr("external_ref").Scan(ctx, &got))
	require.Equal(t, []string{
		"hl:fill:21:" + va.AccountAddress + " short 1 2000000",
		"hl:fill:22:" + va.AccountAddress + " short 0.5 1250000",
	}, got)
	testdb.LedgerBalanced(t, d)
}

// TestPhoenixAPIReadsLiquidationsAndPositions checks that Phoenix liquidations of the trader and open long and short positions are read.
func TestPhoenixAPIReadsLiquidationsAndPositions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/trader/AUTH/trades-history":
			trade := func(id, instruction, liquidity, before, delta string) map[string]any {
				return map[string]any{
					"fillId": id, "timestamp": "2026-11-09T20:00:00Z", "marketSymbol": "SOL", "baseLotsBefore": before,
					"baseLotsDelta": delta, "price": "100", "realizedPnl": "-1", "fees": "0", "instructionType": instruction, "liquidity": liquidity,
				}
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"hasMore": false, "data": []any{
				trade("liq", "LiquidateViaMarketOrder", "taker", "2", "-2"),
				trade("maker", "LiquidateViaMarketOrder", "maker", "-1", "1"),
				trade("plain", "PlaceMarketOrder", "taker", "0", "1"),
			}}))
		case "/v1/trader/state/AUTH":
			value := func(ui string) map[string]any { return map[string]any{"positionValue": map[string]any{"ui": ui}} }
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"slot": 1, "snapshot": map[string]any{"subaccounts": []any{
				map[string]any{"subaccountIndex": 0, "collateral": "10", "margin": map[string]any{"positions": map[string]any{"SOL": value("12.5")}}},
				map[string]any{"subaccountIndex": 1, "collateral": "5", "margin": map[string]any{"positions": map[string]any{"BTC": value("-3.25")}}},
				map[string]any{"subaccountIndex": 2, "collateral": "0", "margin": map[string]any{"positions": map[string]any{}}},
			}}}))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	api := settlement.PhoenixAPI{Base: srv.URL, HTTP: srv.Client()}

	trades, err := api.Trades(context.Background(), "AUTH", time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, trades, 3)
	require.Equal(t, []string{"long", "", ""}, []string{trades[0].Liquidated, trades[1].Liquidated, trades[2].Liquidated})
	positions, err := api.Positions(context.Background(), "AUTH")
	require.NoError(t, err)
	got := map[string]string{}
	for _, p := range positions {
		got[p.Symbol] = p.Value.String()
	}
	require.Equal(t, map[string]string{"SOL": "12.5", "BTC": "-3.25"}, got)
}
