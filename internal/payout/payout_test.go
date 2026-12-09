// Runs payouts as the app role on a real Postgres: destinations wait 24 hours, holds refuse overdrafts, small payouts
// leave from the till and large ones via the reserve, bank payouts settle by webhook and are retried unless refused for
// good, gas is held and returned, five replicas act once, and a failing payout never blocks the others.

package payout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fiat"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

// staticPrices prices every coin at the same rate.
type staticPrices struct{ rate decimal.Decimal }

// Rate returns the fixed rate.
func (p staticPrices) Rate(context.Context, string, string) (decimal.Decimal, string, error) {
	return p.rate, "test", nil
}

// oneWei quotes a fee cap of one wei per unit of gas, so a Base transfer is held as 2 USDC base units with the margin.
type oneWei struct{}

// SuggestFees returns the fixed quote.
func (oneWei) SuggestFees(context.Context) (evm.FeeQuote, error) {
	return evm.FeeQuote{TipCap: big.NewInt(1), FeeCap: big.NewInt(1)}, nil
}

// heldFee is what the test estimator holds for one USDC payout on Base.
const heldFee = 2

// fakeQueue records the reserve movements handed to staff.
type fakeQueue struct {
	mu       sync.Mutex
	proposed []model.Movement
}

// Propose records the movement.
func (q *fakeQueue) Propose(_ context.Context, mv model.Movement) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.proposed = append(q.proposed, mv)
	return nil
}

// Withdraw lets every cancel through, as a proposal nobody has prepared would.
func (q *fakeQueue) Withdraw(context.Context, bun.IDB, uuid.UUID) error {
	return nil
}

// fakeProvider accepts every payout and counts calls; hold makes the next call wait for the test, fail makes it return that error.
type fakeProvider struct {
	mu      sync.Mutex
	calls   int
	hold    chan struct{}
	entered chan struct{}
	fail    error
}

// count returns how many payouts the provider was asked for.
func (p *fakeProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Name returns the provider's name.
func (p *fakeProvider) Name() string { return "testbank" }

// CreatePayout accepts the payout and returns a reference built from ours.
func (p *fakeProvider) CreatePayout(_ context.Context, req fiat.PayoutRequest) (fiat.PayoutResult, error) {
	p.mu.Lock()
	p.calls++
	hold, entered, fail := p.hold, p.entered, p.fail
	p.hold, p.fail = nil, nil
	p.mu.Unlock()
	if hold != nil {
		entered <- struct{}{}
		<-hold
	}
	if fail != nil {
		return fiat.PayoutResult{}, fail
	}
	return fiat.PayoutResult{ProviderRef: "tb-" + req.Reference, Currency: "USD", FiatAmountMinor: 100}, nil
}

// ParseWebhook is not used by these tests.
func (p *fakeProvider) ParseWebhook(*http.Request) (fiat.Event, error) { return fiat.Event{}, nil }

// fixture is one app with funded treasury, a Base till, a Base reserve and a spending limit of 500 USDC units.
type fixture struct {
	d       testdb.DB
	assets  testdb.Assets
	app     model.App
	who     Caller
	till    model.PlatformWallet
	reserve model.PlatformWallet
	svc     *Service
	queue   *fakeQueue
	bank    *fakeProvider
}

// setup builds the fixture.
func setup(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	user := consoleUser(t, d.Admin)
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(10_000))
	till := wallet(t, d.Admin, "till", "privy", "0x00000000000000000000000000000000000000a1")
	reserve := wallet(t, d.Admin, "reserve", "safe", "0x00000000000000000000000000000000000000b2")
	limit := model.ReserveSpendingLimit{
		ChainID: testdb.ChainBase, ReserveWalletID: reserve.ID, TillWalletID: till.ID, AssetID: assets.USDCBase,
		Amount: model.NewAmount(500), PeriodSeconds: 86400, OnchainRef: ledger.Ptr("allowance"), Status: "active",
	}
	_, err := d.Admin.NewInsert().Model(&limit).Exec(context.Background())
	require.NoError(t, err)
	stock(t, d, till, assets.USDCBase, 5_000)
	stock(t, d, reserve, assets.USDCBase, 5_000)
	q, bank := &fakeQueue{}, &fakeProvider{}
	est := fees.NewEstimator(d.App.DB, staticPrices{rate: decimal.RequireFromString("3000")},
		map[string]fees.EVMFees{testdb.ChainBase: oneWei{}}, nil, fees.DefaultEstimatorConfig())
	svc := NewService(d.App.DB, zap.NewNop(), map[string]fiat.Provider{bank.Name(): bank}, q, nil, fees.NewService(nil, est, nil))
	who := Caller{AppID: app.AppID, ActorType: "api_key", ActorID: "key-1", RequestedBy: user.ID}
	return fixture{d: d, assets: assets, app: app, who: who, till: till, reserve: reserve, svc: svc, queue: q, bank: bank}
}

// consoleUser inserts a console user and returns its id.
func consoleUser(t *testing.T, db bun.IDB) model.ConsoleUser {
	t.Helper()
	var u model.ConsoleUser
	err := db.QueryRowContext(context.Background(),
		"insert into console_user (email, full_name) values (?, 'Payout Tester') returning id", "payout-"+uuid.NewString()+"@example.com").Scan(&u.ID)
	require.NoError(t, err)
	return u
}

// wallet inserts an active platform wallet on Base.
func wallet(t *testing.T, db bun.IDB, role, custody, address string) model.PlatformWallet {
	t.Helper()
	w := model.PlatformWallet{Role: role, ChainID: testdb.ChainBase, Custody: custody, Label: role, Address: &address, Status: "active"}
	if custody == "privy" {
		w.PrivyWalletID = ledger.Ptr("privy-" + uuid.NewString())
	} else {
		w.Threshold, w.DeploySalt = ledger.Ptr(int16(2)), ledger.Ptr("salt-"+uuid.NewString())
	}
	_, err := db.NewInsert().Model(&w).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return w
}

// stock moves coins from the fiat transit account into a wallet so it can pay out, keeping the ledger balanced.
func stock(t *testing.T, d testdb.DB, w model.PlatformWallet, assetID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	transit, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountInTransit, Unit: "USDC", AssetID: &assetID, TransitRoute: ledger.Ptr(ledger.TransitFiat)})
	require.NoError(t, err)
	holding, err := walletAccount(ctx, d.App, w.ID, assetID)
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind: ledger.KindTransitReceive, IdempotencyKey: "stock:" + w.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: transit.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// ripen moves a destination's waiting time into the past, as if it had been added a day ago.
func ripen(t *testing.T, f fixture, id uuid.UUID) {
	t.Helper()
	_, err := f.d.Admin.ExecContext(context.Background(),
		"update payout_destination set created_at = now() - interval '25 hours', active_from = now() - interval '1 hour' where id = ?", id)
	require.NoError(t, err)
}

