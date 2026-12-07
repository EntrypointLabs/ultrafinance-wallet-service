// Runs the approval and claim workers and staff sweeps against a real Postgres with fakes: approvals are signed once
// per account, an earlier approval is recorded without signing, a lost answer keeps its nonce, failures wait and alert
// once, claims go out only above the minimum, and sweeps go only to the till, keep the builder's minimum and book
// exactly what landed.

package builderfee_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/builderfee"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// builderAddr is the builder wallet's address in these tests.
const builderAddr = "0x00000000000000000000000000000000000000b1"

// fakeVenue stands in for Hyperliquid: it remembers each account's approved fee and counts what was signed and claimed.
type fakeVenue struct {
	mu        sync.Mutex
	approved  map[string]int
	nonces    map[string][]int64
	submitErr error
	unclaimed string
	claims    int
	claimErr  error
}

// newVenue returns a fake venue where nothing is approved yet.
func newVenue() *fakeVenue {
	return &fakeVenue{approved: map[string]int{}, nonces: map[string][]int64{}, unclaimed: "0"}
}

// ApproveBuilderFee returns an action that names the account and nonce.
func (f *fakeVenue) ApproveBuilderFee(from, _ string, _ int, nonce int64) (hyperliquid.Action, error) {
	return hyperliquid.Action{Signer: from, Nonce: nonce}, nil
}

// SignAndSubmit records the nonce signed and, unless told to fail, approves the account at the cap.
func (f *fakeVenue) SignAndSubmit(_ context.Context, a hyperliquid.Action) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonces[a.Signer] = append(f.nonces[a.Signer], a.Nonce)
	if f.submitErr != nil {
		return f.submitErr
	}
	f.approved[a.Signer] = 100
	return nil
}

// MaxBuilderFee returns the fee the account approved.
func (f *fakeVenue) MaxBuilderFee(_ context.Context, user, _ string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.approved[user], nil
}

// UnclaimedRewards returns the canned unclaimed amount.
func (f *fakeVenue) UnclaimedRewards(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unclaimed, nil
}

// ClaimRewards returns a claim for account at nonce.
func (f *fakeVenue) ClaimRewards(account string, nonce int64) (hyperliquid.L1Action, error) {
	return hyperliquid.L1Action{Signer: account, Nonce: nonce, ConnectionID: "0x01", TypedData: []byte(`{}`)}, nil
}

// SubmitL1 counts a claim and returns the canned error.
func (f *fakeVenue) SubmitL1(context.Context, hyperliquid.L1Action, hyperliquid.Signature) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	return f.claimErr
}

// sent returns the nonces signed for account.
func (f *fakeVenue) sent(account string) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.nonces[account]...)
}

// fakeSigner returns a 65-byte signature and counts the accounts it signed for.
type fakeSigner struct {
	mu     sync.Mutex
	signed []string
}

// SignTypedData records the account and returns a blank signature.
func (s *fakeSigner) SignTypedData(_ context.Context, account string, _ []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signed = append(s.signed, account)
	return make([]byte, 65), nil
}

// alerts counts approval alerts by venue account.
type alerts struct {
	mu   sync.Mutex
	seen map[uuid.UUID]int
}

// BuilderApprovalFailing records one alert.
func (a *alerts) BuilderApprovalFailing(_ context.Context, _ int, venueAccountID uuid.UUID, _ int, _ error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen[venueAccountID]++
	return nil
}

// fixture holds the database and the rows the tests share.
type fixture struct {
	t   *testing.T
	d   testdb.DB
	app model.App
	n   int
}

