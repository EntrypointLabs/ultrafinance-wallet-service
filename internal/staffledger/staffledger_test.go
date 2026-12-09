// Runs the staff ledger operations from several replicas at once against a real database: each posts and audits once,
// a claim and a return of one transfer never both happen, and a return that cannot be posted waits without blocking
// the others. The business statement routes show only the calling app's balances, transactions and entries.

package staffledger_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/staffledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

// replicas is how many copies of each request run at once.
const replicas = 4

// together runs fn from replicas goroutines at once and returns every id they got back.
func together(t *testing.T, fn func() (uuid.UUID, error)) []uuid.UUID {
	t.Helper()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ids []uuid.UUID
	for range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := fn()
			mu.Lock()
			defer mu.Unlock()
			require.NoError(t, err)
			ids = append(ids, id)
		}()
	}
	wg.Wait()
	return ids
}

// requireSame fails unless every id is the same one.
func requireSame(t *testing.T, ids []uuid.UUID) uuid.UUID {
	t.Helper()
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	return ids[0]
}

// auditCount returns how many audit events with the given action exist.
func auditCount(t *testing.T, d testdb.DB, action string) int64 {
	t.Helper()
	n, err := d.Admin.NewSelect().Table("audit_event").Where("action = ?", action).Count(context.Background())
	require.NoError(t, err)
	return n
}

// balance returns an account's ledger balance as text.
func balance(t *testing.T, d testdb.DB, id uuid.UUID) string {
	t.Helper()
	b, err := ledger.Balance(context.Background(), d.Admin, id)
	require.NoError(t, err)
	return b.String()
}

// insert writes one fixture row as the superuser and reads back what the database filled in.
func insert(t *testing.T, d testdb.DB, row any) {
	t.Helper()
	_, err := d.Admin.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(t, err)
}

// TestStaffOperations checks every staff posting is exactly-once under concurrent replicas.
func TestStaffOperations(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	staff := testdb.PlatformUser(t, d.Admin, "admin")
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()}
	svc := staffledger.NewService(d.Platform, d.Reconciler.DB, nil, nil)

	reserve := model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "base reserve", Address: ledger.Ptr("0x00000000000000000000000000000000000000aa"),
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("salt"), Status: "active",
	}
	insert(t, d, &reserve)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCBase, PlatformWalletID: &reserve.ID})
	require.NoError(t, err)

	t.Run("equity contribution posts once", func(t *testing.T) {
		in := map[string]any{"platform_wallet_id": reserve.ID, "asset_id": assets.USDCBase, "amount": "100000000", "reason_code": "seed"}
		ids := together(t, func() (uuid.UUID, error) {
			return svc.Contribute(ctx, actor, staff.ID, "seed-1", equity(t, in))
		})
		requireSame(t, ids)
		require.Equal(t, "100000000", balance(t, d, holding.ID))
		require.Equal(t, int64(1), auditCount(t, d, "ledger.equity_contribution"))
	})

	var withdrawal uuid.UUID
	t.Run("reserve withdrawal posts once", func(t *testing.T) {
		in := map[string]any{"platform_wallet_id": reserve.ID, "asset_id": assets.USDCBase, "amount": "30000000", "source": "equity", "reason_code": "draw", "external_ref": "0xabc"}
		ids := together(t, func() (uuid.UUID, error) {
			return svc.Withdraw(ctx, actor, staff.ID, "draw-1", withdrawalOf(t, in))
		})
		withdrawal = requireSame(t, ids)
		require.Equal(t, "70000000", balance(t, d, holding.ID))
	})

	t.Run("reversal mirrors the original once", func(t *testing.T) {
		ids := together(t, func() (uuid.UUID, error) {
			return svc.Reverse(ctx, actor, staff.ID, withdrawal, "mistake")
		})
		requireSame(t, ids)
		require.Equal(t, "100000000", balance(t, d, holding.ID))
		require.Equal(t, int64(1), auditCount(t, d, "ledger.reversal"))
	})

	t.Run("freeze is recorded once and blocks postings", func(t *testing.T) {
		together(t, func() (uuid.UUID, error) {
			a, err := svc.SetAccountStatus(ctx, actor, holding.ID, "frozen", "investigation")
			return a.ID, err
		})
		require.Equal(t, int64(1), auditCount(t, d, "ledger.account_status"))
		in := map[string]any{"platform_wallet_id": reserve.ID, "asset_id": assets.USDCBase, "amount": "1", "reason_code": "seed"}
		_, err := svc.Contribute(ctx, actor, staff.ID, "seed-2", equity(t, in))
		require.ErrorIs(t, err, ledger.ErrAccountNotOpen)
		_, err = svc.SetAccountStatus(ctx, actor, holding.ID, "open", "cleared")
		require.NoError(t, err)
	})

	t.Run("unattributed claim credits the treasury once", func(t *testing.T) {
		app := testdb.App(t, d.Admin)
		deposit := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000bb", PrivyWalletID: uuid.NewString()}
		insert(t, d, &deposit)
		transfer := model.OnchainTransfer{
			ChainID: testdb.ChainBase, TxHash: "0x" + uuid.NewString(), BlockNumber: 1, BlockHash: "0x1", AssetID: &assets.USDCBase,
			Amount: model.NewAmount(7_000_000), FromAddress: "0x00000000000000000000000000000000000000cc", ToAddress: deposit.Address,
			AppID: &app.AppID, DepositAddressID: &deposit.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
		}
		insert(t, d, &transfer)
		depositHolding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCBase, AppID: &app.AppID, DepositAddressID: &deposit.ID})
		require.NoError(t, err)
		unattributed, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC", AppID: &app.AppID})
		require.NoError(t, err)
		_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
			Kind: ledger.KindUnattributedReceipt, AppID: &app.AppID, OnchainTransferID: &transfer.ID,
			IdempotencyKey: ledger.Key(ledger.KindUnattributedReceipt, transfer.ID),
			Entries: []ledger.Entry{
				{AccountID: depositHolding.ID, Direction: ledger.Debit, Amount: transfer.Amount},
				{AccountID: unattributed.ID, Direction: ledger.Credit, Amount: transfer.Amount},
			},
		})
		require.NoError(t, err)
		ids := together(t, func() (uuid.UUID, error) {
			return svc.Claim(ctx, actor, staff.ID, transfer.ID, "customer_confirmed")
		})
		requireSame(t, ids)
		require.Equal(t, "0", balance(t, d, unattributed.ID))
		treasury, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &app.AppID})
		require.NoError(t, err)
		require.Equal(t, "7000000", balance(t, d, treasury.ID))
		require.Equal(t, int64(1), auditCount(t, d, "ledger.unattributed_claim"))
		require.Equal(t, transit.AttributionClaimed, attribution(t, d, transfer.ID))
	})

	t.Run("reconciliation fix posts once and links the result", func(t *testing.T) {
		run := model.ReconciliationRun{Scope: "all", Status: "mismatch", FinishedAt: ledger.Ptr(time.Now())}
		insert(t, d, &run)
		result := model.ReconciliationResult{
			ReconciliationRunID: run.ID, LedgerAccountID: holding.ID, ChainID: testdb.ChainBase, Address: *reserve.Address,
			AssetID: assets.USDCBase, BlockNumber: 9, LedgerBalance: model.NewAmount(100_000_000), OnchainBalance: model.NewAmount(120_000_000),
			Status: "mismatch",
		}
		_, err := d.Admin.NewInsert().Model(&result).Returning("id").Exec(ctx)
		require.NoError(t, err)
		ids := together(t, func() (uuid.UUID, error) {
			r, err := svc.Resolve(ctx, actor, staff.ID, result.ID, resolveOf(t))
			if err != nil || r.ResolutionTransactionID == nil {
				return uuid.Nil, err
			}
			return *r.ResolutionTransactionID, nil
		})
		requireSame(t, ids)
		require.Equal(t, "120000000", balance(t, d, holding.ID))
		require.Equal(t, int64(1), auditCount(t, d, "ledger.reconciliation_adjustment"))
	})

	testdb.LedgerBalanced(t, d)
}