// treasury returns the app's treasury balance.
func treasury(t *testing.T, f fixture) int64 {
	t.Helper()
	acc, err := sourceAccount(context.Background(), f.d.App, model.Payout{AppID: f.app.AppID, Source: "treasury"})
	require.NoError(t, err)
	bal, err := ledger.Balance(context.Background(), f.d.App, acc.ID)
	require.NoError(t, err)
	return bal.BigInt().Int64()
}

// usdcDestination creates and ripens a USDC destination on Base.
func usdcDestination(t *testing.T, f fixture) model.PayoutDestination {
	t.Helper()
	dest, _, err := f.svc.CreateDestination(context.Background(), f.who, destinationRequest{
		Kind: kindUSDC, Label: "ops wallet", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000C3",
	})
	require.NoError(t, err)
	ripen(t, f, dest.ID)
	return dest
}

// topicCount counts outbox messages with a topic for the app.
func topicCount(t *testing.T, f fixture, topic string) int {
	t.Helper()
	n, err := f.d.Admin.NewSelect().Table("outbox").Where("app_id = ?", f.app.AppID).Where("topic = ?", topic).Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// TestDestinations checks addresses are normalised, repeats find the saved row, owners are told, and new ones wait.
func TestDestinations(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	req := destinationRequest{Kind: kindUSDC, Label: "ops", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000C3"}
	first, created, err := f.svc.CreateDestination(ctx, f.who, req)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "0x00000000000000000000000000000000000000c3", *first.Address)
	again, created, err := f.svc.CreateDestination(ctx, f.who, req)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, 1, topicCount(t, f, TopicDestinationNew))
	_, err = CheckDestination(ctx, f.d.App, f.app.AppID, first.ID)
	require.Error(t, err)
	_, _, err = f.svc.CreateDestination(ctx, f.who, destinationRequest{Kind: kindBank, Label: "x", Provider: "nobody", ProviderAccountRef: "r"})
	require.Error(t, err)
	_, _, err = f.svc.CreateDestination(ctx, f.who, destinationRequest{Kind: kindUSDC, Label: "x", ChainID: testdb.ChainBase, Address: "nope"})
	require.Error(t, err)
	removed, err := f.svc.RemoveDestination(ctx, f.who, first.ID)
	require.NoError(t, err)
	require.Equal(t, "removed", removed.Status)
	_, err = f.svc.RemoveDestination(ctx, f.who, first.ID)
	require.NoError(t, err)
	testdb.LedgerBalanced(t, f.d)
}

// TestPayoutOnlyToSavedDestinationsAfterWait checks a payout to a destination under 24 hours old, removed or never saved is refused and holds nothing.
func TestPayoutOnlyToSavedDestinationsAfterWait(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	young, _, err := f.svc.CreateDestination(ctx, f.who, destinationRequest{
		Kind: kindUSDC, Label: "new wallet", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000d4",
	})
	require.NoError(t, err)
	require.Equal(t, "pending", young.Status)
	require.WithinDuration(t, time.Now().Add(24*time.Hour), young.ActiveFrom, time.Minute, "a new destination waits 24 hours")
	pay := func(key string, destination uuid.UUID) error {
		_, _, err := f.svc.Create(ctx, f.who, key, payoutRequest{DestinationID: destination, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(300)})
		return err
	}
	refused := func(err error) {
		t.Helper()
		require.ErrorIs(t, err, ErrDestinationUnusable)
		var he *httperror.Error
		require.ErrorAs(t, err, &he)
		require.Equal(t, http.StatusUnprocessableEntity, he.Status)
	}

	refused(pay("young", young.ID))
	_, err = f.d.Admin.ExecContext(ctx,
		"update payout_destination set created_at = now() - interval '23 hours', active_from = now() + interval '1 hour' where id = ?", young.ID)
	require.NoError(t, err)
	refused(pay("young-23h", young.ID))
	require.ErrorIs(t, pay("never-saved", uuid.New()), store.ErrNotFound)
	other := testdb.App(t, f.d.Admin)
	theirs, _, err := f.svc.CreateDestination(ctx, Caller{AppID: other.AppID, ActorType: "api_key", ActorID: "key-2", RequestedBy: f.who.RequestedBy}, destinationRequest{
		Kind: kindUSDC, Label: "theirs", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000e5",
	})
	require.NoError(t, err)
	ripen(t, f, theirs.ID)
	require.ErrorIs(t, pay("another-business", theirs.ID), store.ErrNotFound, "another business's destination is not ours")
	require.Zero(t, count(t, f, "payout", "true"))
	require.EqualValues(t, 10_000, treasury(t, f), "a refused payout holds nothing")

	ripen(t, f, young.ID)
	require.NoError(t, pay("ripe", young.ID))
	removedDest := usdcDestination(t, f)
	_, err = f.svc.RemoveDestination(ctx, f.who, removedDest.ID)
	require.NoError(t, err)
	refused(pay("removed", removedDest.ID))
	require.Equal(t, 1, count(t, f, "payout", "true"))
	require.EqualValues(t, 9_700-heldFee, treasury(t, f))
	testdb.LedgerBalanced(t, f.d)
}

// TestTillPayout checks the hold, key replay and overdraft refusal, then a till payout completing exactly once.
func TestTillPayout(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	req := payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(300)}
	p, created, err := f.svc.Create(ctx, f.who, "k1", req)
	require.NoError(t, err)
	require.True(t, created)
	require.EqualValues(t, 9_700-heldFee, treasury(t, f))
	again, created, err := f.svc.Create(ctx, f.who, "k1", req)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, p.ID, again.ID)
	_, _, err = f.svc.Create(ctx, f.who, "k1", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1)})
	require.Error(t, err)
	_, _, err = f.svc.Create(ctx, f.who, "k2", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1_000_000)})
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	_, _, err = f.svc.Create(ctx, f.who, "k3", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(9_700 - heldFee)})
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	require.EqualValues(t, 9_700-heldFee, treasury(t, f))
	require.Zero(t, count(t, f, "payout", "idempotency_key = 'k3'"))

	n, err := f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusSending, p.Status)
	var mv model.Movement
	require.NoError(t, f.d.App.NewSelect().Model(&mv).Where("payout_id = ?", p.ID).Scan(ctx))
	require.Equal(t, f.till.ID, *mv.FromPlatformWalletID)
	require.Empty(t, f.queue.proposed)

	for range 2 {
		require.NoError(t, f.d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return f.svc.MovementCompleted(ctx, tx, mv)
		}))
	}
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusCompleted, p.Status)
	require.Equal(t, 1, topicCount(t, f, TopicCompleted))
	testdb.LedgerBalanced(t, f.d)
}

