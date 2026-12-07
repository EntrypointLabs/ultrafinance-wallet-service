// Tests for fee holds against a real Postgres 18: a hold comes out of the treasury once, a fee inside the hold is
// paid from it and the rest goes back once the movement is closed, a fee above the hold takes the rest from the
// treasury, a fee nobody can cover is charged in part and recorded and reported once, replicas racing on every
// step post once, and a release round pages past holds still in flight. The estimator prices gas and Circle fees
// with the margin. Every unit nets to zero after.

package fees

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
)

// staticPrices answers every price question with one fixed rate, or an error when broken is set.
type staticPrices struct {
	rate   decimal.Decimal
	broken bool
}

// Rate returns the fixed rate and a test source name.
func (s staticPrices) Rate(context.Context, string, string) (decimal.Decimal, string, error) {
	if s.broken {
		return decimal.Decimal{}, "", errors.New("no price")
	}
	return s.rate, "test-feed", nil
}

// oneWei quotes a fee cap of one wei per unit of gas.
type oneWei struct{}

// SuggestFees returns the fixed quote.
func (oneWei) SuggestFees(context.Context) (evm.FeeQuote, error) {
	return evm.FeeQuote{TipCap: big.NewInt(1), FeeCap: big.NewInt(1)}, nil
}

// fixedQuote is Circle quoting 1 bps plus a 200000 unit forwarding fee for fast transfers.
type fixedQuote struct{}

// Fees returns the fixed quote.
func (fixedQuote) Fees(context.Context, cctp.FeeQuery) ([]cctp.RouteFee, error) {
	return []cctp.RouteFee{{FinalityThreshold: cctp.FinalityFast, MinimumFeeBps: 1, ForwardFee: &cctp.ForwardFee{High: 200_000}}}, nil
}

// alerts counts the shortfalls reported to staff.
type alerts struct {
	mu   sync.Mutex
	seen []Shortfall
}

// FeeShortfall records the shortfall.
func (a *alerts) FeeShortfall(_ context.Context, s Shortfall) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, s)
	return nil
}

// count returns how many shortfalls were reported.
func (a *alerts) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.seen)
}

// fixture holds the shared database and the services under test.
type fixture struct {
	t       *testing.T
	d       testdb.DB
	assets  testdb.Assets
	svc     *Service
	alert   *alerts
	reserve uuid.UUID
}

// insert writes a fixture row as the superuser and reads back database defaults.
func (f fixture) insert(row any) {
	f.t.Helper()
	_, err := f.d.Admin.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(f.t, err)
}

// address returns a fresh lowercase EVM address.
func address() string {
	return "0x" + (strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", ""))[:40]
}

// business makes an app with a funded treasury and a queued sweep movement into the reserve, and returns the app, its hold reference and treasury.
func (f fixture) business(funds int64) (model.App, Ref, model.LedgerAccount) {
	f.t.Helper()
	app := testdb.App(f.t, f.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
	f.insert(&dep)
	treasury := testdb.FundTreasury(f.t, f.d, app, f.assets.USDCBase, model.NewAmount(funds))
	mv := model.Movement{
		AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
		FromDepositAddressID: &dep.ID, ToPlatformWalletID: &f.reserve, IdempotencyKey: uuid.NewString(),
	}
	f.insert(&mv)
	return app, Ref{AppID: app.AppID, MovementID: &mv.ID}, treasury
}

// balance reads an account's balance as the superuser.
func (f fixture) balance(id uuid.UUID) int64 {
	f.t.Helper()
	b, err := ledger.Balance(context.Background(), f.d.Admin, id)
	require.NoError(f.t, err)
	return b.BigInt().Int64()
}

// held returns the balance of an app's fee hold account.
func (f fixture) held(appID int) int64 {
	f.t.Helper()
	acct, err := ledger.EnsureAccount(context.Background(), f.d.Admin, ledger.AccountKey{Kind: ledger.AccountBusinessFeeHeld, Unit: Unit, AppID: &appID})
	require.NoError(f.t, err)
	return f.balance(acct.ID)
}

// hold posts a hold for ref in its own transaction.
func (f fixture) hold(ref Ref, amount int64) error {
	return f.d.App.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		return f.svc.Hold(ctx, tx, ref, model.NewAmount(amount))
	})
}

// settle charges a fee for ref in its own transaction.
func (f fixture) settle(ref Ref, key string, amount int64) error {
	return f.d.App.RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		return f.svc.Settle(ctx, tx, Charge{
			Kind: ledger.KindFeeCharge, Ref: ref, MovementID: ref.MovementID, Key: key,
			Amount: model.NewAmount(amount), Rate: decimal.NewFromInt(1), RateSource: "test",
		})
	})
}