// attribution reads a transfer's attribution.
func attribution(t *testing.T, d testdb.DB, id uuid.UUID) string {
	t.Helper()
	var got string
	require.NoError(t, d.Admin.NewSelect().Table("onchain_transfer").Column("attribution").Where("id = ?", id).Scan(context.Background(), &got))
	return got
}

// unattributedFixture is a business, a Base reserve and the staff member acting on stray coins that reach it.
type unattributedFixture struct {
	d       testdb.DB
	assets  testdb.Assets
	app     model.App
	reserve model.PlatformWallet
	staff   model.PlatformUser
	actor   audit.Actor
	svc     *staffledger.Service
}

// newUnattributedFixture builds the fixture with a staff service that starts returns through the transit package.
func newUnattributedFixture(t *testing.T) unattributedFixture {
	t.Helper()
	d := testdb.New(t)
	f := unattributedFixture{d: d, assets: testdb.Seed(t, d.Admin), app: testdb.App(t, d.Admin), staff: testdb.PlatformUser(t, d.Admin, "admin")}
	f.actor = audit.Actor{Type: audit.ActorPlatformUser, ID: f.staff.ID.String()}
	f.reserve = model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "base reserve", Address: ledger.Ptr("0x00000000000000000000000000000000000000aa"),
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("salt"), Status: "active",
	}
	insert(t, d, &f.reserve)
	f.svc = staffledger.NewService(d.Platform, d.Reconciler.DB, nil, transit.NewReturns(d.App.DB))
	return f
}

