// Runs allocations end to end as uf_app with fake Hyperliquid and Solana: the activation fee once, 402 when short, no
// overdraw under 50 parallel requests, unknown outcomes send once, refusals refund, a paused app never resends, five
// replicas post once, and every Solana venue books against the customer's one Solana wallet holding.

package allocation_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/chainreader"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// usdc is one HyperCore USDC in base units (USDC has 6 decimals on every chain).
const usdc = 1_000_000

// fakeMover records sends and plays back scripted outcomes.
type fakeMover struct {
	mu           sync.Mutex
	sends        []int64
	outcomes     []error
	landed       map[int64]bool
	withdrawable model.Amount
}

// UsdSend records the nonce and returns the next scripted outcome; a nil or unknown outcome means the send landed.
func (f *fakeMover) UsdSend(_ context.Context, _, _ string, _ model.Amount, _ int16, nonce int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, nonce)
	var out error
	if len(f.outcomes) > 0 {
		out, f.outcomes = f.outcomes[0], f.outcomes[1:]
	}
	if out == nil || errors.Is(out, venue.ErrUnconfirmed) {
		if f.landed == nil {
			f.landed = map[int64]bool{}
		}
		f.landed[nonce] = out == nil || f.landed[nonce] || strings.Contains(out.Error(), "landed")
	}
	return out
}

// Landed reports whether a send with this nonce went through.
func (f *fakeMover) Landed(_ context.Context, _, _ string, _ model.Amount, _ int16, nonce int64, _ time.Time) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "", f.landed[nonce], nil
}

// Withdrawable returns the scripted withdrawable amount.
func (f *fakeMover) Withdrawable(context.Context, string, int16) (model.Amount, error) {
	return f.withdrawable, nil
}

// fakeProvisioner returns the customer's already-created wallet and venue account.
type fakeProvisioner struct {
	db bun.IDB
	cw model.CustomerWallet
}

// EnsureCustomerReady reads the customer's wallet and current venue account.
func (p fakeProvisioner) EnsureCustomerReady(ctx context.Context, appID int, customerID uuid.UUID) (provisioning.Ready, error) {
	var va model.VenueAccount
	err := p.db.NewSelect().Model(&va).Where("app_id = ?", appID).Where("customer_id = ?", customerID).Where("venue = 'hyperliquid'").Scan(ctx)
	return provisioning.Ready{Wallet: p.cw, VenueAccount: va}, err
}

// env is one test database with a funded business, a customer ready to trade and a HyperCore till.
type env struct {
	d        testdb.DB
	assets   testdb.Assets
	app      model.App
	customer model.Customer
	venue    model.VenueAccount
	treasury model.LedgerAccount
	mover    *fakeMover
	svc      *allocation.Service
	worker   *movement.Worker
}

// setup builds an env whose treasury holds funded base units and whose Hyperliquid is a scripted fakeMover.
func setup(t *testing.T, funded int64) env {
	t.Helper()
	mover := &fakeMover{withdrawable: model.NewAmount(1_000 * usdc)}
	e := setupWith(t, funded, mover)
	e.mover = mover
	return e
}

// setupWith builds an env whose treasury holds funded base units, sending through the given mover.
func setupWith(t *testing.T, funded int64, mover movement.Mover) env {
	t.Helper()
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	staff := testdb.PlatformUser(t, d.Admin, "engineer")
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(funded))
	source := insertTill(t, d.Admin, testdb.ChainBase, "0x00000000000000000000000000000000000000b1", "privy-base-till")
	till := insertTill(t, d.Admin, testdb.ChainHyperCore, "0x00000000000000000000000000000000000000c1", "privy-core-till")
	rule := model.TillFloatRule{
		TillWalletID: till.ID, ChainID: testdb.ChainHyperCore, AssetID: assets.USDCHyperCore,
		SourceWalletID: source.ID, LowWater: model.NewAmount(1), Target: model.NewAmount(2), ChangedBy: staff.ID,
	}
	_, err := d.Admin.NewInsert().Model(&rule).Exec(ctx)
	require.NoError(t, err)
	seedTill(t, d, till, assets.USDCHyperCore, 1_000*usdc)
	address := "0x" + strings.Repeat("ab", 20)
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "privy-" + customer.ID.String(), ChainFamily: "evm", Address: address}
	_, err = d.Admin.NewInsert().Model(&cw).Returning("*").Exec(ctx)
	require.NoError(t, err)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: address}
	_, err = d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
	require.NoError(t, err)
	svc := allocation.NewService(d.App.DB, fakeProvisioner{db: d.App, cw: cw}, mover, allocation.Options{})
	worker := movement.NewWorker(d.App.DB, mover, signing.NewGate(nil), allocation.Completers(), zap.NewNop())
	return env{d: d, assets: assets, app: app, customer: customer, venue: va, treasury: treasury, svc: svc, worker: worker}
}

// insertTill adds an active Privy till on a chain.
func insertTill(t *testing.T, db bun.IDB, chain, address, privyID string) model.PlatformWallet {
	t.Helper()
	w := model.PlatformWallet{
		Role: "till", ChainID: chain, Custody: "privy", Label: chain + " till", Address: &address,
		PrivyWalletID: &privyID, Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := db.NewInsert().Model(&w).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return w
}

// seedTill puts coins in the till on the ledger the way staff would: our own money, as equity.
func seedTill(t *testing.T, d testdb.DB, till model.PlatformWallet, assetID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assetID, PlatformWalletID: &till.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// request builds an allocation or deallocation request for the env's customer.
func (e env) request(key string, amount int64) allocation.Request {
	return allocation.Request{
		AppID: e.app.AppID, CustomerID: e.customer.ID, Amount: model.NewAmount(amount), IdempotencyKey: key,
		Actor: audit.Actor{Type: audit.ActorAPIKey, ID: "test-key"},
	}
}

// balance returns the customer's allocated and venue balances.
func (e env) balance(t *testing.T) allocation.Balance {
	t.Helper()
	b, err := e.svc.CustomerBalance(context.Background(), e.app.AppID, e.customer.ID)
	require.NoError(t, err)
	return b
}

// treasuryBalance returns the business treasury balance.
func (e env) treasuryBalance(t *testing.T) string {
	t.Helper()
	b, err := ledger.Balance(context.Background(), e.d.App, e.treasury.ID)
	require.NoError(t, err)
	return b.String()
}

// movementStatus returns a movement's status and how many leg attempts it has.
func (e env) movementStatus(t *testing.T, id uuid.UUID) (string, int) {
	t.Helper()
	m, legs, err := movement.Get(context.Background(), e.d.App, e.app.AppID, id)
	require.NoError(t, err)
	return m.Status, len(legs)
}

// count returns how many rows of a table match a condition.
func (e env) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	n, err := e.d.Admin.NewSelect().Table(table).Where(where, args...).Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// activate marks the customer's venue account as already funded once, so no activation fee applies.
func (e env) activate(t *testing.T) {
	t.Helper()
	_, err := e.d.Admin.NewUpdate().Model((*model.VenueAccount)(nil)).Set("activated_at = now()").
		Where("app_id = ?", e.app.AppID).Where("id = ?", e.venue.ID).Exec(context.Background())
	require.NoError(t, err)
}

// TestAllocationCompletes funds a customer, replays the request, runs the worker and checks every balance.
func TestAllocationCompletes(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	m, created, err := e.svc.Allocate(ctx, e.request("k1", 5*usdc))
	require.NoError(t, err)
	require.True(t, created)
	again, created, err := e.svc.Allocate(ctx, e.request("k1", 5*usdc))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, m.ID, again.ID)
	_, _, err = e.svc.Allocate(ctx, e.request("k1", 6*usdc))
	require.ErrorIs(t, err, ledger.ErrKeyReused)
	require.Equal(t, "94000000", e.treasuryBalance(t))

	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	status, legs := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 1, legs)
	require.Len(t, e.mover.sends, 1)
	b := e.balance(t)
	require.Equal(t, "5000000", b.Allocated.String())
	require.Equal(t, "4000000", b.Venue.String())
	stranger := uuid.New()
	many, err := e.svc.CustomerBalances(ctx, e.app.AppID, []uuid.UUID{stranger, e.customer.ID})
	require.NoError(t, err)
	require.Equal(t, []allocation.Balance{{CustomerID: stranger, Allocated: model.NewAmount(0), Venue: model.NewAmount(0)}, b}, many)
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicAllocationCompleted))
	require.Equal(t, 1, e.count(t, "provider_call", "status = 'succeeded'"))

	second, _, err := e.svc.Allocate(ctx, e.request("k2", 2*usdc))
	require.NoError(t, err)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	status, _ = e.movementStatus(t, second.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, "92000000", e.treasuryBalance(t))
	require.Equal(t, 1, e.count(t, "ledger_transaction", "kind = ?", ledger.KindActivationFee))
	testdb.LedgerBalanced(t, e.d)
}