// finish marks a movement completed.
func (f fixture) finish(ref Ref) {
	f.t.Helper()
	_, err := f.d.Admin.ExecContext(context.Background(), "update movement set status = 'completed', completed_at = now() where id = ?", *ref.MovementID)
	require.NoError(f.t, err)
}

// count returns how many ledger transactions use a key.
func (f fixture) count(key string) int {
	f.t.Helper()
	n, err := f.d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", key).Count(context.Background())
	require.NoError(f.t, err)
	return int(n)
}

// replicas runs fn from five goroutines at once, as five replicas would, and returns their errors.
func replicas(fn func() error) []error {
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	return errs
}

// TestFees runs the hold, charge and release steps against one database.
func TestFees(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	a := &alerts{}
	f := fixture{t: t, d: d, assets: testdb.Seed(t, d.Admin), svc: NewService(a, nil, nil), alert: a}
	reserve := model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "reserve", Address: ledger.Ptr(address()),
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr(uuid.NewString()), Status: "active",
	}
	f.insert(&reserve)
	f.reserve = reserve.ID
	rel := NewReleaser(d.App.DB, nil)

	t.Run("a fee inside the hold is paid from it and the rest goes back once", func(t *testing.T) {
		app, ref, treasury := f.business(1_000)
		for _, err := range replicas(func() error { return f.hold(ref, 100) }) {
			require.NoError(t, err)
		}
		require.Equal(t, 1, f.count(ledger.Key(ledger.KindFeeHold, ref.ID())))
		require.EqualValues(t, 900, f.balance(treasury.ID))
		for _, err := range replicas(func() error { return f.settle(ref, "fee_charge:a", 60) }) {
			require.NoError(t, err)
		}
		require.EqualValues(t, 900, f.balance(treasury.ID))
		require.EqualValues(t, 40, f.held(app.AppID))

		_, err := rel.ReleaseOnce(ctx)
		require.NoError(t, err)
		require.Zero(t, f.count(ledger.Key(ledger.KindFeeRelease, ref.ID())))
		f.finish(ref)
		for _, err := range replicas(func() error { _, err := rel.ReleaseOnce(ctx); return err }) {
			require.NoError(t, err)
		}
		require.Equal(t, 1, f.count(ledger.Key(ledger.KindFeeRelease, ref.ID())))
		require.EqualValues(t, 940, f.balance(treasury.ID))
		require.Zero(t, f.held(app.AppID))
	})

	t.Run("a fee above the hold takes the rest from the treasury", func(t *testing.T) {
		app, ref, treasury := f.business(1_000)
		require.NoError(t, f.hold(ref, 50))
		require.NoError(t, f.settle(ref, "fee_charge:b", 80))
		require.EqualValues(t, 920, f.balance(treasury.ID))
		require.Zero(t, f.held(app.AppID))
		f.finish(ref)
		_, err := rel.ReleaseOnce(ctx)
		require.NoError(t, err)
		require.Zero(t, f.count(ledger.Key(ledger.KindFeeRelease, ref.ID())))
	})

	t.Run("a hold the treasury cannot cover is refused", func(t *testing.T) {
		_, ref, treasury := f.business(10)
		require.ErrorIs(t, f.hold(ref, 11), ledger.ErrInsufficientFunds)
		require.EqualValues(t, 10, f.balance(treasury.ID))
	})

	t.Run("a fee nobody can cover is charged in part, recorded and reported once", func(t *testing.T) {
		app, ref, treasury := f.business(10)
		require.NoError(t, f.hold(ref, 10))
		for _, err := range replicas(func() error { return f.settle(ref, "fee_charge:c", 25) }) {
			require.NoError(t, err)
		}
		require.NoError(t, f.settle(ref, "fee_charge:c", 25))
		var tx model.LedgerTransaction
		require.NoError(t, d.Admin.NewSelect().Model(&tx).Where("idempotency_key = 'fee_charge:c'").Scan(ctx))
		require.Equal(t, ReasonShortfall, *tx.ReasonCode)
		require.Zero(t, f.balance(treasury.ID))
		require.Zero(t, f.held(app.AppID))
		gaps, err := d.Admin.NewSelect().Table("audit_event").Where("action = ?", ShortfallAction).Where("target_id = 'fee_charge:c'").Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, gaps)
		require.Equal(t, 1, a.count())
		require.Equal(t, "15", a.seen[0].Wanted.Sub(a.seen[0].Charged).String())
	})

	t.Run("a round pages past holds that are still in flight", func(t *testing.T) {
		_, open, _ := f.business(100)
		require.NoError(t, f.hold(open, 5))
		var finished []Ref
		for range 3 {
			_, ref, _ := f.business(100)
			require.NoError(t, f.hold(ref, 5))
			f.finish(ref)
			finished = append(finished, ref)
		}
		small := NewReleaser(d.App.DB, nil)
		small.batch = 1
		n, err := small.ReleaseOnce(ctx)
		require.NoError(t, err)
		require.Equal(t, 3, n)
		for _, ref := range finished {
			require.Equal(t, 1, f.count(ledger.Key(ledger.KindFeeRelease, ref.ID())))
		}
		require.Zero(t, f.count(ledger.Key(ledger.KindFeeRelease, open.ID())))
	})

	testdb.LedgerBalanced(t, d)
}