// TestPayoutWithoutPrices checks a USDC payout goes ahead with no gas held while no price source can price gas.
func TestPayoutWithoutPrices(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	est := fees.NewEstimator(f.d.App.DB, fees.NoPrices{}, map[string]fees.EVMFees{testdb.ChainBase: oneWei{}}, nil, fees.DefaultEstimatorConfig())
	f.svc.fees = fees.NewService(nil, est, nil)
	dest := usdcDestination(t, f)
	for range 2 {
		_, _, err := f.svc.Create(ctx, f.who, "np", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(300)})
		require.NoError(t, err)
	}
	require.EqualValues(t, 9_700, treasury(t, f))
	require.Equal(t, 1, count(t, f, "payout", "idempotency_key = 'np'"))
	require.Zero(t, count(t, f, "ledger_transaction", "kind = 'fee_hold'"))
	testdb.LedgerBalanced(t, f.d)
}

// TestReservePayoutCancel checks a payout over the spending limit is queued for staff and that cancelling releases the hold.
func TestReservePayoutCancel(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	p, _, err := f.svc.Create(ctx, f.who, "big", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(2_000)})
	require.NoError(t, err)
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Len(t, f.queue.proposed, 1)
	require.Equal(t, f.reserve.ID, *f.queue.proposed[0].FromPlatformWalletID)
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusHeld, p.Status)

	staffActor := audit.Actor{Type: audit.ActorPlatformUser, ID: uuid.NewString()}
	p, err = f.svc.Cancel(ctx, f.app.AppID, p.ID, staffActor)
	require.NoError(t, err)
	require.Equal(t, statusCancelled, p.Status)
	_, err = f.svc.Cancel(ctx, f.app.AppID, p.ID, staffActor)
	require.NoError(t, err)
	require.Equal(t, 1, count(t, f, "audit_event", "action = 'payout.cancel' and actor_id = '"+staffActor.ID+"'"))
	require.EqualValues(t, 10_000-heldFee, treasury(t, f))
	rel := fees.NewReleaser(f.d.App.DB, nil)
	for _, err := range replicas(func() error { _, err := rel.ReleaseOnce(ctx); return err }) {
		require.NoError(t, err)
	}
	require.Equal(t, 1, count(t, f, "ledger_transaction", "kind = 'fee_release'"))
	require.EqualValues(t, 10_000, treasury(t, f))
	require.Equal(t, 1, topicCount(t, f, TopicFailed))
	testdb.LedgerBalanced(t, f.d)
}

// TestBankPayout checks a bank payout goes to the provider once and settles through its webhook exactly once.
func TestBankPayout(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest, _, err := f.svc.CreateDestination(ctx, f.who, destinationRequest{Kind: kindBank, Label: "bank", Provider: f.bank.Name(), ProviderAccountRef: "acct-1"})
	require.NoError(t, err)
	ripen(t, f, dest.ID)
	p, _, err := f.svc.Create(ctx, f.who, "bank-1", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(400)})
	require.NoError(t, err)
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, f.bank.calls)
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.NotNil(t, p.FiatTransferID)

	fs := fiat.NewService(f.d.App.DB, f.svc, f.bank)
	ev := fiat.Event{ID: "evt-1", Kind: fiat.EventPayoutCompleted, ProviderRef: "tb-" + p.ID.String(), AppID: f.app.AppID}
	require.NoError(t, fs.Apply(ctx, f.bank.Name(), ev))
	require.NoError(t, fs.Apply(ctx, f.bank.Name(), ev))
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusCompleted, p.Status)
	require.EqualValues(t, 9_600, treasury(t, f))
	require.Equal(t, 1, topicCount(t, f, TopicCompleted))
	testdb.LedgerBalanced(t, f.d)
}

// bankPayout saves and ripens a bank destination and requests a payout of amount to it.
func bankPayout(t *testing.T, f fixture, key string, amount int64) (model.PayoutDestination, model.Payout) {
	t.Helper()
	ctx := context.Background()
	dest, _, err := f.svc.CreateDestination(ctx, f.who, destinationRequest{Kind: kindBank, Label: "bank", Provider: f.bank.Name(), ProviderAccountRef: "acct-" + key})
	require.NoError(t, err)
	ripen(t, f, dest.ID)
	p, _, err := f.svc.Create(ctx, f.who, key, payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(amount)})
	require.NoError(t, err)
	return dest, p
}

// strand makes a bank payout look like its provider answer was lost long ago, with any dispatch wait over.
func strand(t *testing.T, f fixture, id uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	_, err := f.d.Admin.ExecContext(ctx, "update payout set updated_at = now() - interval '10 minutes' where id = ?", id)
	require.NoError(t, err)
	_, err = f.d.Admin.ExecContext(ctx, "update work_backoff set next_attempt_at = now() - interval '1 second'")
	require.NoError(t, err)
}

// TestSentBankPayoutIsRetriedNotFailed checks a lost bank payout is resent even after its destination is removed, and that removal is refused meanwhile.
func TestSentBankPayoutIsRetriedNotFailed(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest, p := bankPayout(t, f, "lost", 400)
	f.bank.fail = errors.New("provider timed out")
	_, err := f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, f.bank.count())
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusSending, p.Status)
	require.Nil(t, p.FiatTransferID)

	_, err = f.svc.RemoveDestination(ctx, f.who, dest.ID)
	var refused *httperror.Error
	require.ErrorAs(t, err, &refused)
	require.Equal(t, http.StatusConflict, refused.Status)
	got, err := f.svc.Destination(ctx, f.app.AppID, dest.ID)
	require.NoError(t, err)
	require.Equal(t, "active", got.Status)

	_, err = f.d.Admin.ExecContext(ctx, "update payout_destination set status = 'removed', removed_at = now() where id = ?", dest.ID)
	require.NoError(t, err)
	strand(t, f, p.ID)
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 2, f.bank.count())
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusSending, p.Status)
	require.NotNil(t, p.FiatTransferID)
	require.Zero(t, count(t, f, "ledger_transaction", "kind = 'payout_release'"))
	require.EqualValues(t, 9_600, treasury(t, f))
	testdb.LedgerBalanced(t, f.d)
}

// TestRejectedBankPayoutFails checks a provider's final refusal fails the payout and gives its money back once.
func TestRejectedBankPayoutFails(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	_, p := bankPayout(t, f, "refused", 400)
	f.bank.fail = fiat.Rejected("account_closed", errors.New("bank account is closed"))
	_, err := f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	p, err = f.svc.Payout(ctx, f.app.AppID, p.ID)
	require.NoError(t, err)
	require.Equal(t, statusFailed, p.Status)
	require.Equal(t, "account_closed", *p.FailureCode)
	require.EqualValues(t, 10_000, treasury(t, f))
	require.Equal(t, 1, count(t, f, "ledger_transaction", "kind = 'payout_release'"))
	require.Equal(t, 1, topicCount(t, f, TopicFailed))
	require.Equal(t, 1, count(t, f, "provider_call", "target_id = ? and status = 'failed'", p.ID))
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, f.bank.count())
	testdb.LedgerBalanced(t, f.d)
}