// TestShortTreasuryAnswers402 refuses an allocation the treasury cannot cover and writes nothing.
func TestShortTreasuryAnswers402(t *testing.T) {
	e := setup(t, 2*usdc)
	_, _, err := e.svc.Allocate(context.Background(), e.request("short", 5*usdc))
	var he *httperror.Error
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusPaymentRequired, he.Status)
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	require.Equal(t, 0, e.count(t, "movement", "true"))
	_, _, err = e.svc.Allocate(context.Background(), e.request("tiny", usdc/2))
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusUnprocessableEntity, he.Status)
	testdb.LedgerBalanced(t, e.d)
}

// TestParallelAllocationsNeverOverdraw runs 50 allocations at once against a treasury that covers 40.
func TestParallelAllocationsNeverOverdraw(t *testing.T) {
	e := setup(t, 40*usdc)
	e.activate(t)
	var ok, short atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := e.svc.Allocate(context.Background(), e.request("par-"+string(rune('A'+i/26))+string(rune('a'+i%26)), usdc))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ledger.ErrInsufficientFunds):
				short.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(40), ok.Load())
	require.Equal(t, int32(10), short.Load())
	require.Equal(t, "0", e.treasuryBalance(t))
	require.Equal(t, 40, e.count(t, "movement", "kind = ?", movement.KindFundCustomer))
	testdb.LedgerBalanced(t, e.d)
}

// TestUnknownOutcomeRerunSendsOnce loses the answer to a send that landed, then reruns the worker.
func TestUnknownOutcomeRerunSendsOnce(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	e.mover.outcomes = []error{errors.Join(venue.ErrUnconfirmed, errors.New("landed, answer lost"))}
	m, _, err := e.svc.Allocate(ctx, e.request("crash", 3*usdc))
	require.NoError(t, err)
	require.NoError(t, e.worker.Process(ctx, m.ID))
	status, _ := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusInProgress, status)
	for range 3 {
		require.NoError(t, e.worker.Process(ctx, m.ID))
	}
	status, legs := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 1, legs)
	require.Len(t, e.mover.sends, 1)
	require.Equal(t, 1, e.count(t, "ledger_transaction", "kind = ? and movement_id = ?", ledger.KindFundCustomer, m.ID))

	e.mover.outcomes = []error{venue.ErrUnconfirmed}
	lost, _, err := e.svc.Allocate(ctx, e.request("lost", usdc))
	require.NoError(t, err)
	require.NoError(t, e.worker.Process(ctx, lost.ID))
	e.mover.landed = map[int64]bool{}
	require.NoError(t, e.worker.Process(ctx, lost.ID))
	require.Len(t, e.mover.sends, 2)
	e.worker.WithSendLease(0)
	require.NoError(t, e.worker.Process(ctx, lost.ID))
	require.Len(t, e.mover.sends, 3)
	require.Equal(t, e.mover.sends[1], e.mover.sends[2])
	status, legs = e.movementStatus(t, lost.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 1, legs)
	testdb.LedgerBalanced(t, e.d)
}

// TestRefusedSendGivesMoneyBack fails a send outright and checks the customer's balance returns to the treasury.
func TestRefusedSendGivesMoneyBack(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.mover.outcomes = []error{errors.New("insufficient balance")}
	m, _, err := e.svc.Allocate(ctx, e.request("refused", 5*usdc))
	require.NoError(t, err)
	require.Error(t, e.worker.Process(ctx, m.ID))
	require.NoError(t, e.worker.Process(ctx, m.ID))
	status, _ := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusFailed, status)
	require.Equal(t, "0", e.balance(t).Allocated.String())
	require.Equal(t, "99000000", e.treasuryBalance(t))
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicAllocationFailed))
	testdb.LedgerBalanced(t, e.d)
}

// TestDeallocation takes money back after a funding and refuses more than is withdrawable.
func TestDeallocation(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	_, _, err := e.svc.Allocate(ctx, e.request("fund", 5*usdc))
	require.NoError(t, err)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)

	back, created, err := e.svc.Deallocate(ctx, e.request("back", 2*usdc))
	require.NoError(t, err)
	require.True(t, created)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	status, _ := e.movementStatus(t, back.ID)
	require.Equal(t, movement.StatusCompleted, status)
	b := e.balance(t)
	require.Equal(t, "3000000", b.Allocated.String())
	require.Equal(t, "3000000", b.Venue.String())
	require.Equal(t, "97000000", e.treasuryBalance(t))
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationCompleted))

	e.mover.withdrawable = model.NewAmount(usdc)
	_, _, err = e.svc.Deallocate(ctx, e.request("too-much", 2*usdc))
	var he *httperror.Error
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusUnprocessableEntity, he.Status)
	testdb.LedgerBalanced(t, e.d)
}

// fakeAlerts counts the refused movements staff were told about.
type fakeAlerts struct {
	mu   sync.Mutex
	seen []movement.Refusal
}

// LedgerRefused records the refusal.
func (f *fakeAlerts) LedgerRefused(_ context.Context, r movement.Refusal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, r)
	return nil
}

// TestStuckReturnClosesOnce fails a return whose refund the spent treasury cannot cover, and checks it closes once.
func TestStuckReturnClosesOnce(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 10*usdc)
	e.activate(t)
	alerts := &fakeAlerts{}
	e.worker.WithAlerter(alerts)
	_, _, err := e.svc.Allocate(ctx, e.request("fund", 5*usdc))
	require.NoError(t, err)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	back, _, err := e.svc.Deallocate(ctx, e.request("back", 2*usdc))
	require.NoError(t, err)
	_, _, err = e.svc.Allocate(ctx, e.request("spend", 7*usdc))
	require.NoError(t, err)
	e.mover.outcomes = []error{errors.New("venue said no")}
	require.Error(t, e.worker.Process(ctx, back.ID))
	for range 3 {
		require.NoError(t, e.worker.Process(ctx, back.ID))
	}
	m, _, err := movement.Get(ctx, e.d.App, e.app.AppID, back.ID)
	require.NoError(t, err)
	require.Equal(t, movement.StatusFailed, m.Status)
	require.Equal(t, "ledger_refused", *m.FailureCode)
	require.Len(t, alerts.seen, 1)
	require.Equal(t, 1, e.count(t, "audit_event", "action = ?", "movement.ledger_refused"))
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationFailed))
	require.Equal(t, 0, e.count(t, "ledger_transaction", "kind = ? and idempotency_key like ?", ledger.KindAllocate, "%"+back.ID.String()+"%"))
	testdb.LedgerBalanced(t, e.d)
}

