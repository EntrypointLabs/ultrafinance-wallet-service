// Runs reconciliation against a real database as uf_reconciler: a funded till whose chain balance matches is
// recorded ok, one that does not is recorded as a mismatch, paused and reported to staff, a wallet with a
// movement in flight is skipped, a chain's own reader wins over its family's, replicas running at once give one
// run, a bad scope is refused, the builder wallet's unclaimed fees count as part of its balance, and a Solana
// wallet shared by two venues is compared once, with its tokens at cost, and a Phoenix holding whose funding
// settlement booked matches Phoenix's settled collateral.

package reconcile_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// fixedReader answers every read with the same amount at block 7.
type fixedReader struct {
	amount model.Amount
}

// Read returns the fixed amount.
func (f fixedReader) Read(context.Context, reconcile.Holding) (reconcile.Reading, error) {
	return reconcile.Reading{Amount: f.amount, Block: 7}, nil
}

// gateReader signals when a run is reading and holds every read until released, so concurrent runs overlap.
type gateReader struct {
	entered chan struct{}
	release chan struct{}
}

// Read signals entry, waits for release and returns the ledger-matching amount for the funded tills.
func (g *gateReader) Read(context.Context, reconcile.Holding) (reconcile.Reading, error) {
	g.entered <- struct{}{}
	<-g.release
	return reconcile.Reading{Amount: model.NewAmount(1_000_000), Block: 7}, nil
}

// recordingAlerter keeps every alert it was sent.
type recordingAlerter struct {
	alerts []reconcile.Alert
}

// Mismatch keeps the alert.
func (r *recordingAlerter) Mismatch(_ context.Context, a reconcile.Alert) error {
	r.alerts = append(r.alerts, a)
	return nil
}

// fundedTill inserts an active Base till and posts an equity contribution of amount into it, returning the till.
func fundedTill(t *testing.T, d testdb.DB, assets testdb.Assets, amount int64) model.PlatformWallet {
	t.Helper()
	ctx := context.Background()
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainBase, Custody: "privy", Label: "base till",
		Address: ledger.Ptr("0x" + uuid.NewString()[:8] + "00000000000000000000000000000000"), PrivyWalletID: ledger.Ptr(uuid.NewString()),
		Status: "active",
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCBase, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID), ReasonCode: "seed",
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
	return till
}