// TestFailingPayoutDoesNotBlockOthers checks a payout that cannot be dispatched waits out its delay so the next one is sent.
func TestFailingPayoutDoesNotBlockOthers(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	big, _, err := f.svc.Create(ctx, f.who, "big", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(2_000)})
	require.NoError(t, err)
	small, _, err := f.svc.Create(ctx, f.who, "small", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(100)})
	require.NoError(t, err)
	_, err = f.d.Admin.ExecContext(ctx, "update platform_wallet set status = 'paused', paused_reason = 'test' where id = ?", f.reserve.ID)
	require.NoError(t, err)
	for range 2 {
		_, err := f.svc.DispatchOnce(ctx, 1)
		require.NoError(t, err)
	}
	small, err = f.svc.Payout(ctx, f.app.AppID, small.ID)
	require.NoError(t, err)
	require.Equal(t, statusSending, small.Status)
	big, err = f.svc.Payout(ctx, f.app.AppID, big.ID)
	require.NoError(t, err)
	require.Equal(t, statusRequested, big.Status)
	require.Equal(t, 1, count(t, f, "work_backoff", "work_key = ? and attempts = 1", dispatchWork+big.ID.String()))
	require.Zero(t, count(t, f, "work_backoff", "work_key = ?", dispatchWork+small.ID.String()))
	testdb.LedgerBalanced(t, f.d)
}

// replicas runs fn from five goroutines at once, as five replicas of the service would, and returns their errors.
func replicas(fn func() error) []error {
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	return errs
}

// count returns how many rows of a table match a condition.
func count(t *testing.T, f fixture, table, where string, args ...any) int {
	t.Helper()
	n, err := f.d.Admin.NewSelect().Table(table).Where(where, args...).Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// TestReplicasActOnce runs destination saves, payout requests and dispatch rounds from five replicas at once.
func TestReplicasActOnce(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	bankReq := destinationRequest{Kind: kindBank, Label: "bank", Provider: f.bank.Name(), ProviderAccountRef: "acct-r"}
	for _, err := range replicas(func() error { _, _, err := f.svc.CreateDestination(ctx, f.who, bankReq); return err }) {
		require.NoError(t, err)
	}
	require.Equal(t, 1, count(t, f, "payout_destination", "kind = 'bank'"))
	require.Equal(t, 1, topicCount(t, f, TopicDestinationNew))
	bank, _, err := f.svc.CreateDestination(ctx, f.who, bankReq)
	require.NoError(t, err)
	ripen(t, f, bank.ID)
	usdcReq := destinationRequest{Kind: kindUSDC, Label: "ops", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000c9"}
	for _, err := range replicas(func() error { _, _, err := f.svc.CreateDestination(ctx, f.who, usdcReq); return err }) {
		require.NoError(t, err)
	}
	ops, _, err := f.svc.CreateDestination(ctx, f.who, usdcReq)
	require.NoError(t, err)
	ripen(t, f, ops.ID)

	bankPay := payoutRequest{DestinationID: bank.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(300)}
	for _, err := range replicas(func() error { _, _, err := f.svc.Create(ctx, f.who, "rep-bank", bankPay); return err }) {
		require.NoError(t, err)
	}
	other := bankPay
	other.Amount = model.NewAmount(301)
	_, _, err = f.svc.Create(ctx, f.who, "rep-bank", other)
	require.Error(t, err)
	tillPay := payoutRequest{DestinationID: ops.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(200)}
	_, _, err = f.svc.Create(ctx, f.who, "rep-till", tillPay)
	require.NoError(t, err)
	require.Equal(t, 2, count(t, f, "ledger_transaction", "kind = 'payout_hold'"))
	require.Equal(t, 1, count(t, f, "ledger_transaction", "kind = 'fee_hold'"))
	require.EqualValues(t, 9_500-heldFee, treasury(t, f))

	for _, err := range replicas(func() error { _, err := f.svc.DispatchOnce(ctx, 10); return err }) {
		require.NoError(t, err)
	}
	require.Equal(t, 1, f.bank.count())
	require.Equal(t, 1, count(t, f, "movement", "kind = 'business_payout'"))
	require.Equal(t, 1, count(t, f, "fiat_transfer", "direction = 'out'"))

	stranded, _, err := f.svc.Create(ctx, f.who, "rep-stranded", bankPay)
	require.NoError(t, err)
	_, err = f.d.Admin.ExecContext(ctx, "update payout set status = 'sending', updated_at = now() - interval '1 hour' where id = ?", stranded.ID)
	require.NoError(t, err)
	release := make(chan struct{})
	f.bank.mu.Lock()
	f.bank.hold, f.bank.entered = release, make(chan struct{}, 1)
	f.bank.mu.Unlock()
	first := make(chan error, 1)
	go func() { _, err := f.svc.DispatchOnce(ctx, 10); first <- err }()
	<-f.bank.entered
	for _, err := range replicas(func() error { _, err := f.svc.DispatchOnce(ctx, 10); return err }) {
		require.NoError(t, err)
	}
	require.Equal(t, 2, f.bank.count())
	close(release)
	require.NoError(t, <-first)
	require.Equal(t, 2, f.bank.count())
	testdb.LedgerBalanced(t, f.d)
}

// fakeSets is a stand-in Privy condition set store that counts adds and removes and can be told to fail.
type fakeSets struct {
	mu      sync.Mutex
	items   map[string]privy.ConditionSetItem
	adds    int
	removes int
	fail    bool
}

// FindConditionSetItem returns the item holding value, or privy.ErrNotFound.
func (f *fakeSets) FindConditionSetItem(_ context.Context, _, value string) (privy.ConditionSetItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return privy.ConditionSetItem{}, errors.New("privy unreachable")
	}
	item, ok := f.items[value]
	if !ok {
		return privy.ConditionSetItem{}, privy.ErrNotFound
	}
	return item, nil
}

// AddConditionSetItems stores each value, answering 409 for one already held as Privy does.
func (f *fakeSets) AddConditionSetItems(_ context.Context, setID string, in []privy.ConditionSetItemInput) ([]privy.ConditionSetItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]privy.ConditionSetItem, 0, len(in))
	for _, v := range in {
		if _, ok := f.items[v.Value]; ok {
			return nil, &privy.APIError{StatusCode: http.StatusConflict}
		}
		f.adds++
		item := privy.ConditionSetItem{ID: uuid.NewString(), ConditionSetID: setID, Value: v.Value}
		f.items[v.Value] = item
		out = append(out, item)
	}
	return out, nil
}

// RemoveConditionSetItem deletes the item with the given id.
func (f *fakeSets) RemoveConditionSetItem(_ context.Context, _, itemID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for value, item := range f.items {
		if item.ID == itemID {
			delete(f.items, value)
			f.removes++
		}
	}
	return nil
}

// has reports whether the set holds value.
func (f *fakeSets) has(value string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.items[value]
	return ok
}

// counts returns how many adds and removes reached the set.
func (f *fakeSets) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.adds, f.removes
}

// payChain signs every step with a fresh hash and reports each one with the outcome it is given.
type payChain struct {
	mu       sync.Mutex
	prepared int
	state    string
}