// TestFailedReturnEmitsWebhook fails a return outright and checks the allocation comes back with deallocation.failed.
func TestFailedReturnEmitsWebhook(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	_, _, err := e.svc.Allocate(ctx, e.request("fund", 5*usdc))
	require.NoError(t, err)
	_, err = e.worker.RunOnce(ctx)
	require.NoError(t, err)
	back, _, err := e.svc.Deallocate(ctx, e.request("back", 2*usdc))
	require.NoError(t, err)
	e.mover.outcomes = []error{errors.New("venue said no")}
	require.Error(t, e.worker.Process(ctx, back.ID))
	status, _ := e.movementStatus(t, back.ID)
	require.Equal(t, movement.StatusFailed, status)
	require.Equal(t, "5000000", e.balance(t).Allocated.String())
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationFailed))
	testdb.LedgerBalanced(t, e.d)
}

// TestReplicasSendOnce runs five workers at once, as five replicas would, and checks each movement is sent and posted once.
func TestReplicasSendOnce(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	for _, key := range []string{"r1", "r2", "r3"} {
		_, _, err := e.svc.Allocate(ctx, e.request(key, usdc))
		require.NoError(t, err)
	}
	replicas := make([]*movement.Worker, 5)
	for i := range replicas {
		replicas[i] = movement.NewWorker(e.d.App.DB, e.mover, signing.NewGate(nil), allocation.Completers(), zap.NewNop())
	}
	for range 3 {
		var wg sync.WaitGroup
		for _, w := range replicas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := w.RunOnce(ctx)
				require.NoError(t, err)
			}()
		}
		wg.Wait()
	}
	require.Len(t, e.mover.sends, 3)
	require.Equal(t, 3, e.count(t, "movement", "status = ?", movement.StatusCompleted))
	require.Equal(t, 3, e.count(t, "movement_leg", "true"))
	require.Equal(t, 3, e.count(t, "ledger_transaction", "kind = ?", ledger.KindFundCustomer))
	require.Equal(t, 3, e.count(t, "outbox", "topic = ?", allocation.TopicAllocationCompleted))
	testdb.LedgerBalanced(t, e.d)
}

// TestSameKeyFromReplicas sends one allocation from five replicas at once and checks it is written once.
func TestSameKeyFromReplicas(t *testing.T) {
	e := setup(t, 100*usdc)
	e.activate(t)
	ids := make([]uuid.UUID, 5)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, _, err := e.svc.Allocate(context.Background(), e.request("same", 2*usdc))
			require.NoError(t, err)
			ids[i] = m.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	require.Equal(t, 1, e.count(t, "movement", "true"))
	require.Equal(t, 1, e.count(t, "ledger_transaction", "kind = ?", ledger.KindAllocate))
	require.Equal(t, "98000000", e.treasuryBalance(t))
	testdb.LedgerBalanced(t, e.d)
}

// TestRoutes drives the allocation and balance routes over HTTP with a fixed live caller, and checks publishable and test keys may not allocate.
func TestRoutes(t *testing.T) {
	e := setup(t, 100*usdc)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	deps := httpapi.Deps{DB: e.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
	caller := func(*gin.Context) (movement.Caller, error) {
		return movement.Caller{AppID: e.app.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: "k"}}, nil
	}
	key := kitkey.Row{AppID: e.app.AppID, Kind: kitkey.KindSecret, KeyID: "uf_sk_live_abcdefghijklmnop", Scopes: []string{kitkey.ScopeAllocationsWrite, kitkey.ScopeTreasuryRead}}
	allocation.Module(e.svc, caller, nil)(deps, httpapi.Routes{API: r.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key})), Internal: r.Group("/internal/v1")})
	public := gin.New()
	allocation.Module(e.svc, caller, nil)(deps, httpapi.Routes{API: public.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: kitkey.Row{Kind: kitkey.KindPublishable, Scopes: kitkey.Scopes}})), Internal: public.Group("/internal/v1")})
	testKey := key
	testKey.KeyID = "uf_sk_test_abcdefghijklmnop"
	tester := gin.New()
	allocation.Module(e.svc, caller, nil)(deps, httpapi.Routes{API: tester.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: testKey})), Internal: tester.Group("/internal/v1")})
	path := "/v1/customers/" + e.customer.ID.String()
	send := func(method, url, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	refused := httptest.NewRecorder()
	public.ServeHTTP(refused, httptest.NewRequest(http.MethodPost, path+"/allocations", strings.NewReader(`{"amount":"2000000"}`)))
	require.Equal(t, http.StatusForbidden, refused.Code)
	for _, action := range []string{"/allocations", "/deallocations"} {
		refused = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path+action, strings.NewReader(`{"amount":"2000000"}`))
		req.Header.Set("Idempotency-Key", "t-"+action)
		tester.ServeHTTP(refused, req)
		require.Equal(t, http.StatusForbidden, refused.Code, action)
		require.Contains(t, refused.Body.String(), kitkey.CodeTestKeyReadOnly, action)
	}
	read := httptest.NewRecorder()
	tester.ServeHTTP(read, httptest.NewRequest(http.MethodGet, path+"/balance", nil))
	require.Equal(t, http.StatusOK, read.Code, "a test key may still read")
	require.Contains(t, read.Body.String(), `"allocated":"0"`, "the refused test key allocated nothing")
	require.Equal(t, http.StatusBadRequest, send(http.MethodPost, path+"/allocations", "", `{"amount":"2000000"}`).Code)
	require.Equal(t, http.StatusCreated, send(http.MethodPost, path+"/allocations", "h1", `{"amount":"2000000"}`).Code)
	require.Equal(t, http.StatusOK, send(http.MethodPost, path+"/allocations", "h1", `{"amount":"2000000"}`).Code)
	require.Equal(t, http.StatusPaymentRequired, send(http.MethodPost, path+"/allocations", "h2", `{"amount":"999000000"}`).Code)
	w := send(http.MethodGet, path+"/balance", "", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"allocated":"2000000"`)
	require.Equal(t, http.StatusNotFound, send(http.MethodGet, "/v1/customers/"+uuid.NewString()+"/balance", "", "").Code)
	testdb.LedgerBalanced(t, e.d)
}

// TestNoTillAnswers503ThenReplays checks a write with no active till answers 503 not_configured with a plain message, stores nothing for the key, and the same key succeeds once the till is active.
func TestNoTillAnswers503ThenReplays(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	_, err := e.d.Admin.NewUpdate().Table("platform_wallet").Set("status = 'paused'").Set("paused_reason = 'test'").Where("chain_id = ?", testdb.ChainHyperCore).Exec(ctx)
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	deps := httpapi.Deps{DB: e.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
	caller := func(*gin.Context) (movement.Caller, error) {
		return movement.Caller{AppID: e.app.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: "k"}}, nil
	}
	key := kitkey.Row{AppID: e.app.AppID, Kind: kitkey.KindSecret, KeyID: "uf_sk_live_abcdefghijklmnop", Scopes: []string{kitkey.ScopeAllocationsWrite}}
	allocation.Module(e.svc, caller, middleware.Idempotency(time.Hour))(deps, httpapi.Routes{API: r.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key})), Internal: r.Group("/internal/v1")})
	send := func(action string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/customers/"+e.customer.ID.String()+action, strings.NewReader(`{"amount":"2000000"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "setup"+action)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	for _, action := range []string{"/allocations", "/deallocations"} {
		w := send(action)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, action)
		require.Contains(t, w.Body.String(), `"code":"`+httpapi.CodeNotConfigured+`"`, action)
		require.Contains(t, w.Body.String(), "platform wallets for this chain are not set up", action)
		require.NotContains(t, w.Body.String(), "till", action)
	}
	_, err = e.d.Admin.NewUpdate().Table("platform_wallet").Set("status = 'active'").Set("paused_reason = null").Where("chain_id = ?", testdb.ChainHyperCore).Exec(ctx)
	require.NoError(t, err)
	w := send("/allocations")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Empty(t, w.Header().Get(middleware.IdempotencyReplayedHeader))
	testdb.LedgerBalanced(t, e.d)
}