// newFixture creates the database, an app with a perp fee and the active builder wallet.
func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, d: testdb.New(t)}
	testdb.Seed(t, f.d.Admin)
	f.app = f.feeApp(30)
	addr := builderAddr
	w := model.PlatformWallet{
		Role: "builder", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "builder", Address: &addr,
		PrivyWalletID: ledger.Ptr("privy-builder"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := f.d.Admin.NewInsert().Model(&w).Exec(context.Background())
	require.NoError(t, err)
	return f
}

// feeApp creates an app charging perp tenths of a basis point.
func (f *fixture) feeApp(perp int) model.App {
	app := testdb.App(f.t, f.d.Admin)
	user := testdb.ConsoleUser(f.t, f.d.Admin)
	_, err := f.d.Admin.ExecContext(context.Background(), `insert into app_trading_fee (app_id, version, changed_by, perp_fee_tenth_bps, spot_fee_tenth_bps)
		values (?, 1, ?, ?, 0)`, app.AppID, user.ID, perp)
	require.NoError(f.t, err)
	return app
}

// account creates a customer of app with a Hyperliquid account, activated or not.
func (f *fixture) account(app model.App, activated bool) model.VenueAccount {
	f.n++
	customer := testdb.Customer(f.t, f.d.Admin, app)
	va := model.VenueAccount{
		AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid",
		AccountAddress: "0x" + uuid.NewString()[:8] + "00000000000000000000000000000000",
	}
	if activated {
		va.ActivatedAt = ledger.Ptr(time.Now())
	}
	_, err := f.d.Admin.NewInsert().Model(&va).Returning("*").Exec(context.Background())
	require.NoError(f.t, err)
	return va
}

// approval reads an account's builder_approval row.
func (f *fixture) approval(va model.VenueAccount) builderfee.Approval {
	var row builderfee.Approval
	require.NoError(f.t, f.d.Admin.NewSelect().Model(&row).Where("venue_account_id = ?", va.ID).Scan(context.Background()))
	return row
}

// count counts the rows of table matching where, read as the superuser.
func (f *fixture) count(table, where string, args ...any) int {
	n, err := f.d.Admin.NewSelect().Table(table).Where(where, args...).Count(context.Background())
	require.NoError(f.t, err)
	return int(n)
}

// clearBackoff lets every account be tried again at once, keeping its count of failures.
func (f *fixture) clearBackoff() {
	_, err := f.d.Admin.ExecContext(context.Background(), `update work_backoff set next_attempt_at = now() - interval '1 second'`)
	require.NoError(f.t, err)
}

// TestApprover checks which accounts approve the builder, that replicas sign each once, and how failures are kept.
func TestApprover(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	v := newVenue()
	first, second := f.account(f.app, true), f.account(f.app, true)
	idle := f.account(f.app, false)
	free := f.account(f.feeApp(0), true)
	early := f.account(f.app, true)
	v.approved[early.AccountAddress] = 100

	var wg sync.WaitGroup
	for range 4 {
		a := builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop())
		wg.Go(func() {
			_, err := a.RunOnce(ctx)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	for _, va := range []model.VenueAccount{first, second} {
		require.Len(t, v.sent(va.AccountAddress), 1, "replicas sign each account's approval once")
		row := f.approval(va)
		require.Equal(t, "approved", row.Status)
		require.Equal(t, builderAddr, row.BuilderAddress)
		require.Equal(t, 100, row.MaxFee)
	}
	require.Empty(t, v.sent(early.AccountAddress), "an approval the venue already has is recorded without signing")
	require.Equal(t, "approved", f.approval(early).Status)
	require.Zero(t, f.count("builder_approval", "venue_account_id in (?, ?)", idle.ID, free.ID), "no approval for an inactive account or a business with no fee")
	require.Equal(t, 3, f.count("audit_event", "action = 'builder_fee.approved'"))
	n, err := builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = builderfee.NewApprover(f.d.App.DB, v, 0, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "no cap, no approvals")

	lost := f.account(f.app, true)
	v.submitErr = venue.ErrUnconfirmed
	_, err = builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	row := f.approval(lost)
	require.Equal(t, "sent", row.Status)
	require.NotNil(t, row.Nonce)
	f.clearBackoff()
	_, err = builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	sent := v.sent(lost.AccountAddress)
	require.Len(t, sent, 2)
	require.Equal(t, sent[0], sent[1], "a retry signs the same nonce")

	v.submitErr = errors.New("venue said no")
	al := &alerts{seen: map[uuid.UUID]int{}}
	for range 7 {
		f.clearBackoff()
		_, err = builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).WithAlerter(al).RunOnce(ctx)
		require.NoError(t, err)
	}
	require.Equal(t, map[uuid.UUID]int{lost.ID: 1}, al.seen, "staff are told once, at the fifth failure in a row")
	require.Equal(t, "failed", f.approval(lost).Status)
	_, err = builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	require.Len(t, v.sent(lost.AccountAddress), 9, "a failing account waits before its next try")

	v.submitErr = nil
	f.clearBackoff()
	n, err = builderfee.NewApprover(f.d.App.DB, v, 100, zap.NewNop()).RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, "approved", f.approval(lost).Status)
	require.Zero(t, f.count("work_backoff", "true"))
}

// TestClaimer checks the builder claims only once its rewards reach the minimum, and records each claim it sent.
func TestClaimer(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	v := newVenue()
	s := &fakeSigner{}
	c := builderfee.NewClaimer(f.d.App.DB, v, s, decimal.NewFromInt(1), zap.NewNop())

	v.unclaimed = "0.5"
	n, err := c.RunOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, s.signed)

	v.unclaimed = "12.5"
	n, err = c.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{builderAddr}, s.signed)
	require.Equal(t, 1, f.count("audit_event", "action = 'builder_fee.claimed'"))

	v.claimErr = venue.ErrUnconfirmed
	n, err = c.RunOnce(ctx)
	require.NoError(t, err, "an unknown outcome is settled by the next read of what is unclaimed")
	require.Zero(t, n)
	require.Equal(t, 2, v.claims)

	v.claimErr = errors.New("venue said no")
	_, err = c.RunOnce(ctx)
	require.Error(t, err)
}