// Prepare hands out a new fake hash.
func (c *payChain) Prepare(context.Context, transit.Step) (transit.Signed, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prepared++
	return transit.Signed{TxHash: fmt.Sprintf("0x%064x", c.prepared)}, nil
}

// Broadcast always succeeds.
func (c *payChain) Broadcast(context.Context, transit.Step, transit.Signed) error { return nil }

// Check reports the configured outcome.
func (c *payChain) Check(context.Context, transit.Step) (transit.Outcome, error) {
	return transit.Outcome{State: c.state, Reason: "reverted"}, nil
}

// signed returns how many transactions were signed.
func (c *payChain) signed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prepared
}

// tillRig is the payout fixture plus a float rule on the till, the transit executor and the allowlist worker.
type tillRig struct {
	fixture
	chain *payChain
	sets  *fakeSets
	exec  *transit.Executor
	list  *Allowlist
}

// rig builds a till rig whose chain reports the given state for every sent payout.
func rig(t *testing.T, state string) tillRig {
	t.Helper()
	f := setup(t)
	staff := testdb.PlatformUser(t, f.d.Admin, "engineer")
	rule := model.TillFloatRule{
		TillWalletID: f.till.ID, ChainID: testdb.ChainBase, AssetID: f.assets.USDCBase, SourceWalletID: f.reserve.ID,
		LowWater: model.NewAmount(1), Target: model.NewAmount(2), ChangedBy: staff.ID,
	}
	_, err := f.d.Admin.NewInsert().Model(&rule).Exec(context.Background())
	require.NoError(t, err)
	chain := &payChain{state: state}
	exec, err := transit.New(f.d.App.DB, map[string]transit.Chain{testdb.ChainBase: chain}, nil, signing.NewGate(nil), nil,
		transit.Options{Payouts: f.svc})
	require.NoError(t, err)
	sets := &fakeSets{items: map[string]privy.ConditionSetItem{}}
	list := NewAllowlist(f.d.App.DB, sets, map[string]string{testdb.ChainBase: "set-base", testdb.ChainSolana: "set-sol"}, nil)
	return tillRig{fixture: f, chain: chain, sets: sets, exec: exec, list: list}
}

// sendTillPayout creates a 300 unit treasury payout to a matured destination and dispatches it to the till.
func sendTillPayout(t *testing.T, r tillRig) (model.PayoutDestination, model.Payout) {
	t.Helper()
	ctx := context.Background()
	dest := usdcDestination(t, r.fixture)
	p, _, err := r.svc.Create(ctx, r.who, "till-"+uuid.NewString(), payoutRequest{
		DestinationID: dest.ID, Source: "treasury", AssetID: r.assets.USDCBase, Amount: model.NewAmount(300),
	})
	require.NoError(t, err)
	_, err = r.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	return dest, p
}

// settle runs five executor replicas a round at a time until the payout closes, and returns it.
func settle(t *testing.T, r tillRig, id uuid.UUID) model.Payout {
	t.Helper()
	ctx := context.Background()
	for range 10 {
		for _, err := range replicas(func() error { _, err := r.exec.RunOnce(ctx); return err }) {
			require.NoError(t, err)
		}
		p, err := r.svc.Payout(ctx, r.app.AppID, id)
		require.NoError(t, err)
		if p.Status == statusCompleted || p.Status == statusFailed {
			return p
		}
	}
	t.Fatal("payout did not close")
	return model.Payout{}
}

// TestTillPayoutWaitsForAllowlistThenCompletes checks a till payout is held until Privy allowlists its destination,
// then five replicas sign it once, complete it, emit one webhook, and the fee hold comes back.
func TestTillPayoutWaitsForAllowlistThenCompletes(t *testing.T) {
	r := rig(t, transit.StateConfirmed)
	ctx := context.Background()
	dest, p := sendTillPayout(t, r)
	for _, err := range replicas(func() error { _, err := r.exec.RunOnce(ctx); return err }) {
		require.NoError(t, err)
	}
	require.Zero(t, r.chain.signed())
	require.Equal(t, 1, count(t, r.fixture, "movement_leg", "error like ?", "%not on the till's allowlist%"))

	for _, err := range replicas(func() error { _, err := r.list.RunOnce(ctx); return err }) {
		require.NoError(t, err)
	}
	adds, _ := r.sets.counts()
	require.Equal(t, 1, adds)
	require.True(t, r.sets.has(*dest.Address))
	require.Equal(t, 1, count(t, r.fixture, "provider_call", "idempotency_key = ? and status = 'succeeded'", signing.TillAllowlistKey(dest.ID)))

	p = settle(t, r, p.ID)
	require.Equal(t, statusCompleted, p.Status)
	require.Equal(t, 1, r.chain.signed())
	require.Equal(t, 1, topicCount(t, r.fixture, TopicCompleted))
	require.Equal(t, 1, count(t, r.fixture, "ledger_transaction", "kind = ? and payout_id = ?", ledger.KindPayoutComplete, p.ID))
	_, err := fees.NewReleaser(r.d.App.DB, nil).ReleaseOnce(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 9_700, treasury(t, r.fixture))
	testdb.LedgerBalanced(t, r.d)
}

// TestTillPayoutFailureReleases checks a till payout that fails on chain fails the payout once and gives the money back.
func TestTillPayoutFailureReleases(t *testing.T) {
	r := rig(t, transit.StateFailed)
	ctx := context.Background()
	_, p := sendTillPayout(t, r)
	_, err := r.list.RunOnce(ctx)
	require.NoError(t, err)
	p = settle(t, r, p.ID)
	require.Equal(t, statusFailed, p.Status)
	require.Equal(t, 1, topicCount(t, r.fixture, TopicFailed))
	require.Equal(t, 1, count(t, r.fixture, "ledger_transaction", "kind = ? and payout_id = ?", ledger.KindPayoutRelease, p.ID))
	_, err = fees.NewReleaser(r.d.App.DB, nil).ReleaseOnce(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 10_000, treasury(t, r.fixture))
	testdb.LedgerBalanced(t, r.d)
}