// TestReconcile checks matching, mismatching and busy wallets end to end.
func TestReconcile(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	recon := d.Reconciler.DB
	till := fundedTill(t, d, assets, 100_000_000)
	scope := reconcile.Scope{Kind: reconcile.ScopeWallet, Ref: till.ID.String()}

	t.Run("matching balance is ok", func(t *testing.T) {
		alerts := &recordingAlerter{}
		r := reconcile.New(recon, d.Platform, map[string]reconcile.BalanceReader{reconcile.FamilyEVM: fixedReader{model.NewAmount(100_000_000)}}, alerts, zaptest.NewLogger(t))
		run, err := r.Run(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, reconcile.RunBalanced, run.Status)
		require.NotNil(t, run.FinishedAt)
		var results []model.ReconciliationResult
		require.NoError(t, d.Admin.NewSelect().Model(&results).Where("reconciliation_run_id = ?", run.ID).Scan(ctx))
		require.Len(t, results, 1)
		require.Equal(t, reconcile.ResultOK, results[0].Status)
		require.Equal(t, int64(7), results[0].BlockNumber)
		require.Empty(t, alerts.alerts)
	})

	t.Run("mismatch pauses the wallet and alerts staff", func(t *testing.T) {
		alerts := &recordingAlerter{}
		r := reconcile.New(recon, d.Platform, map[string]reconcile.BalanceReader{reconcile.FamilyEVM: fixedReader{model.NewAmount(90_000_000)}}, alerts, zaptest.NewLogger(t))
		ok, err := r.CheckWallet(ctx, till.ID)
		require.NoError(t, err)
		require.False(t, ok)
		require.Len(t, alerts.alerts, 1)
		require.True(t, alerts.alerts[0].Paused)
		var result model.ReconciliationResult
		require.NoError(t, d.Admin.NewSelect().Model(&result).ColumnExpr("reconciliation_result.*").Where("id = ?", alerts.alerts[0].ResultID).Scan(ctx))
		require.Equal(t, reconcile.ResultMismatch, result.Status)
		require.Equal(t, "-10000000", result.Difference.String())
		var wallet model.PlatformWallet
		require.NoError(t, d.Admin.NewSelect().Model(&wallet).Where("id = ?", till.ID).Scan(ctx))
		require.Equal(t, "paused", wallet.Status)
		require.NotNil(t, wallet.PausedReason)
	})

	t.Run("a wallet with a movement in flight is skipped", func(t *testing.T) {
		other := fundedTill(t, d, assets, 5_000_000)
		mv := model.Movement{
			Kind: "till_to_reserve", AssetID: assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromPlatformWalletID: &other.ID, ToPlatformWalletID: &till.ID, IdempotencyKey: uuid.NewString(),
		}
		_, err := d.Admin.NewInsert().Model(&mv).Exec(ctx)
		require.NoError(t, err)
		alerts := &recordingAlerter{}
		r := reconcile.New(recon, d.Platform, map[string]reconcile.BalanceReader{reconcile.FamilyEVM: fixedReader{model.NewAmount(1)}}, alerts, zaptest.NewLogger(t))
		run, err := r.Run(ctx, reconcile.Scope{Kind: reconcile.ScopeWallet, Ref: other.ID.String()})
		require.NoError(t, err)
		require.Equal(t, reconcile.RunFailed, run.Status)
		count, err := d.Admin.NewSelect().Model((*model.ReconciliationResult)(nil)).Where("reconciliation_run_id = ?", run.ID).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, count)
		require.Empty(t, alerts.alerts)
	})

	t.Run("replicas running at once reconcile once", func(t *testing.T) {
		const replicas = 4
		fundedTill(t, d, assets, 1_000_000)
		reader := &gateReader{entered: make(chan struct{}, replicas), release: make(chan struct{})}
		results := make(chan error, replicas)
		for range replicas {
			go func() {
				r := reconcile.New(recon, d.Platform, map[string]reconcile.BalanceReader{reconcile.FamilyEVM: reader}, &recordingAlerter{}, zaptest.NewLogger(t))
				_, err := r.Run(ctx, reconcile.Scope{Kind: reconcile.ScopeAll})
				results <- err
			}()
		}
		<-reader.entered
		for range replicas - 1 {
			require.ErrorIs(t, <-results, reconcile.ErrRunInProgress)
		}
		close(reader.release)
		require.NoError(t, <-results)
		runs, err := d.Admin.NewSelect().Model((*model.ReconciliationRun)(nil)).Where("scope = 'all'").Count(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), runs)
	})

	t.Run("a reader for the holding's own chain is used before the family reader", func(t *testing.T) {
		own := fundedTill(t, d, assets, 2_000_000)
		readers := map[string]reconcile.BalanceReader{
			reconcile.FamilyEVM: fixedReader{model.NewAmount(1)},
			testdb.ChainBase:    fixedReader{model.NewAmount(2_000_000)},
		}
		r := reconcile.New(recon, d.Platform, readers, &recordingAlerter{}, zaptest.NewLogger(t))
		ok, err := r.CheckWallet(ctx, own.ID)
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("a run asked for again with the same key is returned, not repeated", func(t *testing.T) {
		r := reconcile.New(recon, d.Platform, map[string]reconcile.BalanceReader{reconcile.FamilyEVM: fixedReader{model.NewAmount(100_000_000)}}, &recordingAlerter{}, zaptest.NewLogger(t))
		keyed := reconcile.Scope{Kind: scope.Kind, Ref: scope.Ref, Key: uuid.NewString()}
		first, err := r.Run(ctx, keyed)
		require.NoError(t, err)
		again, err := r.Run(ctx, keyed)
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID)
		_, err = r.Run(ctx, reconcile.Scope{Kind: reconcile.ScopeAll, Key: keyed.Key})
		require.ErrorIs(t, err, store.ErrConflict)
		runs, err := d.Admin.NewSelect().Model((*model.ReconciliationRun)(nil)).Where("idempotency_key = ?", keyed.Key).Count(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), runs)
	})

	t.Run("bad scope is refused", func(t *testing.T) {
		r := reconcile.New(recon, d.Platform, nil, &recordingAlerter{}, zaptest.NewLogger(t))
		_, err := r.Run(ctx, reconcile.Scope{Kind: reconcile.ScopeWallet})
		require.ErrorIs(t, err, reconcile.ErrBadScope)
	})

	testdb.LedgerBalanced(t, d)
}