// TestShortTreasuryIsCheckedAgain checks a 402 for a short treasury is marked transient and kept for no key, so the same key allocates once the treasury is funded and then replays.
func TestShortTreasuryIsCheckedAgain(t *testing.T) {
	e := setup(t, 1*usdc)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	deps := httpapi.Deps{DB: e.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
	caller := func(*gin.Context) (movement.Caller, error) {
		return movement.Caller{AppID: e.app.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: "k"}}, nil
	}
	key := kitkey.Row{AppID: e.app.AppID, Kind: kitkey.KindSecret, KeyID: "uf_sk_live_abcdefghijklmnop", Scopes: []string{kitkey.ScopeAllocationsWrite}}
	allocation.Module(e.svc, caller, middleware.Idempotency(time.Hour))(deps, httpapi.Routes{API: r.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key})), Internal: r.Group("/internal/v1")})
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/customers/"+e.customer.ID.String()+"/allocations", strings.NewReader(`{"amount":"2000000"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "short")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	short := send()
	require.Equal(t, http.StatusPaymentRequired, short.Code, short.Body.String())
	require.Contains(t, short.Body.String(), `"code":"`+httpapi.CodeInsufficientFunds+`"`)
	require.True(t, httperror.IsTransient(short.Header()))
	testdb.FundTreasury(t, e.d, e.app, e.assets.USDCBase, model.NewAmount(100*usdc))
	placed := send()
	require.Equal(t, http.StatusCreated, placed.Code, placed.Body.String())
	require.Empty(t, placed.Header().Get(middleware.IdempotencyReplayedHeader))
	replayed := send()
	require.Equal(t, "true", replayed.Header().Get(middleware.IdempotencyReplayedHeader))
	require.Equal(t, placed.Body.String(), replayed.Body.String())
	testdb.LedgerBalanced(t, e.d)
}

// TestBusySignerRetries keeps an allocation open while Privy is busy and sends it once Privy answers, but fails it on a refusal.
func TestBusySignerRetries(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	e.worker.WithSendLease(0)
	busy := &movement.SignError{Err: &privy.APIError{StatusCode: http.StatusServiceUnavailable}}
	e.mover.outcomes = []error{busy}
	m, _, err := e.svc.Allocate(ctx, e.request("busy", 3*usdc))
	require.NoError(t, err)
	require.ErrorIs(t, e.worker.Process(ctx, m.ID), privy.ErrServer)
	status, _ := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusInProgress, status)
	require.Equal(t, "3000000", e.balance(t).Allocated.String())
	require.NoError(t, e.worker.Process(ctx, m.ID))
	status, legs := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 1, legs)
	require.Equal(t, e.mover.sends[0], e.mover.sends[1])

	e.mover.outcomes = []error{&movement.SignError{Err: &privy.APIError{StatusCode: http.StatusBadRequest}}}
	refused, _, err := e.svc.Allocate(ctx, e.request("refused", usdc))
	require.NoError(t, err)
	require.Error(t, e.worker.Process(ctx, refused.ID))
	status, _ = e.movementStatus(t, refused.ID)
	require.Equal(t, movement.StatusFailed, status)
	testdb.LedgerBalanced(t, e.d)
}

// TestPausedAppNeverResends pauses the business after a send whose outcome was lost, and checks the resend is never signed.
func TestPausedAppNeverResends(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	e.activate(t)
	e.worker.WithSendLease(0)
	e.mover.outcomes = []error{venue.ErrUnconfirmed}
	m, _, err := e.svc.Allocate(ctx, e.request("paused", usdc))
	require.NoError(t, err)
	require.NoError(t, e.worker.Process(ctx, m.ID))
	e.mover.landed = map[int64]bool{}
	_, err = e.d.Admin.NewUpdate().Model((*model.App)(nil)).Set("signing_paused_at = now()").Set("signing_paused_actor_type = 'system'").Set("signing_paused_reason = 'test'").Where("app_id = ?", e.app.AppID).Exec(ctx)
	require.NoError(t, err)
	for range 2 {
		require.ErrorIs(t, e.worker.Process(ctx, m.ID), signing.ErrSigningPaused)
	}
	require.Len(t, e.mover.sends, 1)
	status, _ := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusInProgress, status)
}

// coreLedger is a fake HyperCore: usdSends land at once as ledger updates, and it knows every account's balance.
type coreLedger struct {
	mu        sync.Mutex
	withNonce bool
	updates   []hyperliquid.LedgerUpdate
	balances  map[string]model.Amount
}

// UsdSend records the send as a ledger update and moves the balance.
func (c *coreLedger) UsdSend(_ context.Context, from, to string, amount model.Amount, decimals int16, nonce int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delta := map[string]any{"type": "send", "user": from, "destination": to, "token": "USDC", "amount": model.FormatUnits(amount, decimals)}
	if c.withNonce {
		delta["nonce"] = nonce
	}
	raw, err := json.Marshal(delta)
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("0x%064x", len(c.updates)+1)
	c.updates = append(c.updates, hyperliquid.LedgerUpdate{Time: time.Now().UnixMilli(), Hash: hash, Delta: raw})
	from, to = strings.ToLower(from), strings.ToLower(to)
	c.balances[from] = c.balances[from].Sub(amount)
	c.balances[to] = c.balances[to].Add(amount)
	return nil
}

// Landed never finds a send, since every send here answers at once.
func (c *coreLedger) Landed(context.Context, string, string, model.Amount, int16, int64, time.Time) (string, bool, error) {
	return "", false, nil
}

// Withdrawable returns the account's balance.
func (c *coreLedger) Withdrawable(_ context.Context, account string, _ int16) (model.Amount, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.balances[strings.ToLower(account)], nil
}

// LedgerUpdates returns the sends from or to the account inside the time window.
func (c *coreLedger) LedgerUpdates(_ context.Context, account string, start, end time.Time) ([]hyperliquid.LedgerUpdate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []hyperliquid.LedgerUpdate
	for _, u := range c.updates {
		var d struct{ User, Destination string }
		if err := json.Unmarshal(u.Delta, &d); err != nil {
			return nil, err
		}
		inWindow := u.Time >= start.UnixMilli() && u.Time <= end.UnixMilli()
		if inWindow && (strings.EqualFold(d.User, account) || strings.EqualFold(d.Destination, account)) {
			out = append(out, u)
		}
	}
	return out, nil
}

// Read returns the holding's balance on the fake HyperCore.
func (c *coreLedger) Read(_ context.Context, h reconcile.Holding) (reconcile.Reading, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return reconcile.Reading{Amount: c.balances[strings.ToLower(*h.Address)], Block: time.Now().UnixMilli()}, nil
}

// quietAlerts drops reconciliation alerts; the test reads the run's status instead.
type quietAlerts struct{}

// Mismatch ignores the alert.
func (quietAlerts) Mismatch(context.Context, reconcile.Alert) error { return nil }