// usdc is one USDC in base units.
const usdc = 1_000_000

// tillAddr is the HyperCore till's address in these tests.
const tillAddr = "0x00000000000000000000000000000000000000c1"

// fakeBalances reports a fixed withdrawable balance for the builder.
type fakeBalances struct {
	mu           sync.Mutex
	withdrawable model.Amount
}

// Withdrawable returns the scripted balance.
func (b *fakeBalances) Withdrawable(context.Context, string, int16) (model.Amount, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.withdrawable, nil
}

// sweepMover records each usdSend and plays back scripted outcomes; a nil outcome means the send landed.
type sweepMover struct {
	mu       sync.Mutex
	sends    []string
	outcomes []error
	landed   map[int64]bool
}

// UsdSend records who sent how much to whom and returns the next scripted outcome.
func (m *sweepMover) UsdSend(_ context.Context, from, to string, amount model.Amount, _ int16, nonce int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sends = append(m.sends, from+">"+to+":"+amount.String())
	var out error
	if len(m.outcomes) > 0 {
		out, m.outcomes = m.outcomes[0], m.outcomes[1:]
	}
	if m.landed == nil {
		m.landed = map[int64]bool{}
	}
	m.landed[nonce] = out == nil
	return out
}

// Landed reports whether the send with this nonce went through.
func (m *sweepMover) Landed(_ context.Context, _, _ string, _ model.Amount, _ int16, nonce int64, _ time.Time) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return "", m.landed[nonce], nil
}

// Withdrawable is not used by the movement worker in these tests.
func (m *sweepMover) Withdrawable(context.Context, string, int16) (model.Amount, error) {
	return model.NewAmount(0), nil
}

// sweepEnv holds what the sweep tests share: the builder and till wallets, the USDC asset and a staff admin.
type sweepEnv struct {
	*fixture
	builder model.PlatformWallet
	till    model.PlatformWallet
	asset   model.Asset
	staff   model.PlatformUser
}