// fakeCore answers every HyperCore account with 10 USDC withdrawable and 2.5 USDC of unclaimed rewards.
type fakeCore struct{}

// Balances returns 10 USDC withdrawable.
func (fakeCore) Balances(context.Context, string) (venue.AccountState, error) {
	return venue.AccountState{Withdrawable: "10", Time: time.UnixMilli(5)}, nil
}

// UnclaimedRewards returns 2.5 USDC.
func (fakeCore) UnclaimedRewards(context.Context, string) (string, error) {
	return "2.5", nil
}

// TestHyperCoreReaderAddsBuilderRewards checks only the builder wallet's reading includes its unclaimed fees.
func TestHyperCoreReaderAddsBuilderRewards(t *testing.T) {
	ctx := context.Background()
	r := reconcile.HyperCoreReader{Venue: fakeCore{}, Rewards: fakeCore{}}
	addr := "0x00000000000000000000000000000000000000b1"
	read := func(role *string) string {
		got, err := r.Read(ctx, reconcile.Holding{Address: &addr, WalletRole: role, Asset: model.Asset{Decimals: 6}})
		require.NoError(t, err)
		require.EqualValues(t, 5, got.Block)
		return got.Amount.String()
	}
	builder, till := "builder", "till"
	require.Equal(t, "12500000", read(&builder))
	require.Equal(t, "10000000", read(&till))
	require.Equal(t, "10000000", read(nil))
}

// tokenChain is a Solana chain kept in memory: token balances by token account.
type tokenChain struct {
	balances map[string]*big.Int
}

// TokenBalance returns a token account's balance, zero when it does not exist.
func (c tokenChain) TokenBalance(_ context.Context, account string) (*big.Int, uint64, error) {
	if b, ok := c.balances[account]; ok {
		return new(big.Int).Set(b), 5, nil
	}
	return new(big.Int), 5, nil
}

// set puts amount of a mint in the owner's associated token account under a token program.
func (c tokenChain) set(t *testing.T, owner, mint string, program sol.PublicKey, amount int64) {
	t.Helper()
	ata, err := solana.FindATA(owner, mint, program.String())
	require.NoError(t, err)
	c.balances[ata] = big.NewInt(amount)
}