// stray records an unattributed arrival of amount at the reserve for the business, with its unattributed_receipt.
func (f unattributedFixture) stray(t *testing.T, amount int64) model.OnchainTransfer {
	t.Helper()
	ctx := context.Background()
	transfer := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0x" + uuid.NewString(), BlockNumber: 1, BlockHash: "0x1", AssetID: &f.assets.USDCBase,
		Amount: model.NewAmount(amount), FromAddress: "0x00000000000000000000000000000000000000cc", ToAddress: *f.reserve.Address,
		AppID: &f.app.AppID, PlatformWalletID: &f.reserve.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	insert(t, f.d, &transfer)
	holding, err := ledger.EnsureAccount(ctx, f.d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &f.assets.USDCBase, PlatformWalletID: &f.reserve.ID})
	require.NoError(t, err)
	unattributed, err := ledger.EnsureAccount(ctx, f.d.App, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC", AppID: &f.app.AppID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, f.d.App, ledger.PostRequest{
		Kind: ledger.KindUnattributedReceipt, AppID: &f.app.AppID, OnchainTransferID: &transfer.ID,
		IdempotencyKey: ledger.Key(ledger.KindUnattributedReceipt, transfer.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: transfer.Amount},
			{AccountID: unattributed.ID, Direction: ledger.Credit, Amount: transfer.Amount},
		},
	})
	require.NoError(t, err)
	return transfer
}

// claimed reports whether the transfer's claim was posted.
func (f unattributedFixture) claimed(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	ok, err := f.d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", ledger.Key(ledger.KindUnattributedClaim, id)).Exists(context.Background())
	require.NoError(t, err)
	return ok
}

// returning reports whether a return movement was made for the transfer.
func (f unattributedFixture) returning(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	ok, err := f.d.Admin.NewSelect().Table("movement").Where("return_onchain_transfer_id = ?", id).Exists(context.Background())
	require.NoError(t, err)
	return ok
}

// TestClaimOrReturnNeverBoth races claims against returns of the same transfer and checks each order is refused once the other happened.
func TestClaimOrReturnNeverBoth(t *testing.T) {
	f := newUnattributedFixture(t)
	ctx := context.Background()

	t.Run("racing claims and returns: exactly one kind wins", func(t *testing.T) {
		for range 5 {
			transfer := f.stray(t, 1_000_000)
			errs := make([]error, 2*replicas)
			var wg sync.WaitGroup
			for i := range replicas {
				wg.Go(func() { _, errs[2*i] = f.svc.Claim(ctx, f.actor, f.staff.ID, transfer.ID, "customer_confirmed") })
				wg.Go(func() { errs[2*i+1] = f.svc.RequestReturn(ctx, f.actor, f.staff.ID, transfer.ID, "wrong address") })
			}
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					require.ErrorIs(t, err, store.ErrConflict)
				}
			}
			claimed, returning := f.claimed(t, transfer.ID), f.returning(t, transfer.ID)
			require.NotEqual(t, claimed, returning, "a transfer must be claimed or returned, never both or neither")
			if claimed {
				require.Equal(t, transit.AttributionClaimed, attribution(t, f.d, transfer.ID))
			}
		}
	})

	t.Run("a claimed transfer cannot be returned", func(t *testing.T) {
		transfer := f.stray(t, 2_000_000)
		_, err := f.svc.Claim(ctx, f.actor, f.staff.ID, transfer.ID, "customer_confirmed")
		require.NoError(t, err)
		require.ErrorIs(t, f.svc.RequestReturn(ctx, f.actor, f.staff.ID, transfer.ID, "wrong address"), transit.ErrAlreadyClaimed)
		require.False(t, f.returning(t, transfer.ID))
	})

	t.Run("a transfer being returned cannot be claimed until the return failed", func(t *testing.T) {
		transfer := f.stray(t, 3_000_000)
		require.NoError(t, f.svc.RequestReturn(ctx, f.actor, f.staff.ID, transfer.ID, "wrong address"))
		_, err := f.svc.Claim(ctx, f.actor, f.staff.ID, transfer.ID, "customer_confirmed")
		require.ErrorIs(t, err, staffledger.ErrReturnInProgress)
		require.False(t, f.claimed(t, transfer.ID))
		_, err = f.d.Admin.NewUpdate().Table("movement").Set("status = 'failed'").Where("return_onchain_transfer_id = ?", transfer.ID).Exec(ctx)
		require.NoError(t, err)
		_, err = f.svc.Claim(ctx, f.actor, f.staff.ID, transfer.ID, "customer_confirmed")
		require.NoError(t, err)
		_, _, err = f.svc.RetryReturn(ctx, f.actor, transfer.ID, 2, "retry")
		require.ErrorIs(t, err, transit.ErrAlreadyClaimed)
	})

	testdb.LedgerBalanced(t, f.d)
}