// TestHyperCoreReaderMatchesOwnSends allocates and deallocates with the HyperCore reader running, with and without a nonce in Hyperliquid's updates.
func TestHyperCoreReaderMatchesOwnSends(t *testing.T) {
	for _, withNonce := range []bool{true, false} {
		t.Run(fmt.Sprintf("nonce=%t", withNonce), func(t *testing.T) {
			ctx := context.Background()
			core := &coreLedger{withNonce: withNonce, balances: map[string]model.Amount{
				"0x00000000000000000000000000000000000000c1": model.NewAmount(1_000 * usdc),
			}}
			e := setupWith(t, 100*usdc, core)
			e.activate(t)
			_, _, err := e.svc.Allocate(ctx, e.request("fund", 5*usdc))
			require.NoError(t, err)
			_, err = e.worker.RunOnce(ctx)
			require.NoError(t, err)
			_, _, err = e.svc.Deallocate(ctx, e.request("back", 2*usdc))
			require.NoError(t, err)
			_, err = e.worker.RunOnce(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, e.count(t, "movement", "status = ?", movement.StatusCompleted))

			var asset model.Asset
			require.NoError(t, e.d.Admin.NewSelect().Model(&asset).Where("chain_id = ?", testdb.ChainHyperCore).Where("unit = 'USDC'").Scan(ctx))
			later := func() time.Time { return time.Now().Add(time.Hour) }
			source := chainreader.NewHyperCoreSource(core, *asset.ContractAddress, asset.Decimals, later)
			cfg := chainreader.Config{ChainID: testdb.ChainHyperCore, StartBlock: 1, BatchSize: 1 << 50}
			reader := chainreader.New(e.d.App.DB, source, deposit.NewProcessor(nil, zap.NewNop()), cfg, zap.NewNop())
			require.NoError(t, reader.Scan(ctx))
			require.NoError(t, reader.Scan(ctx))

			require.Equal(t, 2, e.count(t, "onchain_transfer", "attribution = 'matched' and movement_leg_id is not null"))
			require.Equal(t, 0, e.count(t, "onchain_transfer", "attribution <> 'matched'"))
			require.Equal(t, 0, e.count(t, "ledger_transaction", "kind = ?", ledger.KindUnattributedReceipt))
			testdb.LedgerBalanced(t, e.d)
			readers := map[string]reconcile.BalanceReader{testdb.ChainHyperCore: core}
			run, err := reconcile.New(e.d.Reconciler.DB, e.d.Platform, readers, quietAlerts{}, zap.NewNop()).
				Run(ctx, reconcile.Scope{Kind: reconcile.ScopeChain, Ref: testdb.ChainHyperCore})
			require.NoError(t, err)
			require.Equal(t, reconcile.RunBalanced, run.Status)
		})
	}
}

// solanaFloat is the SOL, in lamports, the Solana tests top customers up to.
const solanaFloat = 10_000_000

// solanaFee is the lamports the fake chain says a transaction's fee payer spent on fees and rent.
const solanaFee = 2_044_280

// signingPrivy is a fake Privy that signs Solana transactions with made-up signatures and refuses everything else.
type signingPrivy struct{}

// EthSignTransaction refuses: the Solana tests sign nothing on EVM.
func (signingPrivy) EthSignTransaction(context.Context, string, string, privy.EthTransaction) (string, error) {
	return "", errors.New("not used")
}

// EthSignTypedDataV4 refuses: the Solana tests sign no typed data.
func (signingPrivy) EthSignTypedDataV4(context.Context, string, string, privy.TypedData) (string, error) {
	return "", errors.New("not used")
}

// SolanaSignTransaction fills every signature slot with random bytes, as if each signer had signed.
func (signingPrivy) SolanaSignTransaction(_ context.Context, _, _, txBase64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(txBase64)
	if err != nil {
		return "", err
	}
	tx, err := sol.TransactionFromBytes(raw)
	if err != nil {
		return "", err
	}
	tx.Signatures = make([]sol.Signature, tx.Message.Header.NumRequiredSignatures)
	for i := range tx.Signatures {
		_, _ = rand.Read(tx.Signatures[i][:])
	}
	out, err := tx.MarshalBinary()
	return base64.StdEncoding.EncodeToString(out), err
}

// fakeSolana is a Solana chain kept in memory: token balances by account, SOL by address, sent transactions and scripted outcomes.
type fakeSolana struct {
	mu       sync.Mutex
	tokens   map[string]*big.Int
	lamports map[string]uint64
	sent     map[string]*sol.Transaction
	landed   map[string]bool
	settled  map[string]error
	sends    []*sol.Transaction
	outcomes []error
	height   uint64
}

// newFakeSolana returns an empty fake chain.
func newFakeSolana() *fakeSolana {
	return &fakeSolana{tokens: map[string]*big.Int{}, lamports: map[string]uint64{}, sent: map[string]*sol.Transaction{}, landed: map[string]bool{}, settled: map[string]error{}, height: 100}
}

// TokenBalance returns a token account's balance, zero when it does not exist.
func (f *fakeSolana) TokenBalance(_ context.Context, account string) (*big.Int, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.tokens[account]; ok {
		return new(big.Int).Set(b), 1, nil
	}
	return new(big.Int), 1, nil
}

// Lamports returns the SOL an address holds.
func (f *fakeSolana) Lamports(_ context.Context, address string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lamports[address], nil
}

// LatestBlockhash returns a fresh random blockhash valid up to the current height plus 150.
func (f *fakeSolana) LatestBlockhash(context.Context) (solana.Blockhash, error) {
	var h sol.Hash
	_, _ = rand.Read(h[:])
	f.mu.Lock()
	defer f.mu.Unlock()
	return solana.Blockhash{Hash: h.String(), LastValidBlockHeight: f.height + 150}, nil
}

// Send records the transaction; it lands or fails when it is confirmed.
func (f *fakeSolana) Send(_ context.Context, signed *sol.Transaction) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sig := signed.Signatures[0].String()
	f.sent[sig] = signed
	f.sends = append(f.sends, signed)
	return sig, nil
}

// Confirm plays the next scripted outcome for a sent transaction, applying it to the balances when it lands.
func (f *fakeSolana) Confirm(_ context.Context, signature string, _ uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if out, ok := f.settled[signature]; ok {
		return out
	}
	tx, ok := f.sent[signature]
	if !ok {
		return solana.ErrBlockhashExpired
	}
	var out error
	if len(f.outcomes) > 0 {
		out, f.outcomes = f.outcomes[0], f.outcomes[1:]
	}
	f.settled[signature] = out
	if out != nil {
		return out
	}
	f.apply(tx)
	f.landed[signature] = true
	return nil
}

// apply moves the USDC and SOL a landed transaction sends.
func (f *fakeSolana) apply(tx *sol.Transaction) {
	for _, ix := range tx.Message.Instructions {
		accounts, _ := ix.ResolveInstructionAccounts(&tx.Message)
		program := tx.Message.AccountKeys[ix.ProgramIDIndex]
		switch {
		case program.Equals(sol.TokenProgramID) && ix.Data[0] == 12:
			amount := new(big.Int).SetUint64(binary.LittleEndian.Uint64(ix.Data[1:9]))
			from, to := accounts[0].PublicKey.String(), accounts[2].PublicKey.String()
			if f.tokens[to] == nil {
				f.tokens[to] = new(big.Int)
			}
			f.tokens[from] = new(big.Int).Sub(f.tokens[from], amount)
			f.tokens[to].Add(f.tokens[to], amount)
		case program.Equals(sol.SystemProgramID):
			n := binary.LittleEndian.Uint64(ix.Data[4:12])
			f.lamports[accounts[0].PublicKey.String()] -= n
			f.lamports[accounts[1].PublicKey.String()] += n
		}
	}
}

// FeePayerSpent returns the fixed fee plus any SOL the transaction sent from its fee payer.
func (f *fakeSolana) FeePayerSpent(_ context.Context, signature string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tx := f.sent[signature]
	spent := uint64(solanaFee)
	for _, ix := range tx.Message.Instructions {
		if tx.Message.AccountKeys[ix.ProgramIDIndex].Equals(sol.SystemProgramID) {
			spent += binary.LittleEndian.Uint64(ix.Data[4:12])
		}
	}
	return spent, nil
}