// newSweepEnv adds an active HyperCore till and a staff admin to the fixture.
func newSweepEnv(t *testing.T) *sweepEnv {
	f := newFixture(t)
	ctx := context.Background()
	e := &sweepEnv{fixture: f, staff: testdb.PlatformUser(t, f.d.Admin, "admin")}
	require.NoError(t, f.d.Admin.NewSelect().Model(&e.builder).Where("role = 'builder'").Scan(ctx))
	addr := tillAddr
	e.till = model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "core till", Address: &addr,
		PrivyWalletID: ledger.Ptr("privy-till"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := f.d.Admin.NewInsert().Model(&e.till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, f.d.Admin.NewSelect().Model(&e.asset).Where("chain_id = ?", testdb.ChainHyperCore).Where("unit = 'USDC'").Scan(ctx))
	return e
}

// fund books amount into the builder's wallet holding as an equity contribution, posted by staff.
func (e *sweepEnv) fund(amount int64, key string) {
	ctx := context.Background()
	holding, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.asset.ID, PlatformWalletID: &e.builder.ID})
	require.NoError(e.t, err)
	equity, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(e.t, err)
	_, err = ledger.Post(ctx, e.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, key),
		ActorType: ledger.ActorPlatformUser, ActorID: e.staff.ID.String(), ReasonCode: "test_funding",
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(e.t, err)
}

// holding returns what the ledger shows a platform wallet holding in USDC.
func (e *sweepEnv) holding(walletID uuid.UUID) int64 {
	ctx := context.Background()
	acct, err := ledger.EnsureAccount(ctx, e.d.Admin, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.asset.ID, PlatformWalletID: &walletID})
	require.NoError(e.t, err)
	bal, err := ledger.Balance(ctx, e.d.Admin, acct.ID)
	require.NoError(e.t, err)
	return bal.BigInt().Int64()
}