// TestEstimator checks gas and Circle fees are priced in USDC with the margin, refused when they cannot be, and that an unpriced coin skips the gas hold.
func TestEstimator(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	price := staticPrices{rate: decimal.RequireFromString("3000")}
	est := NewEstimator(d.App, price, map[string]EVMFees{testdb.ChainBase: oneWei{}}, fixedQuote{}, DefaultEstimatorConfig())

	gas, err := est.Gas(ctx, testdb.ChainBase, ActionUSDCTransfer)
	require.NoError(t, err)
	require.Equal(t, "2", gas.String())
	gas, err = est.Gas(ctx, testdb.ChainSolana, ActionUSDCTransfer)
	require.NoError(t, err)
	require.Equal(t, "9199260", gas.String())
	gas, err = est.Gas(ctx, testdb.ChainHyperCore, ActionUSDCTransfer)
	require.NoError(t, err)
	require.True(t, gas.IsZero())
	_, err = est.Gas(ctx, testdb.ChainHyperEVM, ActionUSDCTransfer)
	require.ErrorIs(t, err, ErrEstimateUnavailable)

	circle, err := est.Circle(ctx, cctp.DomainBase, cctp.DomainHyperEVM, model.NewAmount(1_000_000), true, true)
	require.NoError(t, err)
	require.Equal(t, "300150", circle.String())
	_, err = est.Circle(ctx, cctp.DomainBase, cctp.DomainHyperEVM, model.NewAmount(1_000_000), false, false)
	require.ErrorIs(t, err, ErrEstimateUnavailable)

	unpriced := NewEstimator(d.App, staticPrices{broken: true}, map[string]EVMFees{testdb.ChainBase: oneWei{}}, nil, DefaultEstimatorConfig())
	_, err = unpriced.Gas(ctx, testdb.ChainBase, ActionUSDCTransfer)
	require.ErrorIs(t, err, ErrEstimateUnavailable)
	_, err = unpriced.Circle(ctx, cctp.DomainBase, cctp.DomainHyperEVM, model.NewAmount(1), true, false)
	require.ErrorIs(t, err, ErrEstimateUnavailable)
	require.ErrorIs(t, NewService(nil, nil, nil).HoldGas(ctx, d.App, Ref{}, testdb.ChainBase, ActionUSDCTransfer), ErrEstimateUnavailable)

	noPrices := NewEstimator(d.App, NoPrices{}, map[string]EVMFees{testdb.ChainBase: oneWei{}}, fixedQuote{}, DefaultEstimatorConfig())
	_, err = noPrices.Gas(ctx, testdb.ChainBase, ActionUSDCTransfer)
	require.ErrorIs(t, err, ErrPriceUnavailable)
	circle, err = noPrices.Circle(ctx, cctp.DomainBase, cctp.DomainHyperEVM, model.NewAmount(1_000_000), true, true)
	require.NoError(t, err)
	require.Equal(t, "300150", circle.String())
	_, err = PriceOf(ctx, staticPrices{rate: decimal.Zero}, "ETH")
	require.ErrorIs(t, err, ErrPriceUnavailable)

	app := testdb.App(t, d.Admin)
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(1_000))
	ref := Ref{AppID: app.AppID, MovementID: ledger.Ptr(uuid.New())}
	require.NoError(t, NewService(nil, noPrices, nil).HoldGas(ctx, d.App, ref, testdb.ChainBase, ActionUSDCTransfer))
	n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", ledger.Key(ledger.KindFeeHold, ref.ID())).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	testdb.LedgerBalanced(t, d)
}

// TestConvert checks fees convert between coins at a price and always round up.
func TestConvert(t *testing.T) {
	require.Equal(t, "63000", Convert(model.NewAmount(21_000_000_000_000), 18, decimal.RequireFromString("3000"), 6).String())
	require.Equal(t, "1", Convert(model.NewAmount(1), 18, decimal.RequireFromString("3000"), 6).String())
	require.Equal(t, "0", Convert(model.NewAmount(0), 18, decimal.RequireFromString("3000"), 6).String())
}