// TestAllowlistAddsAndRemoves checks waiting, shared and Solana destinations, a Privy outage, and that an address is
// taken off only once no live destination needs it, with five replicas at once.
func TestAllowlistAddsAndRemoves(t *testing.T) {
	r := rig(t, transit.StateConfirmed)
	ctx := context.Background()
	run := func() {
		for _, err := range replicas(func() error { _, err := r.list.RunOnce(ctx); return err }) {
			require.NoError(t, err)
		}
	}
	young, _, err := r.svc.CreateDestination(ctx, r.who, destinationRequest{
		Kind: kindUSDC, Label: "new", ChainID: testdb.ChainBase, Address: "0x00000000000000000000000000000000000000D4",
	})
	require.NoError(t, err)
	r.sets.fail = true
	dest := usdcDestination(t, r.fixture)
	run()
	require.Equal(t, 1, count(t, r.fixture, "provider_call", "idempotency_key = ? and status = 'unknown'", signing.TillAllowlistKey(dest.ID)))
	r.sets.fail = false
	run()
	require.True(t, r.sets.has(*dest.Address))
	require.False(t, r.sets.has(*young.Address))

	other := testdb.App(t, r.d.Admin)
	twin := model.PayoutDestination{
		AppID: other.AppID, Kind: kindUSDC, Label: "twin", ChainID: dest.ChainID, Address: dest.Address,
		Status: "active", RequestedBy: r.who.RequestedBy, CreatedAt: time.Now().Add(-25 * time.Hour), ActiveFrom: time.Now().Add(-time.Hour),
	}
	_, err = r.d.Admin.NewInsert().Model(&twin).Returning("*").Exec(ctx)
	require.NoError(t, err)
	owner := "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
	sol, _, err := r.svc.CreateDestination(ctx, r.who, destinationRequest{Kind: kindUSDC, Label: "sol", ChainID: testdb.ChainSolana, Address: owner})
	require.NoError(t, err)
	ripen(t, r.fixture, sol.ID)
	run()
	adds, _ := r.sets.counts()
	require.Equal(t, 2, adds)
	value, err := allowlistValue(ctx, r.d.App, sol)
	require.NoError(t, err)
	require.NotEqual(t, owner, value)
	require.True(t, r.sets.has(value))

	_, err = r.svc.RemoveDestination(ctx, r.who, dest.ID)
	require.NoError(t, err)
	run()
	_, removes := r.sets.counts()
	require.Zero(t, removes)
	require.True(t, r.sets.has(*dest.Address))
	_, err = r.d.Admin.NewUpdate().Model((*model.PayoutDestination)(nil)).Set("status = 'removed'").Set("removed_at = now()").
		Where("id = ?", twin.ID).Exec(ctx)
	require.NoError(t, err)
	run()
	_, removes = r.sets.counts()
	require.Equal(t, 1, removes)
	require.False(t, r.sets.has(*dest.Address))
	require.Equal(t, 2, count(t, r.fixture, "provider_call", "operation = ? and status = 'succeeded'", opAllowlistRemove))
}

// TestReservePayoutIsNotRunByTransit checks a payout over the spending limit stays with the reserve signers and the
// till executor never signs it.
func TestReservePayoutIsNotRunByTransit(t *testing.T) {
	r := rig(t, transit.StateConfirmed)
	ctx := context.Background()
	dest := usdcDestination(t, r.fixture)
	_, err := r.list.RunOnce(ctx)
	require.NoError(t, err)
	_, _, err = r.svc.Create(ctx, r.who, "big", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: r.assets.USDCBase, Amount: model.NewAmount(800)})
	require.NoError(t, err)
	_, err = r.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Len(t, r.queue.proposed, 1)
	for _, err := range replicas(func() error { _, err := r.exec.RunOnce(ctx); return err }) {
		require.NoError(t, err)
	}
	require.Zero(t, r.chain.signed())
	require.Zero(t, count(t, r.fixture, "movement_leg", "true"))
	testdb.LedgerBalanced(t, r.d)
}

// TestPayoutRoutesNeedSecretKeyAndScope refuses payouts to publishable keys and keys without the payout scopes, and
// refuses every key, however scoped, adding or removing a payout destination.
func TestPayoutRoutesNeedSecretKeyAndScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	caller := func(*gin.Context) (Caller, error) { return Caller{AppID: 1}, nil }
	call := func(key kitkey.Row, method, path string) *httptest.ResponseRecorder {
		r := gin.New()
		deps := httpapi.Deps{Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
		Module(nil, caller, nil)(deps, httpapi.Routes{API: r.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key})), Admin: r.Group("/admin/v1"), Internal: r.Group("/internal/v1")})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(`{}`)))
		return w
	}
	public := kitkey.Row{Kind: kitkey.KindPublishable, Scopes: kitkey.Scopes}
	readOnly := kitkey.Row{Kind: kitkey.KindSecret, Scopes: []string{kitkey.ScopePayoutsRead}}
	full := kitkey.Row{Kind: kitkey.KindSecret, Scopes: kitkey.Scopes}
	none := kitkey.Row{Kind: kitkey.KindSecret}
	require.Equal(t, http.StatusForbidden, call(public, http.MethodPost, "/v1/payouts").Code)
	require.Equal(t, http.StatusForbidden, call(readOnly, http.MethodPost, "/v1/payouts").Code)
	require.Equal(t, http.StatusForbidden, call(none, http.MethodGet, "/v1/payouts").Code)
	for _, route := range [][2]string{{http.MethodPost, "/v1/payout-destinations"}, {http.MethodDelete, "/v1/payout-destinations/x"}} {
		for _, key := range []kitkey.Row{public, readOnly, full} {
			w := call(key, route[0], route[1])
			require.Equal(t, http.StatusForbidden, w.Code, route)
			var e httperror.Response
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e))
			require.Equal(t, CodeDestinationConsoleOnly, e.Error.Code, route)
		}
	}
}

// TestConsolePayout checks the service route makes a payout for the console user named in requested_by through the same path as an API key, replays one key, needs requested_by and is held for approval like any other.
func TestConsolePayout(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	policy(t, f, 1)
	asker := consoleUser(t, f.d.Admin)
	caller := func(*gin.Context) (Caller, error) {
		return Caller{AppID: f.app.AppID, ActorType: audit.ActorSystem, ActorID: "vendoring-service"}, nil
	}
	h := &Handler{svc: f.svc, caller: caller, deps: httpapi.Deps{Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/payouts", h.serviceCreatePayout)
	send := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/payouts", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(idempotencyHeader, key)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	body := `{"destination_id":"` + dest.ID.String() + `","source":"treasury","amount":"1000","requested_by":"` + asker.ID.String() + `"}`

	first := send("console-1", body)
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	var made PayoutView
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &made))
	require.EqualValues(t, 1, made.ApprovalsRequired)
	again := send("console-1", body)
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	require.JSONEq(t, first.Body.String(), again.Body.String())
	require.Equal(t, 1, count(t, f, "payout", "idempotency_key = 'console-1'"))

	row, err := f.svc.Payout(ctx, f.app.AppID, made.ID)
	require.NoError(t, err)
	require.Equal(t, asker.ID, row.RequestedBy)
	require.Equal(t, f.assets.USDCBase, row.AssetID, "a USDC destination is paid in USDC on its chain")
	_, err = f.svc.Approve(ctx, f.app.AppID, made.ID, asker.ID)
	require.ErrorIs(t, err, errOwnRequest)

	require.Equal(t, http.StatusBadRequest, send("console-2", `{"destination_id":"`+dest.ID.String()+`","source":"treasury","asset_id":1,"amount":"1"}`).Code)
	require.Equal(t, http.StatusBadRequest, send("", body).Code)
	bank, _, err := f.svc.CreateDestination(ctx, f.who, destinationRequest{Kind: kindBank, Label: "bank", Provider: f.bank.Name(), ProviderAccountRef: "acct-1"})
	require.NoError(t, err)
	require.Equal(t, http.StatusUnprocessableEntity, send("console-3", `{"destination_id":"`+bank.ID.String()+`","source":"treasury","amount":"1","requested_by":"`+asker.ID.String()+`"}`).Code)
	named := `{"destination_id":"` + dest.ID.String() + `","source":"treasury","asset_id":` + strconv.Itoa(f.assets.USDCBase) + `,"amount":"500","requested_by":"` + asker.ID.String() + `"}`
	require.Equal(t, http.StatusCreated, send("console-4", named).Code)
}