// TestPostReturnsSkipsFailingReturn checks a completed return that cannot be posted waits out its delay while the return behind it is posted.
func TestPostReturnsSkipsFailingReturn(t *testing.T) {
	f := newUnattributedFixture(t)
	ctx := context.Background()
	orphan := f.stray(t, 1_000_000)
	stuck := model.Movement{
		AppID: &f.app.AppID, Kind: transit.KindUnattributedReturn, AssetID: f.assets.USDCBase, Amount: orphan.Amount, Route: transit.RouteSameChain,
		FromPlatformWalletID: &f.reserve.ID, ToExternalAddress: &orphan.FromAddress, ReturnOnchainTransferID: &orphan.ID,
		Status: "completed", IdempotencyKey: transit.ReturnKey(orphan.ID), CompletedAt: ledger.Ptr(time.Now().Add(-time.Hour)),
	}
	insert(t, f.d, &stuck)
	good := f.stray(t, 2_000_000)
	require.NoError(t, f.svc.RequestReturn(ctx, f.actor, f.staff.ID, good.ID, "wrong address"))
	_, err := f.d.Admin.NewUpdate().Table("movement").Set("status = 'completed'").Set("completed_at = now()").
		Where("idempotency_key = ?", transit.ReturnKey(good.ID)).Exec(ctx)
	require.NoError(t, err)

	posted, err := f.svc.PostReturns(ctx)
	require.ErrorIs(t, err, staffledger.ErrNoReturnRequest)
	require.Equal(t, 1, posted)
	posted, err = f.svc.PostReturns(ctx)
	require.NoError(t, err)
	require.Zero(t, posted)
	var attempts int
	require.NoError(t, f.d.Admin.NewSelect().Table("work_backoff").Column("attempts").Where("work_key = ?", "return_post:"+stuck.ID.String()).Scan(ctx, &attempts))
	require.Equal(t, 1, attempts)
	require.False(t, f.claimed(t, orphan.ID))
	testdb.LedgerBalanced(t, f.d)
}

// equity decodes a request body into the equity contribution input the service takes.
func equity(t *testing.T, in map[string]any) staffledger.EquityInput {
	t.Helper()
	var out staffledger.EquityInput
	decode(t, in, &out)
	return out
}

// withdrawalOf decodes a request body into the withdrawal input the service takes.
func withdrawalOf(t *testing.T, in map[string]any) staffledger.WithdrawalInput {
	t.Helper()
	var out staffledger.WithdrawalInput
	decode(t, in, &out)
	return out
}

// resolveOf returns a reconciliation fix input.
func resolveOf(t *testing.T) staffledger.ResolveInput {
	t.Helper()
	var out staffledger.ResolveInput
	decode(t, map[string]any{"reason_code": "chain_is_right", "note": "deposit missed by the reader"}, &out)
	return out
}

// decode turns a map into a typed value through JSON, the way a request body arrives.
func decode(t *testing.T, in map[string]any, out any) {
	t.Helper()
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, out))
}

// TestRunByID reads a reconciliation run and the holdings it skipped back by its id and answers not found for an unknown one.
func TestRunByID(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	svc := staffledger.NewService(d.Platform, d.Reconciler.DB, nil, nil)
	run := model.ReconciliationRun{Scope: "all"}
	insert(t, d, &run)
	got, err := svc.Run(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, run.ID, got.ID)
	require.Equal(t, "running", got.Status)
	_, err = svc.Run(ctx, uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)
	skipped := model.ReconciliationSkip{ReconciliationRunID: run.ID, LedgerAccountID: uuid.New(), Reason: "phoenix: status 500"}
	insert(t, d, &skipped)
	skips, err := svc.Skips(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, skips, 1)
	require.Equal(t, "phoenix: status 500", skips[0].Reason)
}

// TestRunAndPeriodLists checks staff list reconciliation runs and accounting periods newest first, filtered and paged.
func TestRunAndPeriodLists(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	svc := staffledger.NewService(d.Platform, d.Reconciler.DB, nil, nil)
	staff := testdb.PlatformUser(t, d.Admin, "admin")
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()}

	old := model.ReconciliationRun{Scope: "all", Status: "balanced", StartedAt: time.Now().Add(-48 * time.Hour), FinishedAt: ledger.Ptr(time.Now().Add(-47 * time.Hour))}
	insert(t, d, &old)
	chain := model.ReconciliationRun{Scope: "chain", ScopeRef: ledger.Ptr(testdb.ChainBase), Status: "mismatch", FinishedAt: ledger.Ptr(time.Now())}
	insert(t, d, &chain)

	runs, err := svc.Runs(ctx, staffledger.RunFilter{}, store.Page{Limit: 1})
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, chain.ID, runs[0].ID)
	runs, err = svc.Runs(ctx, staffledger.RunFilter{}, store.Page{Limit: 1, After: chain.ID})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, old.ID, runs[0].ID)
	runs, err = svc.Runs(ctx, staffledger.RunFilter{Status: "mismatch", Scope: "chain"}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	since := time.Now().Add(-time.Hour)
	runs, err = svc.Runs(ctx, staffledger.RunFilter{Window: httpapi.Window{From: &since}}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, chain.ID, runs[0].ID)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var ids []int
	for i := range 3 {
		p, _, err := svc.OpenPeriod(ctx, actor, start.AddDate(0, i, 0), start.AddDate(0, i+1, 0))
		require.NoError(t, err)
		ids = append(ids, p.ID)
	}
	periods, err := svc.Periods(ctx, "", 2, 0)
	require.NoError(t, err)
	require.Len(t, periods, 3)
	require.Equal(t, ids[2], periods[0].ID)
	periods, err = svc.Periods(ctx, "", 2, int64(ids[1]))
	require.NoError(t, err)
	require.Len(t, periods, 1)
	require.Equal(t, ids[0], periods[0].ID)
	periods, err = svc.Periods(ctx, "closed", 10, 0)
	require.NoError(t, err)
	require.Empty(t, periods)
}