// setUSDC sets what an owner's USDC token account holds.
func (f *fakeSolana) setUSDC(owner, mint string, amount int64) {
	ata, _ := solana.FindATA(owner, mint, sol.TokenProgramID.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[ata] = big.NewInt(amount)
}

// usdc returns what an owner's USDC token account holds.
func (f *fakeSolana) usdc(t *testing.T, owner, mint string) string {
	t.Helper()
	ata, err := solana.FindATA(owner, mint, sol.TokenProgramID.String())
	require.NoError(t, err)
	b, _, err := f.TokenBalance(context.Background(), ata)
	require.NoError(t, err)
	return b.String()
}

// fakeSolanaProvisioner hands back the customer's Solana wallet, whose venue accounts the test already made.
type fakeSolanaProvisioner struct {
	address string
	calls   *atomic.Int32
}

// EnsureCustomerSolana counts the call and returns the wallet address.
func (p fakeSolanaProvisioner) EnsureCustomerSolana(context.Context, int, uuid.UUID, string) (string, error) {
	p.calls.Add(1)
	return p.address, nil
}

// solEnv is an env with a Solana till, a customer Solana wallet with an account per Solana venue, and a fake chain.
type solEnv struct {
	env
	chain  *fakeSolana
	till   string
	wallet string
	mint   string
	venues map[string]model.VenueAccount
}

// setupSolana builds an env whose Solana till holds 1,000 USDC on chain and on the ledger, signing through the real checks.
func setupSolana(t *testing.T, funded int64) solEnv {
	t.Helper()
	ctx := context.Background()
	e := setup(t, funded)
	staff := testdb.PlatformUser(t, e.d.Admin, "engineer")
	tillKey, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	tillAddress := tillKey.PublicKey().String()
	till := insertTill(t, e.d.Admin, testdb.ChainSolana, tillAddress, "privy-solana-till")
	source := insertTill(t, e.d.Admin, testdb.ChainBase, "0x00000000000000000000000000000000000000b2", "privy-base-till-2")
	rule := model.TillFloatRule{
		TillWalletID: till.ID, ChainID: testdb.ChainSolana, AssetID: e.assets.USDCSolana, SourceWalletID: source.ID,
		LowWater: model.NewAmount(1), Target: model.NewAmount(2), ChangedBy: staff.ID,
	}
	_, err = e.d.Admin.NewInsert().Model(&rule).Exec(ctx)
	require.NoError(t, err)
	seedTill(t, e.d, till, e.assets.USDCSolana, 1_000*usdc)
	var asset model.Asset
	require.NoError(t, e.d.Admin.NewSelect().Model(&asset).Where("id = ?", e.assets.USDCSolana).Scan(ctx))
	customerKey, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	address := customerKey.PublicKey().String()
	cw := model.CustomerWallet{AppID: e.app.AppID, CustomerID: e.customer.ID, PrivyWalletID: "privy-sol-" + e.customer.ID.String(), ChainFamily: "solana", Address: address}
	_, err = e.d.Admin.NewInsert().Model(&cw).Exec(ctx)
	require.NoError(t, err)
	venues := map[string]model.VenueAccount{}
	for _, v := range provisioning.SolanaVenues {
		va := model.VenueAccount{AppID: e.app.AppID, CustomerID: e.customer.ID, Venue: v, AccountAddress: address}
		_, err = e.d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
		require.NoError(t, err)
		venues[v] = va
	}
	chain := newFakeSolana()
	chain.setUSDC(tillAddress, *asset.ContractAddress, 1_000*usdc)
	chain.lamports[tillAddress] = 1_000_000_000
	signer := signing.NewAddressSigner(e.d.App.DB, signingPrivy{}).WithTills(signing.TillRules{SolanaCustomerFloat: solanaFloat}).WithSolanaTokens(chain)
	e.svc = allocation.NewService(e.d.App.DB, fakeProvisioner{db: e.d.App}, e.mover, allocation.Options{
		Solana: fakeSolanaProvisioner{address: address, calls: &atomic.Int32{}}, SolanaTokens: chain,
	})
	e.worker = movement.NewWorker(e.d.App.DB, e.mover, signing.NewGate(nil), allocation.Completers(), zap.NewNop()).
		WithSolana(movement.SolanaOptions{RPC: chain, Signer: signer.Solana(), FloatLamports: solanaFloat})
	return solEnv{env: e, chain: chain, till: tillAddress, wallet: address, mint: *asset.ContractAddress, venues: venues}
}

// solRequest builds a request for one of the env customer's Solana venues.
func (e solEnv) solRequest(key, venue string, amount int64) allocation.Request {
	r := e.request(key, amount)
	r.Venue = venue
	return r
}

// run passes the worker over open movements twice.
func (e solEnv) run(t *testing.T) {
	t.Helper()
	for range 2 {
		_, err := e.worker.RunOnce(context.Background())
		require.NoError(t, err)
	}
}

// TestSolanaAllocationCompletes funds a customer on Jupiter from the Solana till with the SOL float, replays it, and
// funds again without topping up SOL that is already there; an expired blockhash is dropped and tried again.
func TestSolanaAllocationCompletes(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	m, created, err := e.svc.Allocate(ctx, e.solRequest("s1", provisioning.VenueJupiter, 5*usdc))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, transit.RouteSameChain, m.Route)
	again, created, err := e.svc.Allocate(ctx, e.solRequest("s1", provisioning.VenueJupiter, 5*usdc))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, m.ID, again.ID)
	_, _, err = e.svc.Allocate(ctx, e.solRequest("s1", provisioning.VenuePhoenix, 5*usdc))
	require.ErrorIs(t, err, ledger.ErrKeyReused, "the same key for another venue is a different request")

	e.chain.outcomes = []error{solana.ErrBlockhashExpired}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { _, _ = e.worker.RunOnce(ctx) })
	}
	wg.Wait()
	e.run(t)
	status, legs := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 2, legs, "the expired attempt is dropped and one more is made")
	require.Len(t, e.chain.landed, 1)
	require.Equal(t, "5000000", e.chain.usdc(t, e.wallet, e.mint))
	require.Equal(t, "995000000", e.chain.usdc(t, e.till, e.mint))
	require.Equal(t, uint64(solanaFloat), e.chain.lamports[e.wallet])
	var leg model.MovementLeg
	require.NoError(t, e.d.Admin.NewSelect().Model(&leg).Where("movement_id = ?", m.ID).Where("status = 'confirmed'").Scan(ctx))
	require.Equal(t, fmt.Sprint(solanaFee+solanaFloat), leg.FeeAmount.String(), "fees, rent and the float are the leg's gas")
	require.Equal(t, e.assets.SOLSolana, *leg.FeeAssetID)
	require.Equal(t, 1, e.count(t, "movement_leg", "movement_id = ? and status = 'dropped'", m.ID))

	b := e.balance(t)
	require.Equal(t, "5000000", b.Allocated.String())
	require.Equal(t, "5000000", b.Venue.String(), "no activation fee on Solana")
	require.Equal(t, "95000000", e.treasuryBalance(t))
	require.Equal(t, 0, e.count(t, "ledger_transaction", "kind = ?", ledger.KindFeeCharge))
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicAllocationCompleted))
	require.Equal(t, 2, e.count(t, "signature_record", "wallet_address = ? and outcome = 'signed'", e.till), "three replicas sign each attempt once: the dropped one and the one that landed")

	second, _, err := e.svc.Allocate(ctx, e.solRequest("s2", provisioning.VenueJupiter, 2*usdc))
	require.NoError(t, err)
	e.run(t)
	status, _ = e.movementStatus(t, second.ID)
	require.Equal(t, movement.StatusCompleted, status)
	last := e.chain.sends[len(e.chain.sends)-1]
	require.Len(t, last.Message.Instructions, 2, "the float is already there, so no SOL is sent")
	require.Equal(t, uint64(solanaFloat), e.chain.lamports[e.wallet])
	require.Equal(t, "7000000", e.chain.usdc(t, e.wallet, e.mint))
	testdb.LedgerBalanced(t, e.d)
}

// TestSolanaAllocationFailsGivesBack gives the customer's balance back to the treasury when the funding fails on chain.
func TestSolanaAllocationFailsGivesBack(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	e.chain.outcomes = []error{solana.ErrTxFailed}
	m, _, err := e.svc.Allocate(ctx, e.solRequest("f1", provisioning.VenueWorld, 5*usdc))
	require.NoError(t, err)
	require.Equal(t, "95000000", e.treasuryBalance(t))
	e.run(t)
	status, legs := e.movementStatus(t, m.ID)
	require.Equal(t, movement.StatusFailed, status)
	require.Equal(t, 1, legs)
	require.Equal(t, "100000000", e.treasuryBalance(t))
	require.Equal(t, "0", e.balance(t).Allocated.String())
	require.Equal(t, "0", e.chain.usdc(t, e.wallet, e.mint))
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicAllocationFailed))
	require.Equal(t, 1, e.count(t, "movement_leg", "movement_id = ? and fee_amount = ?", m.ID, solanaFee+solanaFloat), "a failed transaction still paid its fee")
	testdb.LedgerBalanced(t, e.d)
}