// TestApprovals checks an open reserve payout lists its signing progress and a closed one drops off the list.
func TestApprovals(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	empty, err := f.svc.Approvals(ctx, f.app.AppID)
	require.NoError(t, err)
	require.Empty(t, empty)
	dest := usdcDestination(t, f)
	p, _, err := f.svc.Create(ctx, f.who, "approve-me", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(2_000)})
	require.NoError(t, err)
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Len(t, f.queue.proposed, 1)
	proposal := model.ReserveProposal{MovementID: f.queue.proposed[0].ID, PlatformWalletID: f.reserve.ID, ChainID: testdb.ChainBase}
	_, err = f.d.Admin.NewInsert().Model(&proposal).Returning("id").Exec(ctx)
	require.NoError(t, err)
	_, err = f.d.Admin.NewRaw("insert into reserve_proposal_signature (reserve_proposal_id, signer_address) values (?, ?)", proposal.ID, "0x00000000000000000000000000000000000000c3").Exec(ctx)
	require.NoError(t, err)

	got, err := f.svc.Approvals(ctx, f.app.AppID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, p.ID, got[0].ID)
	require.Equal(t, statusHeld, got[0].Status)
	require.Equal(t, f.who.RequestedBy, got[0].RequestedBy)
	require.Equal(t, "pending", *got[0].ProposalStatus)
	require.Equal(t, 1, got[0].Signatures)
	require.Equal(t, 2, *got[0].Threshold)

	_, err = f.svc.Cancel(ctx, f.app.AppID, p.ID, audit.Actor{Type: audit.ActorPlatformUser, ID: uuid.NewString()})
	require.NoError(t, err)
	got, err = f.svc.Approvals(ctx, f.app.AppID)
	require.NoError(t, err)
	require.Empty(t, got)
}

// TestStaffPayouts checks staff list every payout with its business and reserve transaction, filter by status, business and time, and read one by id.
func TestStaffPayouts(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	first, _, err := f.svc.Create(ctx, f.who, "staff-1", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(2_000)})
	require.NoError(t, err)
	_, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Len(t, f.queue.proposed, 1)
	proposal := model.ReserveProposal{MovementID: f.queue.proposed[0].ID, PlatformWalletID: f.reserve.ID, ChainID: testdb.ChainBase}
	_, err = f.d.Admin.NewInsert().Model(&proposal).Returning("id").Exec(ctx)
	require.NoError(t, err)
	second, _, err := f.svc.Create(ctx, f.who, "staff-2", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(3_000)})
	require.NoError(t, err)
	_, err = f.svc.Cancel(ctx, f.app.AppID, second.ID, audit.Actor{Type: audit.ActorPlatformUser, ID: uuid.NewString()})
	require.NoError(t, err)

	page := store.Page{Limit: 1}
	rows, err := f.svc.StaffPayouts(ctx, PayoutFilter{}, page)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, second.ID, rows[0].ID)

	held, err := f.svc.StaffPayouts(ctx, PayoutFilter{Status: statusHeld}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Len(t, held, 1)
	views, err := f.svc.StaffViews(ctx, held)
	require.NoError(t, err)
	require.Equal(t, first.ID, views[0].ID)
	require.Equal(t, f.app.AppID, views[0].AppID)
	require.Equal(t, proposal.ID, *views[0].ProposalID)
	require.Equal(t, "pending", *views[0].ProposalStatus)

	otherApp := f.app.AppID + 1000
	none, err := f.svc.StaffPayouts(ctx, PayoutFilter{AppID: &otherApp}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, none)
	later := time.Now().Add(time.Hour)
	none, err = f.svc.StaffPayouts(ctx, PayoutFilter{Window: httpapi.Window{From: &later}}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, none)

	got, err := f.svc.StaffPayout(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, statusCancelled, got.Status)
	_, err = f.svc.StaffPayout(ctx, uuid.New())
	require.ErrorIs(t, err, store.ErrNotFound)
}

// policy saves an approval policy for the fixture's app: payouts of 0.001 USD (1000 base units) or more need the given number of approvals.
func policy(t *testing.T, f fixture, approvals int16) model.PayoutApprovalPolicy {
	t.Helper()
	threshold, admins := decimal.RequireFromString("0.001"), true
	row, err := f.svc.SavePolicy(context.Background(), f.who, policyRequest{
		ThresholdUSD: &threshold, ApprovalsRequired: &approvals, AdminsMayApprove: &admins, RequestedBy: f.who.RequestedBy,
	})
	require.NoError(t, err)
	return row
}

// TestApprovalPolicy checks an unsaved policy reads as off and that saving the same policy twice writes and audits once.
func TestApprovalPolicy(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	off, err := f.svc.Policy(ctx, f.app.AppID)
	require.NoError(t, err)
	require.Zero(t, off.ApprovalsRequired)
	require.True(t, off.UpdatedAt.IsZero())
	require.Nil(t, policyView(off, false).UpdatedBy)

	for _, err := range replicas(func() error { policy(t, f, 2); return nil }) {
		require.NoError(t, err)
	}
	first := policy(t, f, 2)
	again := policy(t, f, 2)
	require.True(t, first.UpdatedAt.Equal(again.UpdatedAt))
	require.Equal(t, 1, count(t, f, "audit_event", "action = 'payout_approval_policy.saved'"))
	changed := policy(t, f, 1)
	require.EqualValues(t, 1, changed.ApprovalsRequired)
	require.Equal(t, 2, count(t, f, "audit_event", "action = 'payout_approval_policy.saved'"))
	saved, err := f.svc.Policy(ctx, f.app.AppID)
	require.NoError(t, err)
	require.True(t, saved.ThresholdUSD.Equal(decimal.RequireFromString("0.001")))
	require.True(t, saved.AdminsMayApprove)

	negative, approvals, admins := decimal.RequireFromString("-1"), int16(1), false
	_, err = f.svc.SavePolicy(ctx, f.who, policyRequest{ThresholdUSD: &negative, ApprovalsRequired: &approvals, AdminsMayApprove: &admins, RequestedBy: f.who.RequestedBy})
	require.Error(t, err)
}