// TestStatements checks the business routes show only the caller's own ledger, paged newest first.
func TestStatements(t *testing.T) {
	gin.SetMode(gin.TestMode)
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	mine := testdb.App(t, d.Admin)
	other := testdb.App(t, d.Admin)
	treasury := testdb.FundTreasury(t, d, mine, assets.USDCBase, model.NewAmount(1_000_000))
	testdb.FundTreasury(t, d, mine, assets.USDCBase, model.NewAmount(2_000_000))
	otherTreasury := testdb.FundTreasury(t, d, other, assets.USDCBase, model.NewAmount(9_000_000))

	engine := gin.New()
	deps := httpapi.Deps{DB: d.App, Log: zaptest.NewLogger(t), Errors: httpapi.NewErrorMapper()}
	key := kitkey.Row{AppID: mine.AppID, Kind: kitkey.KindSecret, Scopes: []string{kitkey.ScopeTreasuryRead, kitkey.ScopeLedgerRead}}
	routes := httpapi.Routes{API: engine.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key})), Admin: engine.Group("/admin/v1"), Internal: engine.Group("/internal/v1")}
	staffledger.Module(staffledger.Config{
		Platform: d.Platform,
		AppOf:    func(*gin.Context) (int, error) { return mine.AppID, nil },
		StaffOf:  func(*gin.Context) (uuid.UUID, error) { return uuid.Nil, nil },
	})(deps, routes)

	get := func(path string, out any) int {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if out != nil {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
		}
		return w.Code
	}

	var tr struct {
		Balances []struct {
			Unit     string `json:"unit"`
			Treasury string `json:"treasury"`
		} `json:"balances"`
	}
	require.Equal(t, http.StatusOK, get("/v1/treasury", &tr))
	require.Len(t, tr.Balances, 1)
	require.Equal(t, "3000000", tr.Balances[0].Treasury)

	var txs struct {
		Items []struct {
			Kind    string            `json:"kind"`
			Entries []json.RawMessage `json:"entries"`
		} `json:"items"`
		Next string `json:"next"`
	}
	require.Equal(t, http.StatusOK, get("/v1/ledger/transactions?limit=1", &txs))
	require.Len(t, txs.Items, 1)
	require.Len(t, txs.Items[0].Entries, 1)
	require.NotEmpty(t, txs.Next)
	next := txs.Next
	txs.Next = ""
	require.Equal(t, http.StatusOK, get("/v1/ledger/transactions?limit=1&after="+next, &txs))
	require.Len(t, txs.Items, 1)
	require.Empty(t, txs.Next)

	var entries struct {
		Items []struct {
			Amount string `json:"amount"`
		} `json:"items"`
		Next string `json:"next"`
	}
	require.Equal(t, http.StatusOK, get("/v1/ledger/accounts/"+treasury.ID.String()+"/entries?limit=1", &entries))
	require.Equal(t, "2000000", entries.Items[0].Amount)
	require.Equal(t, http.StatusOK, get("/v1/ledger/accounts/"+treasury.ID.String()+"/entries?limit=1&after="+entries.Next, &entries))
	require.Equal(t, "1000000", entries.Items[0].Amount)
	require.Equal(t, http.StatusNotFound, get("/v1/ledger/accounts/"+otherTreasury.ID.String()+"/entries", nil))

	testdb.LedgerBalanced(t, d)
}