// TestSweeps checks a sweep goes only to the till, keeps the builder's minimum and the ledger's balance, repeats
// safely, lets one of several racing requests through, and books exactly what landed.
func TestSweeps(t *testing.T) {
	ctx := context.Background()
	e := newSweepEnv(t)
	e.fund(500*usdc, "first")
	venue := &fakeBalances{withdrawable: model.NewAmount(500 * usdc)}
	sw := builderfee.NewSweeper(e.d.App.DB, venue)
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: e.staff.ID.String()}
	ask := func(key string, amount int64) (builderfee.Sweep, error) {
		return sw.Request(ctx, actor, e.staff.ID, key, builderfee.SweepInput{Amount: model.NewAmount(amount), ReasonCode: "settle"})
	}

	_, err := ask("zero", 0)
	require.Error(t, err)
	_, err = ask("too-much-for-venue", 450*usdc)
	require.ErrorContains(t, err, "minimum", "the builder keeps 100 USDC on the venue")
	_, err = ask("too-much-for-ledger", 600*usdc)
	require.ErrorContains(t, err, "ledger holds")

	first, err := ask("k1", 300*usdc)
	require.NoError(t, err)
	require.Equal(t, "requested", first.Status)
	require.Equal(t, e.till.ID, first.TillWalletID)
	again, err := ask("k1", 300*usdc)
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID, "the same key returns the same sweep")
	_, err = ask("k1", 200*usdc)
	require.ErrorContains(t, err, "different sweep")
	require.Equal(t, 1, e.count("builder_sweep", "true"))
	require.Equal(t, 1, e.count("audit_event", "action = 'builder_fee.sweep_requested'"))
	_, err = ask("k2", 150*usdc)
	require.ErrorContains(t, err, "minimum", "open sweeps count against the balance")

	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 5 {
		wg.Go(func() {
			if _, err := ask(fmt.Sprintf("race-%d", i), 100*usdc); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, won, "only one racing sweep fits under the minimum")

	mover := &sweepMover{}
	worker := movement.NewWorker(e.d.App.DB, mover, signing.NewGate(nil), builderfee.Completers(nil), zap.NewNop())
	n, err := worker.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	want := []string{builderAddr + ">" + tillAddr + ":300000000", builderAddr + ">" + tillAddr + ":100000000"}
	require.ElementsMatch(t, want, mover.sends, "every sweep goes from the builder to the till")
	done, err := sw.Get(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", done.Status)
	require.Equal(t, int64(100*usdc), e.holding(e.builder.ID))
	require.Equal(t, int64(400*usdc), e.holding(e.till.ID))
	require.Equal(t, 2, e.count("ledger_transaction", "kind = 'builder_sweep'"))
	require.Equal(t, 2, e.count("audit_event", "action = 'builder_fee.sweep_completed'"))
	n, err = worker.RunOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "a finished sweep is never sent again")

	e.fund(500*usdc, "second")
	venue.withdrawable = model.NewAmount(600 * usdc)
	failed, err := ask("k3", 200*usdc)
	require.NoError(t, err)
	mover.outcomes = []error{errors.New("venue said no")}
	_, err = worker.RunOnce(ctx)
	require.NoError(t, err)
	failed, err = sw.Get(ctx, failed.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.Status)
	require.Equal(t, int64(600*usdc), e.holding(e.builder.ID), "a refused send books nothing")
	require.Equal(t, 1, e.count("audit_event", "action = 'builder_fee.sweep_failed'"))
	retry, err := ask("k4", 400*usdc)
	require.NoError(t, err, "a failed sweep no longer holds the balance back")
	e.clearBackoff()
	_, err = worker.RunOnce(ctx)
	require.NoError(t, err)
	retry, err = sw.Get(ctx, retry.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", retry.Status)
	require.Equal(t, int64(200*usdc), e.holding(e.builder.ID))
	require.Equal(t, int64(800*usdc), e.holding(e.till.ID))

	list, err := sw.List(ctx, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list, 4)
	require.Equal(t, retry.ID, list[0].ID, "newest first")
	testdb.LedgerBalanced(t, e.d)
}

// TestSweepNeedsBuilderAndOneTill checks a sweep is refused without an active builder or with more than one HyperCore till.
func TestSweepNeedsBuilderAndOneTill(t *testing.T) {
	ctx := context.Background()
	e := newSweepEnv(t)
	e.fund(500*usdc, "only")
	sw := builderfee.NewSweeper(e.d.App.DB, &fakeBalances{withdrawable: model.NewAmount(500 * usdc)})
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: e.staff.ID.String()}
	in := builderfee.SweepInput{Amount: model.NewAmount(10 * usdc), ReasonCode: "settle"}

	addr := "0x00000000000000000000000000000000000000c2"
	second := model.PlatformWallet{Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "second", Address: &addr, PrivyWalletID: ledger.Ptr("privy-till-2"), Status: "active", ActivatedAt: ledger.Ptr(time.Now())}
	_, err := e.d.Admin.NewInsert().Model(&second).Returning("*").Exec(ctx)
	require.NoError(t, err)
	_, err = sw.Request(ctx, actor, e.staff.ID, "two-tills", in)
	require.ErrorContains(t, err, "exactly one active HyperCore till")
	_, err = e.d.Admin.NewUpdate().Model((*model.PlatformWallet)(nil)).Set("status = 'retired'").Set("retired_at = now()").Where("id = ?", second.ID).Exec(ctx)
	require.NoError(t, err)

	_, err = e.d.Admin.NewUpdate().Model((*model.PlatformWallet)(nil)).Set("status = 'paused'").Set("paused_reason = 'test'").Where("id = ?", e.builder.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = sw.Request(ctx, actor, e.staff.ID, "paused-builder", in)
	require.ErrorContains(t, err, "no builder wallet is active")
	require.Zero(t, e.count("builder_sweep", "true"))
}