// TestSolanaDeallocationCappedAtFreeUSDC takes back only the USDC the customer's wallet holds on chain, and gives the
// balance back when the USDC is gone by the time the return is signed.
func TestSolanaDeallocationCappedAtFreeUSDC(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	_, _, err := e.svc.Allocate(ctx, e.solRequest("fund", provisioning.VenueJupiter, 5*usdc))
	require.NoError(t, err)
	e.run(t)
	e.chain.setUSDC(e.wallet, e.mint, 3*usdc)

	_, _, err = e.svc.Deallocate(ctx, e.solRequest("too-much", provisioning.VenueJupiter, 4*usdc))
	var he *httperror.Error
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusUnprocessableEntity, he.Status)

	back, created, err := e.svc.Deallocate(ctx, e.solRequest("back", provisioning.VenueJupiter, 2*usdc))
	require.NoError(t, err)
	require.True(t, created)
	replay, created, err := e.svc.Deallocate(ctx, e.solRequest("back", provisioning.VenueJupiter, 2*usdc))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, back.ID, replay.ID)
	e.run(t)
	status, _ := e.movementStatus(t, back.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, "1000000", e.chain.usdc(t, e.wallet, e.mint))
	require.Equal(t, "997000000", e.chain.usdc(t, e.till, e.mint))
	require.Equal(t, "97000000", e.treasuryBalance(t))
	require.Equal(t, "3000000", e.balance(t).Allocated.String())
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationCompleted))
	require.Equal(t, 1, e.count(t, "signature_record", "wallet_address = ? and outcome = 'signed'", e.wallet))

	gone, _, err := e.svc.Deallocate(ctx, e.solRequest("gone", provisioning.VenueJupiter, usdc))
	require.NoError(t, err)
	e.chain.setUSDC(e.wallet, e.mint, 0)
	e.run(t)
	status, _ = e.movementStatus(t, gone.ID)
	require.Equal(t, movement.StatusFailed, status)
	require.Equal(t, "3000000", e.balance(t).Allocated.String(), "the failed return allocates the amount back")
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationFailed))
	testdb.LedgerBalanced(t, e.d)
}

// TestSolanaCustomerCheck refuses a customer's Solana signature for anything but its return to our till, within what it holds.
func TestSolanaCustomerCheck(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	e.chain.setUSDC(e.wallet, e.mint, 2*usdc)
	signer := signing.NewAddressSigner(e.d.App.DB, signingPrivy{}).WithSolanaTokens(e.chain).Solana()
	va := e.venues[provisioning.VenueJupiter]
	var tillID uuid.UUID
	require.NoError(t, e.d.Admin.NewSelect().Table("platform_wallet").Column("id").Where("address = ?", e.till).Scan(ctx, &tillID))
	mv := model.Movement{
		AppID: &e.app.AppID, CustomerID: &e.customer.ID, Kind: movement.KindCustomerReturn, AssetID: e.assets.USDCSolana,
		Amount: model.NewAmount(3 * usdc), Route: transit.RouteSameChain, FromVenueAccountID: &va.ID, ToPlatformWalletID: &tillID,
		IdempotencyKey: uuid.NewString(), Status: movement.StatusInProgress,
	}
	_, err := e.d.Admin.NewInsert().Model(&mv).Returning("*").Exec(ctx)
	require.NoError(t, err)
	ret := func(to string, amount uint64) []byte {
		ixs, err := solana.TransferInstructions(solana.Transfer{FeePayer: e.wallet, FromOwner: e.wallet, ToOwner: to, Mint: e.mint, Amount: amount, Decimals: 6})
		require.NoError(t, err)
		tx, err := solana.BuildTransaction(e.wallet, ixs[1:], sol.Hash{}.String())
		require.NoError(t, err)
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		return raw
	}
	signed := signing.ForMovement(ctx, mv, model.MovementLeg{MovementID: mv.ID, Action: transit.ActionTransfer, ChainID: testdb.ChainSolana})
	_, err = signer.SignTransaction(ctx, e.wallet, ret(e.till, 3*usdc))
	require.ErrorIs(t, err, signing.ErrCustomerSignature, "no movement, no signature")
	_, err = signer.SignTransaction(signed, e.wallet, ret(solanaOwner(t), 3*usdc))
	require.ErrorIs(t, err, signing.ErrCustomerSignature, "only to the till")
	_, err = signer.SignTransaction(signed, e.wallet, ret(e.till, 3*usdc))
	require.ErrorIs(t, err, signing.ErrCustomerSignature, "more than the 2 USDC it holds")
	e.chain.setUSDC(e.wallet, e.mint, 3*usdc)
	_, err = signer.SignTransaction(signed, e.wallet, ret(e.till, 3*usdc))
	require.NoError(t, err)
}

// solanaOwner returns a fresh Solana address.
func solanaOwner(t *testing.T) string {
	t.Helper()
	key, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	return key.PublicKey().String()
}

// TestVenueDefaultsToHyperliquid keeps a request without a venue on Hyperliquid and refuses a venue we do not offer.
func TestVenueDefaultsToHyperliquid(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 100*usdc)
	m, _, err := e.svc.Allocate(ctx, e.request("hl", 5*usdc))
	require.NoError(t, err)
	require.Equal(t, movement.RouteHyperCoreAction, m.Route)
	same, created, err := e.svc.Allocate(ctx, allocation.Request{
		AppID: e.app.AppID, CustomerID: e.customer.ID, Amount: model.NewAmount(5 * usdc), IdempotencyKey: "hl", Venue: "hyperliquid",
	})
	require.NoError(t, err)
	require.False(t, created, "naming hyperliquid is the same request as naming no venue")
	require.Equal(t, m.ID, same.ID)
	_, _, err = e.svc.Allocate(ctx, allocation.Request{AppID: e.app.AppID, CustomerID: e.customer.ID, Amount: model.NewAmount(usdc), IdempotencyKey: "x", Venue: "binance"})
	var he *httperror.Error
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusUnprocessableEntity, he.Status)
	_, _, err = e.svc.Allocate(ctx, allocation.Request{AppID: e.app.AppID, CustomerID: e.customer.ID, Amount: model.NewAmount(usdc), IdempotencyKey: "y", Venue: "jupiter"})
	require.ErrorIs(t, err, allocation.ErrNoSolana, "Solana venues need Solana configured")
}