// TestTradingActivityAndNetworks checks fills and swaps add up per product, venue and day, funding is not a trade, and holdings sum per chain.
func TestTradingActivityAndNetworks(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	statements := staffledger.NewStatements(d.App)

	hl := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d4"}
	insert(t, d, &hl)
	jup := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "jupiter", AccountAddress: "So1anaAccount111111111111111111111111111111"}
	insert(t, d, &jup)
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCHyperCore, AppID: &app.AppID, VenueAccountID: &hl.ID})
	require.NoError(t, err)
	balance, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	post := func(kind, ref string, debit, credit uuid.UUID, amount int64) {
		_, err := ledger.Post(ctx, d.App, ledger.PostRequest{
			Kind: kind, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: kind + ":" + ref, ExternalRef: ref,
			Entries: []ledger.Entry{
				{AccountID: debit, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
				{AccountID: credit, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
			},
		})
		require.NoError(t, err)
	}
	post(ledger.KindTradeSettlement, "hl:fill:1:"+hl.AccountAddress, holding.ID, balance.ID, 5_000_000)
	post(ledger.KindVenueFee, "hl:fill:1:"+hl.AccountAddress, balance.ID, holding.ID, 1_000)
	post(ledger.KindTradeSettlement, "hl:funding:1:BTC:"+hl.AccountAddress, holding.ID, balance.ID, 10)
	_, err = d.Admin.NewRaw(`insert into solana_trade (app_id, customer_id, signature, venue_account_id, slot, usdc_change, fee, cost_change, pnl)
		values (?, ?, ?, ?, 1, -2000000, 3000, 1997000, 0)`, app.AppID, customer.ID, strings.Repeat("5", 88), jup.ID).Exec(ctx)
	require.NoError(t, err)

	now := time.Now().UTC()
	got, err := statements.TradingActivity(ctx, app.AppID, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, got.Traders)
	require.Len(t, got.Products, 2)
	perps, spot := got.Products[0], got.Products[1]
	require.Equal(t, "perps", perps.Product)
	require.Equal(t, 1, perps.Trades)
	require.Nil(t, perps.Volume)
	require.Equal(t, "1000", perps.VenueFees.String())
	require.Equal(t, "spot", spot.Product)
	require.Equal(t, 1, spot.Trades)
	require.Equal(t, "2000000", spot.Volume.String())
	require.Equal(t, "3000", spot.Fees.String())
	require.Len(t, got.Venues, 2)
	require.Equal(t, "hyperliquid", got.Venues[0].Venue)
	require.Equal(t, "jupiter", got.Venues[1].Venue)
	require.Len(t, got.Days, 1)
	require.Equal(t, 1, got.Days[0].Traders)

	earlier, err := statements.TradingActivity(ctx, app.AppID, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, earlier.Traders)
	require.Empty(t, earlier.Products)

	networks, err := statements.Networks(ctx, app.AppID)
	require.NoError(t, err)
	require.Len(t, networks, 1)
	require.Equal(t, testdb.ChainHyperCore, networks[0].ChainID)
	require.Equal(t, "4999010", networks[0].Held.String())
	testdb.LedgerBalanced(t, d)
}

// TestTradingActivityPerpsVolume checks a fill's recorded notional becomes perps volume, and a recorded fill that posted nothing still counts as a trade.
func TestTradingActivityPerpsVolume(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	statements := staffledger.NewStatements(d.App)

	hl := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d5"}
	insert(t, d, &hl)
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCHyperCore, AppID: &app.AppID, VenueAccountID: &hl.ID})
	require.NoError(t, err)
	balance, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	posted := "hl:fill:1:" + hl.AccountAddress
	post := func(kind string, debit, credit uuid.UUID, amount int64) {
		_, err := ledger.Post(ctx, d.App, ledger.PostRequest{
			Kind: kind, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: kind + ":" + posted, ExternalRef: posted,
			Entries: []ledger.Entry{
				{AccountID: debit, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
				{AccountID: credit, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
			},
		})
		require.NoError(t, err)
	}
	post(ledger.KindTradeSettlement, holding.ID, balance.ID, 5_000)
	post(ledger.KindVenueFee, balance.ID, holding.ID, 1_000)
	now := time.Now().UTC()
	for ref, notional := range map[string]int64{posted: 1_500_000, "hl:fill:2:" + hl.AccountAddress: 500_000} {
		_, err = d.Admin.NewRaw(`insert into venue_fill (app_id, external_ref, venue_account_id, customer_id, venue, symbol, size, price, notional, filled_at)
			values (?, ?, ?, ?, 'hyperliquid', 'ETH', 1, 1, ?, ?)`, app.AppID, ref, hl.ID, customer.ID, notional, now).Exec(ctx)
		require.NoError(t, err)
	}

	got, err := statements.TradingActivity(ctx, app.AppID, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, got.Products, 1)
	perps := got.Products[0]
	require.Equal(t, "perps", perps.Product)
	require.Equal(t, 2, perps.Trades)
	require.NotNil(t, perps.Volume)
	require.Equal(t, "2000000", perps.Volume.String())
	require.Equal(t, "1000", perps.VenueFees.String())
	require.Len(t, got.Venues, 1)
	require.Equal(t, "hyperliquid", got.Venues[0].Venue)

	stranger := uuid.New()
	volumes, err := statements.CustomerVolumes(ctx, app.AppID, []uuid.UUID{customer.ID, stranger}, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, "2000000", volumes[customer.ID].String())
	require.Equal(t, "0", volumes[stranger].String())
}

// TestTreasuryActivity checks deposits and allocations show what they changed, newest first, and the type, window and page narrow the list.
func TestTreasuryActivity(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	other := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(3_000_000))
	testdb.FundTreasury(t, d, other, assets.USDCBase, model.NewAmount(9_000_000))
	balance, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind: ledger.KindAllocate, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: "allocate:activity",
		Entries: []ledger.Entry{
			{AccountID: treasury.ID, Direction: ledger.Debit, Amount: model.NewAmount(1_000_000)},
			{AccountID: balance.ID, Direction: ledger.Credit, Amount: model.NewAmount(1_000_000)},
		},
	})
	require.NoError(t, err)
	statements := staffledger.NewStatements(d.App)
	page := store.Page{Limit: 10}

	all, err := statements.TreasuryActivity(ctx, app.AppID, staffledger.ActivityFilter{}, page)
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.Equal(t, staffledger.ActivityAllocation, all[0].Type)
	require.Equal(t, "-1000000", all[0].Treasury.String())
	require.Equal(t, customer.ID, *all[0].CustomerID)
	require.Equal(t, staffledger.ActivityDeposit, all[1].Type)
	require.Equal(t, "3000000", all[1].Treasury.String())
	require.Equal(t, "0", all[1].FeeRevenue.String())
	require.Equal(t, "USDC", all[1].Unit)

	deposits, err := statements.TreasuryActivity(ctx, app.AppID, staffledger.ActivityFilter{Type: staffledger.ActivityDeposit}, page)
	require.NoError(t, err)
	require.Len(t, deposits, 1)
	payouts, err := statements.TreasuryActivity(ctx, app.AppID, staffledger.ActivityFilter{Type: staffledger.ActivityPayout}, page)
	require.NoError(t, err)
	require.Empty(t, payouts)
	later := time.Now().Add(time.Hour)
	none, err := statements.TreasuryActivity(ctx, app.AppID, staffledger.ActivityFilter{Window: httpapi.Window{From: &later}}, page)
	require.NoError(t, err)
	require.Empty(t, none)
	older, err := statements.TreasuryActivity(ctx, app.AppID, staffledger.ActivityFilter{}, store.Page{Limit: 10, After: all[0].ID})
	require.NoError(t, err)
	require.Len(t, older, 1)
	require.Equal(t, all[1].ID, older[0].ID)
}