// TestPayoutWaitsForApprovals checks a payout under the threshold is sent as before, one at the threshold waits and asks for approval once, the requester cannot approve, a repeated approval counts once and the last needed approval lets it go and announces it once.
func TestPayoutWaitsForApprovals(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	policy(t, f, 2)
	small, _, err := f.svc.Create(ctx, f.who, "small", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(300)})
	require.NoError(t, err)
	require.Zero(t, small.ApprovalsRequired)
	big, _, err := f.svc.Create(ctx, f.who, "big", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1_000)})
	require.NoError(t, err)
	require.EqualValues(t, 2, big.ApprovalsRequired)
	require.EqualValues(t, 2, payoutView(big).ApprovalsRequired)
	_, created, err := f.svc.Create(ctx, f.who, "big", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1_000)})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, 1, topicCount(t, f, TopicApprovalRequested))
	require.Equal(t, 1, topicCount(t, f, TopicApprovalRequestedEmail))
	policy(t, f, 0)

	n, err := f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoError(t, f.svc.dispatch(ctx, f.app.AppID, big.ID))
	big, err = f.svc.Payout(ctx, f.app.AppID, big.ID)
	require.NoError(t, err)
	require.Equal(t, statusRequested, big.Status)
	_, err = f.svc.Approve(ctx, f.app.AppID, small.ID, consoleUser(t, f.d.Admin).ID)
	require.ErrorIs(t, err, errNotWaiting)
	_, err = f.svc.Approve(ctx, f.app.AppID, uuid.New(), consoleUser(t, f.d.Admin).ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = f.svc.Approve(ctx, f.app.AppID, big.ID, f.who.RequestedBy)
	require.ErrorIs(t, err, errOwnRequest)
	first, second := consoleUser(t, f.d.Admin), consoleUser(t, f.d.Admin)
	for _, err := range replicas(func() error { _, err := f.svc.Approve(ctx, f.app.AppID, big.ID, first.ID); return err }) {
		require.NoError(t, err)
	}
	view, err := f.svc.Approve(ctx, f.app.AppID, big.ID, first.ID)
	require.NoError(t, err)
	require.True(t, view.AwaitingApproval)
	require.Len(t, view.Decisions, 1)
	require.Equal(t, first.ID, view.Decisions[0].DecidedBy)
	require.Nil(t, view.ApprovedAt)
	require.Zero(t, topicCount(t, f, TopicApproved))
	n, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, n)
	waiting, err := f.svc.Approvals(ctx, f.app.AppID)
	require.NoError(t, err)
	require.Len(t, waiting, 2)
	require.True(t, waiting[0].AwaitingApproval)
	require.False(t, waiting[1].AwaitingApproval)

	view, err = f.svc.Approve(ctx, f.app.AppID, big.ID, second.ID)
	require.NoError(t, err)
	require.False(t, view.AwaitingApproval)
	require.NotNil(t, view.ApprovedAt)
	require.Len(t, view.Decisions, 2)
	again, err := f.svc.Approve(ctx, f.app.AppID, big.ID, second.ID)
	require.NoError(t, err)
	require.True(t, view.ApprovedAt.Equal(*again.ApprovedAt))
	_, err = f.svc.Approve(ctx, f.app.AppID, big.ID, consoleUser(t, f.d.Admin).ID)
	require.ErrorIs(t, err, errNotWaiting)
	_, err = f.svc.Reject(ctx, f.app.AppID, big.ID, first.ID, "")
	require.ErrorIs(t, err, errNotWaiting)
	require.Equal(t, 2, count(t, f, "audit_event", "action = 'payout.approved'"))
	require.Equal(t, 2, count(t, f, "payout_decision", "decision = 'approved'"))
	require.Equal(t, 1, topicCount(t, f, TopicApproved))
	require.Equal(t, 1, topicCount(t, f, TopicApprovalDecidedEmail))
	var raw []byte
	require.NoError(t, f.d.Admin.NewSelect().Table("outbox").Column("payload").Where("topic = ?", TopicApprovalDecidedEmail).Scan(ctx, &raw))
	var mail ApprovalEmail
	require.NoError(t, json.Unmarshal(raw, &mail))
	require.Equal(t, "0.001", mail.Amount)
	require.Equal(t, decisionApproved, mail.Decision)
	require.Equal(t, second.ID, *mail.DecidedBy)
	require.Equal(t, f.who.RequestedBy, mail.RequestedBy)
	require.NotNil(t, mail.Payout.ApprovedAt)

	n, err = f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	big, err = f.svc.Payout(ctx, f.app.AppID, big.ID)
	require.NoError(t, err)
	require.Equal(t, statusHeld, big.Status)
	require.Len(t, f.queue.proposed, 1)
	testdb.LedgerBalanced(t, f.d)
}

// TestRejectedPayoutIsCancelled checks a rejection, repeated on every replica, cancels the payout once, gives the held amount back and sends payout.failed and payout.rejected once.
func TestRejectedPayoutIsCancelled(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dest := usdcDestination(t, f)
	policy(t, f, 1)
	p, _, err := f.svc.Create(ctx, f.who, "no", payoutRequest{DestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase, Amount: model.NewAmount(2_000)})
	require.NoError(t, err)
	require.EqualValues(t, 8_000-heldFee, treasury(t, f))
	_, err = f.svc.Reject(ctx, f.app.AppID, p.ID, f.who.RequestedBy, strings.Repeat("x", maxDecisionReason+1))
	require.Error(t, err)
	for _, err := range replicas(func() error {
		_, err := f.svc.Reject(ctx, f.app.AppID, p.ID, f.who.RequestedBy, "wrong destination")
		return err
	}) {
		require.NoError(t, err)
	}
	view, err := f.svc.Reject(ctx, f.app.AppID, p.ID, f.who.RequestedBy, "wrong destination")
	require.NoError(t, err)
	require.Equal(t, statusCancelled, view.Status)
	require.Equal(t, failureDeclined, *view.FailureCode)
	require.False(t, view.AwaitingApproval)
	require.Len(t, view.Decisions, 1)
	require.Equal(t, decisionRejected, view.Decisions[0].Decision)
	require.EqualValues(t, 10_000-heldFee, treasury(t, f))
	require.Equal(t, 1, topicCount(t, f, TopicFailed))
	require.Equal(t, 1, topicCount(t, f, TopicRejected))
	require.Equal(t, 1, topicCount(t, f, TopicApprovalRequested))
	require.Equal(t, 1, count(t, f, "outbox", "topic = ? and payload->>'reason' = 'wrong destination' and payload->'payout'->>'status' = 'cancelled'", TopicApprovalDecidedEmail))
	require.Zero(t, topicCount(t, f, TopicApproved))
	require.Equal(t, 1, count(t, f, "audit_event", "action = 'payout.rejected' and actor_type = 'console_user'"))
	_, err = f.svc.Approve(ctx, f.app.AppID, p.ID, consoleUser(t, f.d.Admin).ID)
	require.ErrorIs(t, err, errNotWaiting)
	n, err := f.svc.DispatchOnce(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, n)
	testdb.LedgerBalanced(t, f.d)
}