// TestSolanaTillFundingCheck lets the Solana till send a funding only to the customer's own USDC account and SOL only to that customer, up to the float.
func TestSolanaTillFundingCheck(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	signer := signing.NewAddressSigner(e.d.App.DB, signingPrivy{}).WithTills(signing.TillRules{SolanaCustomerFloat: solanaFloat}).Solana()
	va := e.venues[provisioning.VenuePhoenix]
	var tillID uuid.UUID
	require.NoError(t, e.d.Admin.NewSelect().Table("platform_wallet").Column("id").Where("address = ?", e.till).Scan(ctx, &tillID))
	mv := model.Movement{
		AppID: &e.app.AppID, CustomerID: &e.customer.ID, Kind: movement.KindFundCustomer, AssetID: e.assets.USDCSolana,
		Amount: model.NewAmount(usdc), Route: transit.RouteSameChain, FromPlatformWalletID: &tillID, ToVenueAccountID: &va.ID,
		IdempotencyKey: uuid.NewString(), Status: movement.StatusInProgress,
	}
	_, err := e.d.Admin.NewInsert().Model(&mv).Returning("*").Exec(ctx)
	require.NoError(t, err)
	fund := func(to string, lamports uint64, solTo string) []byte {
		ixs, err := solana.TransferInstructions(solana.Transfer{FeePayer: e.till, FromOwner: e.till, ToOwner: to, Mint: e.mint, Amount: usdc, Decimals: 6})
		require.NoError(t, err)
		if lamports > 0 {
			ixs = append(ixs, system.NewTransferInstruction(lamports, sol.MustPublicKeyFromBase58(e.till), sol.MustPublicKeyFromBase58(solTo)).Build())
		}
		tx, err := solana.BuildTransaction(e.till, ixs, sol.Hash{}.String())
		require.NoError(t, err)
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		return raw
	}
	signed := signing.ForMovement(ctx, mv, model.MovementLeg{MovementID: mv.ID, Action: transit.ActionTransfer, ChainID: testdb.ChainSolana})
	stranger := solanaOwner(t)
	_, err = signer.SignTransaction(signed, e.till, fund(stranger, 0, ""))
	require.ErrorIs(t, err, signing.ErrSolanaTillInstruction, "USDC only to the customer's own account")
	_, err = signer.SignTransaction(signed, e.till, fund(e.wallet, solanaFloat, stranger))
	require.ErrorIs(t, err, signing.ErrSolanaTillInstruction, "SOL only to the customer")
	_, err = signer.SignTransaction(signed, e.till, fund(e.wallet, solanaFloat+1, e.wallet))
	require.ErrorIs(t, err, signing.ErrSolanaTillInstruction, "never more SOL than the float")
	_, err = signer.SignTransaction(ctx, e.till, fund(e.wallet, solanaFloat, e.wallet))
	require.ErrorIs(t, err, signing.ErrSolanaTillInstruction, "no SOL without a funding movement")
	_, err = signer.SignTransaction(signed, e.till, fund(e.wallet, solanaFloat, e.wallet))
	require.NoError(t, err)
}

// walletHistory serves the customer's Solana wallet transactions from a fixed list, as the chain would.
type walletHistory struct {
	txs []settlement.SolanaTx
}

// Transactions returns the listed transactions at or after since.
func (h walletHistory) Transactions(_ context.Context, _ string, since time.Time) ([]settlement.SolanaTx, error) {
	var out []settlement.SolanaTx
	for _, tx := range h.txs {
		if !tx.Time.Before(since) {
			out = append(out, tx)
		}
	}
	return out, nil
}

// TestSolanaVenuesShareOneWalletHolding funds via Jupiter, trades on World, returns via Phoenix and deposits Phoenix collateral, and expects one consistent wallet holding.
func TestSolanaVenuesShareOneWalletHolding(t *testing.T) {
	ctx := context.Background()
	e := setupSolana(t, 100*usdc)
	_, _, err := e.svc.Allocate(ctx, e.solRequest("fund", provisioning.VenueJupiter, 10*usdc))
	require.NoError(t, err)
	e.run(t)
	require.Equal(t, "10000000", e.chain.usdc(t, e.wallet, e.mint))

	world := sol.MustPublicKeyFromBase58("prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM")
	yes := sol.NewWallet().PublicKey().String()
	var sig sol.Signature
	_, _ = rand.Read(sig[:])
	buy := settlement.SolanaTx{
		Signature: sig.String(), Slot: 9, Time: time.Now(), Programs: []string{world.String()},
		Changes: []settlement.TokenChange{
			{Owner: e.wallet, Mint: e.mint, Delta: big.NewInt(-4 * usdc)},
			{Owner: e.wallet, Mint: yes, Delta: big.NewInt(8 * usdc)},
		},
	}
	e.chain.setUSDC(e.wallet, e.mint, 6*usdc)
	e.chain.setUSDC(e.wallet, yes, 8*usdc)
	settle := settlement.New(e.d.App.DB, nil, testdb.ChainHyperCore, zap.NewNop()).
		WithSolana(walletHistory{txs: []settlement.SolanaTx{buy}}, testdb.ChainSolana, []sol.PublicKey{world}, nil)
	for range 2 {
		_, err = settle.RunOnce(ctx)
		require.NoError(t, err)
	}
	stalled, err := settlement.Stalled(ctx, e.d.App, 10)
	require.NoError(t, err)
	require.Empty(t, stalled, "a World trade spends USDC funded through Jupiter")
	require.Equal(t, 1, e.count(t, "solana_trade", "venue_account_id = ?", e.venues[provisioning.VenueWorld].ID))

	back, _, err := e.svc.Deallocate(ctx, e.solRequest("back", provisioning.VenuePhoenix, 5*usdc))
	require.NoError(t, err)
	e.run(t)
	status, _ := e.movementStatus(t, back.ID)
	require.Equal(t, movement.StatusCompleted, status)
	require.Equal(t, 1, e.count(t, "outbox", "topic = ?", allocation.TopicDeallocationCompleted))
	require.Equal(t, "1000000", e.chain.usdc(t, e.wallet, e.mint))

	phoenix := e.venues[provisioning.VenuePhoenix]
	deposit := ledger.VenueCollateral{Venue: phoenix, AssetID: e.assets.USDCSolana, Amount: model.NewAmount(usdc / 2), Ref: "phx-deposit"}
	for range 2 {
		_, err = ledger.PostVenueCollateral(ctx, e.d.App, deposit)
		require.NoError(t, err)
	}
	e.chain.setUSDC(e.wallet, e.mint, usdc/2)

	wallet, err := ledger.SolanaWalletHolding(ctx, e.d.App, e.app.AppID, e.customer.ID, e.assets.USDCSolana)
	require.NoError(t, err)
	held, err := ledger.Balance(ctx, e.d.App, wallet.ID)
	require.NoError(t, err)
	require.Equal(t, e.chain.usdc(t, e.wallet, e.mint), held.String(), "the wallet's one holding matches its USDC on chain")
	require.Zero(t, e.count(t, "ledger_account", "venue_account_id = ?", e.venues[provisioning.VenueWorld].ID), "World has no holding of its own")
	b := e.balance(t)
	require.Equal(t, "1000000", b.Allocated.String(), "10 funded, 4 in tokens at cost, 5 returned")
	require.Equal(t, "1000000", b.Venue.String(), "the wallet's half USDC and the Phoenix collateral")

	readers := map[string]reconcile.BalanceReader{
		reconcile.FamilySolana:    reconcile.SolanaReader{Chain: e.chain, FindATA: solana.FindATA},
		provisioning.VenuePhoenix: phoenixCollateral{amount: model.NewAmount(usdc / 2)},
	}
	run, err := reconcile.New(e.d.Reconciler.DB, e.d.Platform, readers, quietAlerts{}, zap.NewNop()).
		Run(ctx, reconcile.Scope{Kind: reconcile.ScopeApp, Ref: fmt.Sprint(e.app.AppID)})
	require.NoError(t, err)
	require.Equal(t, reconcile.RunBalanced, run.Status)
	var result model.ReconciliationResult
	require.NoError(t, e.d.Admin.NewSelect().Model(&result).Where("reconciliation_run_id = ?", run.ID).Where("ledger_account_id = ?", wallet.ID).Scan(ctx))
	require.Equal(t, wallet.ID, result.LedgerAccountID)
	require.Equal(t, "4500000", result.LedgerBalance.String(), "half a USDC plus 4 in tokens at cost")
	testdb.LedgerBalanced(t, e.d)
}

// phoenixCollateral answers every Phoenix holding with the same collateral, as Phoenix's API would after the deposit.
type phoenixCollateral struct {
	amount model.Amount
}

// Read returns the fixed collateral.
func (p phoenixCollateral) Read(context.Context, reconcile.Holding) (reconcile.Reading, error) {
	return reconcile.Reading{Amount: p.amount, Block: 1}, nil
}