// TestOpenInterestReadsLatestAndDays checks an app with no readings has nothing open, and an app's latest reading per venue, its biggest markets and each read day.
func TestOpenInterestReadsLatestAndDays(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	empty := testdb.App(t, d.Admin)
	statements := staffledger.NewStatements(d.App)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := func(venue string, at time.Time, long, short int64, positions int) {
		_, err := d.Admin.NewRaw(`insert into open_interest_day (app_id, venue, day, long_notional, short_notional, positions, taken_at) values (?, ?, ?, ?, ?, ?, ?)`,
			app.AppID, venue, at, long, short, positions, at.Add(time.Hour)).Exec(ctx)
		require.NoError(t, err)
	}
	market := func(venue, symbol string, at time.Time, long, short int64, positions int) {
		_, err := d.Admin.NewRaw(`insert into open_interest_market (app_id, venue, symbol, day, long_notional, short_notional, positions, taken_at) values (?, ?, ?, ?, ?, ?, ?, ?)`,
			app.AppID, venue, symbol, at, long, short, positions, at.Add(time.Hour)).Exec(ctx)
		require.NoError(t, err)
	}
	day("hyperliquid", today.AddDate(0, 0, -2), 1_000_000, 0, 1)
	day("hyperliquid", today, 5_000_000, 2_000_000, 3)
	market("hyperliquid", "BTC", today, 5_000_000, 0, 2)
	market("hyperliquid", "ETH", today, 0, 2_000_000, 1)
	market("hyperliquid", "SOL", today, 0, 0, 0)
	day("phoenix", today.AddDate(0, 0, -1), 0, 3_000_000, 1)
	market("phoenix", "SOL", today.AddDate(0, 0, -1), 0, 3_000_000, 1)

	none, err := statements.OpenInterest(ctx, empty.AppID, today.AddDate(0, 0, -6), today.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Nil(t, none.AsOf)
	require.Equal(t, "0", none.Now.Long.String())
	require.Empty(t, none.Days)
	require.Empty(t, none.Markets)

	got, err := statements.OpenInterest(ctx, app.AppID, today.AddDate(0, 0, -6), today.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.NotNil(t, got.AsOf)
	require.Equal(t, today.Add(time.Hour), got.AsOf.UTC())
	require.Equal(t, "5000000", got.Now.Long.String())
	require.Equal(t, "5000000", got.Now.Short.String())
	require.Equal(t, 4, got.Now.Positions)
	require.Len(t, got.Venues, 2)
	var markets []string
	for _, m := range got.Markets {
		markets = append(markets, m.Venue+" "+m.Symbol)
	}
	require.Equal(t, []string{"hyperliquid BTC", "phoenix SOL", "hyperliquid ETH"}, markets, "biggest first, closed markets left out")
	require.Len(t, got.Days, 3)
	require.Equal(t, today.AddDate(0, 0, -2).Format(time.DateOnly), got.Days[0].Date)
	require.Equal(t, "7000000", got.Days[2].Long.Add(got.Days[2].Short).String())

	older, err := statements.OpenInterest(ctx, app.AppID, today.AddDate(0, 0, -6), today.AddDate(0, 0, -1))
	require.NoError(t, err)
	require.Len(t, older.Days, 1, "only days in the window")
	require.Len(t, older.Venues, 2, "the latest reading is always the latest")
}

// TestLiquidationsFoldFillsPerEvent checks the fills of one liquidation count once, totals split by side, and the latest come first.
func TestLiquidationsFoldFillsPerEvent(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	statements := staffledger.NewStatements(d.App)
	hl := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d6"}
	insert(t, d, &hl)
	now := time.Now().UTC().Truncate(time.Second)
	liquidated := func(ref, symbol, side, size, price string, notional int64, at time.Time) {
		_, err := d.Admin.NewRaw(`insert into venue_liquidation (app_id, external_ref, venue_account_id, customer_id, venue, symbol, side, size, price, notional, liquidated_at)
			values (?, ?, ?, ?, 'hyperliquid', ?, ?, ?, ?, ?, ?)`, app.AppID, ref, hl.ID, customer.ID, symbol, side, size, price, notional, at).Exec(ctx)
		require.NoError(t, err)
	}
	liquidated("hl:fill:1", "ETH", "long", "1", "2000", 2_000_000_000, now.Add(-2*time.Hour))
	liquidated("hl:fill:2", "ETH", "long", "1", "1000", 1_000_000_000, now.Add(-2*time.Hour))
	liquidated("hl:fill:3", "BTC", "short", "0.1", "50000", 5_000_000_000, now.Add(-time.Hour))

	empty, err := statements.Liquidations(ctx, app.AppID, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, empty.Total.Count)
	require.Empty(t, empty.Recent)

	got, err := statements.Liquidations(ctx, app.AppID, now.Add(-24*time.Hour), now)
	require.NoError(t, err)
	require.Equal(t, 2, got.Total.Count)
	require.Equal(t, "3000000000", got.Total.Long.String())
	require.Equal(t, "5000000000", got.Total.Short.String())
	require.Len(t, got.Venues, 1)
	require.Equal(t, "BTC", got.Markets[0].Symbol)
	require.Len(t, got.Recent, 2)
	require.Equal(t, "BTC", got.Recent[0].Symbol)
	require.Equal(t, "2", got.Recent[1].Size)
	require.Equal(t, "1500", got.Recent[1].Price, "the average price of the fills")
	require.Equal(t, customer.ID, got.Recent[1].CustomerID)
}

// TestCohortsCountTradersPerPeriod checks customers group by signup week and month, and each later period counts who traded in it once.
func TestCohortsCountTradersPerPeriod(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	statements := staffledger.NewStatements(d.App)
	monday := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	signup := func(at time.Time) model.Customer {
		c := model.Customer{AppID: app.AppID, RefHMAC: []byte(uuid.NewString()[:32]), CreatedAt: at}
		insert(t, d, &c)
		return c
	}
	first := signup(monday.Add(time.Hour))
	signup(monday.Add(50 * time.Hour))
	later := signup(monday.AddDate(0, 0, 8))
	fill := func(c model.Customer, n int, at time.Time, notional int64) {
		va := model.VenueAccount{AppID: app.AppID, CustomerID: c.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000e" + strconv.Itoa(n)}
		_, err := d.Admin.NewInsert().Model(&va).On("conflict (app_id, customer_id, venue) do update set updated_at = now()").Returning("*").Exec(ctx)
		require.NoError(t, err)
		_, err = d.Admin.NewRaw(`insert into venue_fill (app_id, external_ref, venue_account_id, customer_id, venue, symbol, size, price, notional, filled_at)
			values (?, ?, ?, ?, 'hyperliquid', 'ETH', 1, 1, ?, ?)`, app.AppID, uuid.NewString(), va.ID, c.ID, notional, at).Exec(ctx)
		require.NoError(t, err)
	}
	fill(first, 1, monday.Add(2*time.Hour), 1_000_000)
	fill(first, 1, monday.Add(3*time.Hour), 1_000_000)
	fill(first, 1, monday.AddDate(0, 0, 15), 2_000_000)
	fill(later, 2, monday.AddDate(0, 0, 9), 5_000_000)

	got, err := statements.Cohorts(ctx, app.AppID, monday.AddDate(0, 0, 3), monday.AddDate(0, 0, 21), "week")
	require.NoError(t, err)
	require.Equal(t, monday, got.From, "the window starts at the week holding from")
	require.Len(t, got.Cohorts, 3)
	require.Equal(t, 2, got.Cohorts[0].Customers)
	require.Equal(t, 1, got.Cohorts[0].Traders)
	require.Equal(t, "4000000", got.Cohorts[0].Volume.String())
	require.Equal(t, []int{1, 0, 1}, got.Cohorts[0].Active)
	require.Equal(t, []int{1, 0}, got.Cohorts[1].Active)
	require.Equal(t, 0, got.Cohorts[2].Customers)
	require.Equal(t, []int{0}, got.Cohorts[2].Active)

	months, err := statements.Cohorts(ctx, app.AppID, monday, monday.AddDate(0, 0, 21), "month")
	require.NoError(t, err)
	require.Len(t, months.Cohorts, 1)
	require.Equal(t, "2026-11-01", months.Cohorts[0].Start)
	require.Equal(t, 3, months.Cohorts[0].Customers)
	require.Equal(t, 2, months.Cohorts[0].Traders)
	require.Equal(t, []int{2}, months.Cohorts[0].Active)
}