// post posts a two-entry ledger transaction for the customer and fails the test if the ledger refuses it.
func post(t *testing.T, d testdb.DB, va model.VenueAccount, kind string, debit, credit model.LedgerAccount, amount int64) {
	t.Helper()
	_, err := ledger.Post(context.Background(), d.App, ledger.PostRequest{
		Kind: kind, AppID: &va.AppID, CustomerID: &va.CustomerID, IdempotencyKey: ledger.Key(kind, va.ID, debit.ID), ExternalRef: ledger.Key("test", kind, debit.ID),
		Entries: []ledger.Entry{
			{AccountID: debit.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: credit.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// solanaCustomer is a customer with venue accounts on one Solana wallet, funded with USDC from a Solana till.
type solanaCustomer struct {
	app      model.App
	customer model.Customer
	address  string
	vas      map[string]model.VenueAccount
	balance  model.LedgerAccount
	wallet   model.LedgerAccount
	usdc     model.Asset
}

// newSolanaCustomer opens venue accounts for a customer's one Solana wallet and funds the wallet with amount USDC from a till.
func newSolanaCustomer(t *testing.T, d testdb.DB, assets testdb.Assets, amount int64, venues ...string) solanaCustomer {
	t.Helper()
	ctx := context.Background()
	c := solanaCustomer{app: testdb.App(t, d.Admin), address: sol.NewWallet().PublicKey().String(), vas: map[string]model.VenueAccount{}}
	c.customer = testdb.Customer(t, d.Admin, c.app)
	for _, v := range venues {
		va := model.VenueAccount{AppID: c.app.AppID, CustomerID: c.customer.ID, Venue: v, AccountAddress: c.address}
		_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
		require.NoError(t, err)
		c.vas[v] = va
	}
	tillAddress := sol.NewWallet().PublicKey().String()
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainSolana, Custody: "privy", Label: "solana till", Address: &tillAddress,
		PrivyWalletID: ledger.Ptr(uuid.NewString()), Status: "active",
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	tillHolding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCSolana, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID),
		Entries: []ledger.Entry{
			{AccountID: tillHolding.ID, Direction: ledger.Debit, Amount: model.NewAmount(100_000_000)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(100_000_000)},
		},
	})
	require.NoError(t, err)
	treasury := testdb.FundTreasury(t, d, c.app, assets.USDCSolana, model.NewAmount(amount))
	c.balance, err = ledger.EnsureAccount(ctx, d.App, c.key(ledger.AccountCustomerBalance))
	require.NoError(t, err)
	c.wallet, err = ledger.SolanaWalletHolding(ctx, d.App, c.app.AppID, c.customer.ID, assets.USDCSolana)
	require.NoError(t, err)
	jup := c.vas[ledger.SolanaWalletVenue]
	post(t, d, jup, ledger.KindAllocate, treasury, c.balance, amount)
	post(t, d, jup, ledger.KindFundCustomer, c.wallet, tillHolding, amount)
	require.NoError(t, d.Admin.NewSelect().Model(&c.usdc).Where("id = ?", assets.USDCSolana).Scan(ctx))
	return c
}

// key names one of the customer's own USDC ledger accounts.
func (c solanaCustomer) key(kind string) ledger.AccountKey {
	return ledger.AccountKey{Kind: kind, Unit: "USDC", AppID: &c.app.AppID, CustomerID: &c.customer.ID}
}

// TestSolanaWalletWithTwoVenues trades on World and deposits Phoenix collateral, and expects the wallet plus tokens at cost to balance and a missing token to mismatch.
func TestSolanaWalletWithTwoVenues(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	c := newSolanaCustomer(t, d, assets, 10_000_000, "jupiter", "phoenix", "world")
	app, customer, address, vas, balance, wallet := c.app, c.customer, c.address, c.vas, c.balance, c.wallet
	owned, err := ledger.EnsureAccount(ctx, d.App, c.key(ledger.AccountCustomerPosition))
	require.NoError(t, err)
	located, err := ledger.EnsureAccount(ctx, d.App, c.key(ledger.AccountPositionHolding))
	require.NoError(t, err)
	post(t, d, vas["world"], ledger.KindPositionCost, balance, owned, 4_000_000)
	post(t, d, vas["world"], ledger.KindPositionCost, located, wallet, 4_000_000)
	yes := sol.NewWallet().PublicKey().String()
	_, err = d.Admin.ExecContext(ctx, "insert into solana_position (app_id, customer_id, mint, quantity, cost) values (?, ?, ?, 8000000, 4000000)", app.AppID, customer.ID, yes)
	require.NoError(t, err)
	_, err = ledger.PostVenueCollateral(ctx, d.App, ledger.VenueCollateral{Venue: vas["phoenix"], AssetID: assets.USDCSolana, Amount: model.NewAmount(2_000_000), Ref: "phx-deposit"})
	require.NoError(t, err)

	chain := tokenChain{balances: map[string]*big.Int{}}
	chain.set(t, address, *c.usdc.ContractAddress, sol.TokenProgramID, 4_000_000)
	chain.set(t, address, yes, sol.Token2022ProgramID, 8_000_000)
	phoenix := newFakePhoenix(t, "2")
	alerts := &recordingAlerter{}
	r := reconcile.New(d.Reconciler.DB, d.Platform, map[string]reconcile.BalanceReader{
		reconcile.FamilySolana:    reconcile.SolanaReader{Chain: chain, FindATA: solana.FindATA},
		provisioning.VenuePhoenix: reconcile.PhoenixReader{Venue: phoenix.api()},
	}, alerts, zaptest.NewLogger(t)).WithLimits(0, 0, 0)
	scope := reconcile.Scope{Kind: reconcile.ScopeApp, Ref: fmt.Sprint(app.AppID)}

	run, err := r.Run(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, reconcile.RunBalanced, run.Status)
	var results []model.ReconciliationResult
	require.NoError(t, d.Admin.NewSelect().Model(&results).Where("reconciliation_run_id = ?", run.ID).Where("ledger_account_id = ?", wallet.ID).Scan(ctx))
	require.Len(t, results, 1, "the wallet's one holding is compared with the wallet once, World's not at all")
	count, err := d.Admin.NewSelect().Model((*model.ReconciliationResult)(nil)).Where("reconciliation_run_id = ?", run.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, count, "the wallet and Phoenix's own holding")
	require.Equal(t, "8000000", results[0].LedgerBalance.String(), "4 USDC and 4 in tokens at cost")
	require.Equal(t, "8000000", results[0].OnchainBalance.String())

	chain.set(t, address, yes, sol.Token2022ProgramID, 6_000_000)
	run, err = r.Run(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, reconcile.RunMismatch, run.Status)
	require.Len(t, alerts.alerts, 1)
	require.Equal(t, "7000000", alerts.alerts[0].Onchain.String(), "three quarters of the tokens are three quarters of their cost")
	testdb.LedgerBalanced(t, d)
}

// fakePhoenix serves Phoenix's trader state (collateral per subaccount, cross margin first), funding, trade and collateral history for every account, from memory.
type fakePhoenix struct {
	srv        *httptest.Server
	mu         sync.Mutex
	collateral []string
	funding    []fakeFunding
	trades     []time.Time
	deposits   []time.Time
	fail       bool
}

// fakeFunding is one funding payment the fake Phoenix settled: when, and how much in decimal USDC, signed.
type fakeFunding struct {
	at      time.Time
	payment string
}

// newFakePhoenix starts a fake Phoenix API whose trader holds the given collateral per subaccount.
func newFakePhoenix(t *testing.T, collateral ...string) *fakePhoenix {
	t.Helper()
	f := &fakePhoenix{collateral: collateral}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// api returns a Phoenix API client over the fake.
func (f *fakePhoenix) api() settlement.PhoenixAPI {
	return settlement.PhoenixAPI{Base: f.srv.URL, HTTP: f.srv.Client()}
}

// set changes what the fake serves under its lock.
func (f *fakePhoenix) set(change func(f *fakePhoenix)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// serve answers one request the way Phoenix's API does, or with a 500 while fail is set.
func (f *fakePhoenix) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var reply any
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, "/v1/trader/state/"):
		subs := []map[string]any{}
		for i, c := range f.collateral {
			subs = append(subs, map[string]any{"subaccountIndex": i, "collateral": c})
		}
		reply = map[string]any{"slot": 77, "snapshot": map[string]any{"subaccounts": subs}}
	case strings.HasSuffix(path, "/funding-history"):
		events := []map[string]any{}
		for _, p := range f.funding {
			events = append(events, map[string]any{"timestamp": p.at.Format(time.RFC3339Nano), "fundingPayment": p.payment, "symbol": "SOL", "subaccountIndex": 0})
		}
		reply = map[string]any{"events": events, "hasMore": false}
	case strings.HasSuffix(path, "/trades-history"):
		data := []map[string]any{}
		for i, at := range f.trades {
			data = append(data, map[string]any{"timestamp": at.Format(time.RFC3339Nano), "fees": "0", "fillId": fmt.Sprint("fill-", i), "realizedPnl": "0"})
		}
		reply = map[string]any{"data": data, "hasMore": false}
	case strings.HasSuffix(path, "/collateral-history-v2"):
		data := []map[string]any{}
		for i, at := range f.deposits {
			data = append(data, map[string]any{
				"slot": i, "slotIndex": 0, "eventIndex": 0, "traderSubaccountIndex": 0, "assetIndex": 4294967295,
				"category": "deposit", "amount": 1_000_000, "signature": fmt.Sprint("sig-", i), "timestamp": at.Format(time.RFC3339Nano),
			})
		}
		reply = map[string]any{"data": data, "hasMore": false}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// TestPhoenixCollateral compares a customer's Phoenix holding with Phoenix's API: once settlement has booked the
// funding Phoenix settled, the collateral over every subaccount balances as it is, and a funding payment the ledger
// dropped mismatches. An API error, and funding or a deposit Phoenix shows but the ledger has not booked yet, are
// skipped and recorded, not mismatched.
func TestPhoenixCollateral(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	c := newSolanaCustomer(t, d, assets, 10_000_000, "jupiter", "phoenix")
	phx := c.vas["phoenix"]
	_, err := ledger.PostVenueCollateral(ctx, d.App, ledger.VenueCollateral{Venue: phx, AssetID: assets.USDCSolana, Amount: model.NewAmount(5_000_000), Ref: "phx-deposit"})
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCSolana, AppID: &c.app.AppID, VenueAccountID: &phx.ID})
	require.NoError(t, err)
	booked := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	for _, stream := range []string{settlement.StreamPhoenixTrades, settlement.StreamPhoenixCollateral, settlement.StreamPhoenixFunding} {
		cur := model.VenueSettlementCursor{AppID: c.app.AppID, VenueAccountID: phx.ID, Stream: stream, SyncedToMS: booked.UnixMilli()}
		_, err := d.Admin.NewInsert().Model(&cur).Exec(ctx)
		require.NoError(t, err)
	}

	chain := tokenChain{balances: map[string]*big.Int{}}
	chain.set(t, c.address, *c.usdc.ContractAddress, sol.TokenProgramID, 5_000_000)
	phoenix := newFakePhoenix(t, "4.5", "0.4")
	phoenix.set(func(f *fakePhoenix) {
		f.funding = []fakeFunding{{booked.Add(time.Second), "-0.07"}, {booked.Add(2 * time.Second), "-0.03"}}
		f.trades = []time.Time{booked.Add(-time.Minute)}
	})
	api := phoenix.api()
	alerts := &recordingAlerter{}
	r := reconcile.New(d.Reconciler.DB, d.Platform, map[string]reconcile.BalanceReader{
		reconcile.FamilySolana:    reconcile.SolanaReader{Chain: chain, FindATA: solana.FindATA},
		provisioning.VenuePhoenix: reconcile.PhoenixReader{Venue: api},
	}, alerts, zaptest.NewLogger(t)).WithLimits(1, time.Second, 0)
	scope := reconcile.Scope{Kind: reconcile.ScopeApp, Ref: fmt.Sprint(c.app.AppID)}
	result := func(run model.ReconciliationRun) []model.ReconciliationResult {
		var rows []model.ReconciliationResult
		require.NoError(t, d.Admin.NewSelect().Model(&rows).ColumnExpr("reconciliation_result.*").
			Where("reconciliation_run_id = ?", run.ID).Where("ledger_account_id = ?", holding.ID).Scan(ctx))
		return rows
	}
	skip := func(run model.ReconciliationRun) string {
		var skips []model.ReconciliationSkip
		require.NoError(t, d.Admin.NewSelect().Model(&skips).Where("reconciliation_run_id = ?", run.ID).Scan(ctx))
		require.Len(t, skips, 1)
		require.Equal(t, holding.ID, skips[0].LedgerAccountID)
		return skips[0].Reason
	}
	skipped := func(t *testing.T, reason string) {
		t.Helper()
		run, err := r.Run(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, reconcile.RunFailed, run.Status)
		require.Empty(t, result(run))
		require.Contains(t, skip(run), reason)
		require.Empty(t, alerts.alerts)
	}

	t.Run("collateral balances once settlement books the funding", func(t *testing.T) {
		_, err := settlement.New(d.App.DB, nil, testdb.ChainHyperCore, zaptest.NewLogger(t)).WithPhoenix(api, testdb.ChainSolana).RunOnce(ctx)
		require.NoError(t, err)
		run, err := r.Run(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, reconcile.RunBalanced, run.Status)
		rows := result(run)
		require.Len(t, rows, 1)
		require.Equal(t, reconcile.ResultOK, rows[0].Status)
		require.Equal(t, "4900000", rows[0].OnchainBalance.String(), "4.5 + 0.4 collateral, which holds the -0.1 of funding")
		require.Equal(t, "4900000", rows[0].LedgerBalance.String(), "5 deposited less the -0.1 of funding settlement booked")
		require.EqualValues(t, 77, rows[0].BlockNumber)
		require.Empty(t, alerts.alerts)
	})

	t.Run("a funding payment the ledger dropped is a mismatch", func(t *testing.T) {
		phoenix.set(func(f *fakePhoenix) {
			f.funding = append(f.funding, fakeFunding{booked.Add(-time.Minute), "-0.5"})
			f.collateral = []string{"4", "0.4"}
		})
		run, err := r.Run(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, reconcile.RunMismatch, run.Status)
		rows := result(run)
		require.Len(t, rows, 1)
		require.Equal(t, reconcile.ResultMismatch, rows[0].Status)
		require.Equal(t, "-500000", rows[0].Difference.String())
		require.Len(t, alerts.alerts, 1)
		require.False(t, alerts.alerts[0].Paused, "a customer's venue account has no pause of its own")
		alerts.alerts = nil
		phoenix.set(func(f *fakePhoenix) {
			f.funding = f.funding[:2]
			f.collateral = []string{"4.5", "0.4"}
		})
	})

	t.Run("an API error skips the customer and is recorded", func(t *testing.T) {
		phoenix.set(func(f *fakePhoenix) { f.fail = true })
		skipped(t, "status 500")
		phoenix.set(func(f *fakePhoenix) { f.fail = false })
	})

	t.Run("funding Phoenix settled but the ledger has not booked is in flight", func(t *testing.T) {
		phoenix.set(func(f *fakePhoenix) {
			f.collateral = []string{"4.4", "0.4"}
			f.funding = append(f.funding, fakeFunding{booked.Add(time.Minute), "-0.1"})
		})
		skipped(t, "phoenix_funding events the ledger has not booked")
		phoenix.set(func(f *fakePhoenix) {
			f.collateral = []string{"4.5", "0.4"}
			f.funding = f.funding[:2]
		})
	})

	t.Run("a deposit Phoenix shows but the ledger has not booked is in flight", func(t *testing.T) {
		phoenix.set(func(f *fakePhoenix) {
			f.collateral = []string{"5.5", "0.4"}
			f.deposits = append(f.deposits, booked.Add(time.Minute))
		})
		skipped(t, "phoenix_collateral events the ledger has not booked")
	})
	testdb.LedgerBalanced(t, d)
}
