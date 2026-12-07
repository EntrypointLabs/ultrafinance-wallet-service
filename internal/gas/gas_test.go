// Tests gas booking on a real Postgres 18: a fee posts gas_spend once (a reverted leg's too) and refuses a changed
// fee; a business's movement is charged in USDC at a recorded price once, platform movements are not, and an empty
// treasury leaves one shortfall record; five replicas post each entry once; unpriced gas waits in gas_charge_pending
// until a price exists, without a never-priced coin holding up the rest. Every unit nets to zero at the end.

package gas

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// staticPrices answers every price question with one fixed rate.
type staticPrices struct{ rate decimal.Decimal }

// Rate returns the fixed rate and a test source name.
func (s staticPrices) Rate(context.Context, string, string) (decimal.Decimal, string, error) {
	return s.rate, "test-feed", nil
}

// gasFixture holds the shared database, assets and the recorder under test.
type gasFixture struct {
	t      *testing.T
	d      testdb.DB
	assets testdb.Assets
	rec    *Recorder
	staff  model.PlatformUser
}

// insert writes a fixture row as the superuser and reads back database defaults.
func (f gasFixture) insert(row any) {
	f.t.Helper()
	_, err := f.d.Admin.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(f.t, err)
}

// address returns a fresh lowercase EVM address.
func address() string {
	return "0x" + (strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", ""))[:40]
}

// platformWallet inserts an active Privy platform wallet on Base with the given role.
func (f gasFixture) platformWallet(role string) model.PlatformWallet {
	addr := address()
	id := "pw-" + uuid.NewString()
	w := model.PlatformWallet{Role: role, ChainID: testdb.ChainBase, Custody: "privy", Label: role, Address: &addr, PrivyWalletID: &id, Status: "active"}
	f.insert(&w)
	return w
}

// seedNative puts native coin into a wallet holding through a staff equity contribution.
func (f gasFixture) seedNative(key ledger.AccountKey, appID *int, amount int64) {
	f.t.Helper()
	ctx := context.Background()
	holding, err := ledger.EnsureAccount(ctx, f.d.Platform, key)
	require.NoError(f.t, err)
	equity, err := ledger.EnsureAccount(ctx, f.d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: key.Unit})
	require.NoError(f.t, err)
	_, err = ledger.Post(ctx, f.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, AppID: appID, IdempotencyKey: "seed:" + uuid.NewString(),
		ActorType: ledger.ActorPlatformUser, ActorID: f.staff.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(f.t, err)
}

// confirmedLeg inserts a confirmed transfer leg for a movement, signed by the given address.
func (f gasFixture) confirmedLeg(mv model.Movement, signer string) model.MovementLeg {
	l := model.MovementLeg{
		MovementID: mv.ID, Seq: 1, ChainID: testdb.ChainBase, Action: "transfer", SignerAddress: signer,
		Status: "confirmed", TxHash: ledger.Ptr("0x" + strings.ReplaceAll(uuid.NewString(), "-", "")), ConfirmedAt: ledger.Ptr(time.Now()),
	}
	f.insert(&l)
	return l
}

// balance reads an account's balance as the superuser.
func (f gasFixture) balance(key ledger.AccountKey) model.Amount {
	f.t.Helper()
	acct, err := ledger.EnsureAccount(context.Background(), f.d.Admin, key)
	require.NoError(f.t, err)
	b, err := ledger.Balance(context.Background(), f.d.Admin, acct.ID)
	require.NoError(f.t, err)
	return b
}

// TestGas covers fee recording and charging.
func TestGas(t *testing.T) {
	d := testdb.New(t)
	f := gasFixture{t: t, d: d, assets: testdb.Seed(t, d.Admin)}
	f.staff = testdb.PlatformUser(t, d.Admin, "engineer")
	f.rec = NewRecorder(d.App.DB, staticPrices{rate: decimal.RequireFromString("3000")}, fees.NewService(nil, nil, nil), 6)
	ctx := context.Background()
	fee := model.NewAmount(21_000_000_000_000)

	t.Run("a platform leg's fee is our cost and is booked once", func(t *testing.T) {
		till, gasWallet := f.platformWallet("till"), f.platformWallet("gas")
		ethKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, PlatformWalletID: &till.ID}
		f.seedNative(ethKey, nil, 1_000_000_000_000_000)
		mv := model.Movement{
			Kind: "gas_top_up", AssetID: f.assets.ETHBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromPlatformWalletID: &till.ID, ToPlatformWalletID: &gasWallet.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		leg := f.confirmedLeg(mv, *till.Address)

		require.NoError(t, f.rec.RecordFee(ctx, leg.ID, f.assets.ETHBase, fee))
		require.NoError(t, f.rec.RecordFee(ctx, leg.ID, f.assets.ETHBase, fee))
		require.ErrorIs(t, f.rec.RecordFee(ctx, leg.ID, f.assets.ETHBase, model.NewAmount(1)), ErrFeeConflict)
		require.Equal(t, "979000000000000", f.balance(ethKey).String())
		require.Equal(t, fee.String(), f.balance(ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: "ETH"}).String())

		require.NoError(t, f.rec.Charge(ctx, leg.ID))
		n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = 'gas_charge'").Where("movement_id = ?", mv.ID).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, n)
	})

	t.Run("a business's leg is charged in USDC at the recorded price, once", func(t *testing.T) {
		app := testdb.App(t, d.Admin)
		res := model.PlatformWallet{
			Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "reserve", Address: ledger.Ptr(address()),
			Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr(uuid.NewString()), Status: "active",
		}
		f.insert(&res)
		dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
		f.insert(&dep)
		ethKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, AppID: &app.AppID, DepositAddressID: &dep.ID}
		f.seedNative(ethKey, &app.AppID, 1_000_000_000_000_000)
		treasury := testdb.FundTreasury(t, d, app, f.assets.USDCBase, model.NewAmount(1_000_000))
		mv := model.Movement{
			AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromDepositAddressID: &dep.ID, ToPlatformWalletID: &res.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		leg := f.confirmedLeg(mv, dep.Address)

		require.NoError(t, f.rec.RecordFee(ctx, leg.ID, f.assets.ETHBase, fee))
		require.NoError(t, f.rec.Charge(ctx, leg.ID))
		require.NoError(t, f.rec.Charge(ctx, leg.ID))
		b, err := ledger.Balance(ctx, d.Admin, treasury.ID)
		require.NoError(t, err)
		require.Equal(t, "937000", b.String())
		var tx model.LedgerTransaction
		require.NoError(t, d.Admin.NewSelect().Model(&tx).Where("idempotency_key = ?", ledger.Key(ledger.KindGasCharge, leg.ID)).Scan(ctx))
		require.Equal(t, "3000", tx.Rate.String())
		require.Equal(t, "test-feed", *tx.RateSource)
	})

	t.Run("an empty treasury records a shortfall instead of a charge", func(t *testing.T) {
		app := testdb.App(t, d.Admin)
		dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
		f.insert(&dep)
		f.seedNative(ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, AppID: &app.AppID, DepositAddressID: &dep.ID},
			&app.AppID, 1_000_000_000_000_000)
		var res model.PlatformWallet
		require.NoError(t, d.Admin.NewSelect().Model(&res).Where("role = 'reserve'").Limit(1).Scan(ctx))
		mv := model.Movement{
			AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromDepositAddressID: &dep.ID, ToPlatformWalletID: &res.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		leg := f.confirmedLeg(mv, dep.Address)
		require.NoError(t, f.rec.RecordFee(ctx, leg.ID, f.assets.ETHBase, fee))
		require.NoError(t, f.rec.Charge(ctx, leg.ID))
		require.NoError(t, f.rec.Charge(ctx, leg.ID))
		charges, err := d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", ledger.Key(ledger.KindGasCharge, leg.ID)).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, charges)
		gaps, err := d.Admin.NewSelect().Table("audit_event").Where("action = ?", fees.ShortfallAction).Where("target_id = ?", ledger.Key(ledger.KindGasCharge, leg.ID)).Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, gaps)
	})

	t.Run("a fee on an unconfirmed leg is refused", func(t *testing.T) {
		till, gasWallet := f.platformWallet("till"), f.platformWallet("gas")
		mv := model.Movement{
			Kind: "gas_top_up", AssetID: f.assets.ETHBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromPlatformWalletID: &till.ID, ToPlatformWalletID: &gasWallet.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		l := model.MovementLeg{MovementID: mv.ID, Seq: 1, ChainID: testdb.ChainBase, Action: "transfer", SignerAddress: *till.Address}
		f.insert(&l)
		require.ErrorIs(t, f.rec.RecordFee(ctx, l.ID, f.assets.ETHBase, fee), ErrLegNotConfirmed)
	})

	t.Run("five replicas recording and charging the same leg post each once", func(t *testing.T) {
		app := testdb.App(t, d.Admin)
		var res model.PlatformWallet
		require.NoError(t, d.Admin.NewSelect().Model(&res).Where("role = 'reserve'").Limit(1).Scan(ctx))
		dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
		f.insert(&dep)
		ethKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, AppID: &app.AppID, DepositAddressID: &dep.ID}
		f.seedNative(ethKey, &app.AppID, 1_000_000_000_000_000)
		treasury := testdb.FundTreasury(t, d, app, f.assets.USDCBase, model.NewAmount(1_000_000))
		mv := model.Movement{
			AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromDepositAddressID: &dep.ID, ToPlatformWalletID: &res.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		leg := f.confirmedLeg(mv, dep.Address)

		const replicas = 5
		errs := make(chan error, replicas*2)
		var wg sync.WaitGroup
		for range replicas {
			replica := NewRecorder(d.App.DB, staticPrices{rate: decimal.RequireFromString("3000")}, fees.NewService(nil, nil, nil), 6)
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- replica.RecordFee(ctx, leg.ID, f.assets.ETHBase, fee)
				errs <- replica.Charge(ctx, leg.ID)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		count := func(kind string, movementID uuid.UUID) int {
			n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Where("movement_id = ?", movementID).Count(ctx)
			require.NoError(t, err)
			return int(n)
		}
		require.Equal(t, 1, count("gas_spend", mv.ID))
		require.Equal(t, 1, count("gas_charge", mv.ID))
		b, err := ledger.Balance(ctx, d.Admin, treasury.ID)
		require.NoError(t, err)
		require.Equal(t, "937000", b.String())
		require.Equal(t, "979000000000000", f.balance(ethKey).String())
	})

	t.Run("unpriced gas waits once across replicas and the worker charges it once a price exists", func(t *testing.T) {
		app := testdb.App(t, d.Admin)
		var res model.PlatformWallet
		require.NoError(t, d.Admin.NewSelect().Model(&res).Where("role = 'reserve'").Limit(1).Scan(ctx))
		dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
		f.insert(&dep)
		f.seedNative(ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, AppID: &app.AppID, DepositAddressID: &dep.ID},
			&app.AppID, 1_000_000_000_000_000)
		testdb.FundTreasury(t, d, app, f.assets.USDCBase, model.NewAmount(1_000_000))
		mv := model.Movement{
			AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromDepositAddressID: &dep.ID, ToPlatformWalletID: &res.ID, IdempotencyKey: uuid.NewString(),
		}
		f.insert(&mv)
		leg := f.confirmedLeg(mv, dep.Address)
		_, err := d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("fee_amount = ?", fee).Set("fee_asset_id = ?", f.assets.ETHBase).Where("id = ?", leg.ID).Exec(ctx)
		require.NoError(t, err)
		count := func(kind string) int {
			n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Where("movement_id = ?", mv.ID).Count(ctx)
			require.NoError(t, err)
			return int(n)
		}

		pending := func() model.GasChargePending {
			var p model.GasChargePending
			require.NoError(t, d.Admin.NewSelect().Model(&p).Where("movement_leg_id = ?", leg.ID).Scan(ctx))
			return p
		}

		const replicas = 5
		var wg sync.WaitGroup
		errs := make(chan error, replicas)
		for range replicas {
			unpriced := NewWorker(NewRecorder(d.App.DB, fees.NoPrices{}, fees.NewService(nil, nil, nil), 6), zaptest.NewLogger(t))
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := unpriced.RunOnce(ctx)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		require.Equal(t, 1, count("gas_spend"))
		require.Zero(t, count("gas_charge"))
		waiting := pending()
		require.Nil(t, waiting.ChargedAt)
		require.Equal(t, app.AppID, waiting.AppID)
		require.Equal(t, f.assets.ETHBase, waiting.FeeAssetID)
		require.Equal(t, fee.String(), waiting.FeeAmount.String())
		require.ErrorIs(t, NewRecorder(d.App.DB, fees.NoPrices{}, fees.NewService(nil, nil, nil), 6).Charge(ctx, leg.ID), fees.ErrPriceUnavailable)

		priced := NewWorker(NewRecorder(d.App.DB, staticPrices{rate: decimal.RequireFromString("3000")}, fees.NewService(nil, nil, nil), 6), zaptest.NewLogger(t))
		for range 2 {
			_, err = priced.RunOnce(ctx)
			require.NoError(t, err)
		}
		require.Equal(t, 1, count("gas_spend"))
		require.NotNil(t, pending().ChargedAt)
		var charge model.LedgerTransaction
		require.NoError(t, d.Admin.NewSelect().Model(&charge).Where("kind = 'gas_charge'").Where("movement_id = ?", mv.ID).Scan(ctx))
		require.Equal(t, "test-feed", *charge.RateSource)
		require.Equal(t, "3000", charge.Rate.String())
		require.Equal(t, 1, count("gas_charge"))
	})

	t.Run("a reverted leg's gas is booked by the worker", func(t *testing.T) {
		till := f.platformWallet("till")
		ethKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "ETH", AssetID: &f.assets.ETHBase, PlatformWalletID: &till.ID}
		f.seedNative(ethKey, nil, 1_000_000_000_000_000)
		mv := model.Movement{
			Kind: "till_rebalance", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "cctp_standard",
			FromPlatformWalletID: &till.ID, ToPlatformWalletID: &till.ID, IdempotencyKey: uuid.NewString(), Status: "failed",
		}
		f.insert(&mv)
		l := model.MovementLeg{
			MovementID: mv.ID, Seq: 1, ChainID: testdb.ChainBase, Action: "transfer", SignerAddress: *till.Address, Status: "failed",
			TxHash: ledger.Ptr("0x" + strings.ReplaceAll(uuid.NewString(), "-", "")), FeeAssetID: &f.assets.ETHBase, FeeAmount: &fee,
		}
		f.insert(&l)
		w := NewWorker(f.rec, zaptest.NewLogger(t))
		for range 2 {
			_, err := w.RunOnce(ctx)
			require.NoError(t, err)
		}
		n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", ledger.Key(ledger.KindGasSpend, l.ID)).Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		require.Equal(t, "979000000000000", f.balance(ethKey).String())
	})

	t.Run("a coin with no price does not hold up the waiting legs behind it", func(t *testing.T) {
		res := f.platformWallet("till")
		waiting := func(assetID int) model.MovementLeg {
			app := testdb.App(t, d.Admin)
			testdb.FundTreasury(t, d, app, f.assets.USDCBase, model.NewAmount(1_000_000))
			dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: address(), PrivyWalletID: "dep-" + uuid.NewString()}
			f.insert(&dep)
			mv := model.Movement{
				AppID: &app.AppID, Kind: "deposit_sweep", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
				FromDepositAddressID: &dep.ID, ToPlatformWalletID: &res.ID, IdempotencyKey: uuid.NewString(),
			}
			f.insert(&mv)
			leg := f.confirmedLeg(mv, dep.Address)
			_, err := d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("fee_amount = ?", fee).Set("fee_asset_id = ?", assetID).Where("id = ?", leg.ID).Exec(ctx)
			require.NoError(t, err)
			leg.FeeAmount, leg.FeeAssetID = &fee, &assetID
			require.NoError(t, park(ctx, d.Admin, leg, app.AppID))
			return leg
		}
		_, err := d.Admin.NewUpdate().Model((*model.GasChargePending)(nil)).Set("charged_at = now()").Where("charged_at is null").Exec(ctx)
		require.NoError(t, err)
		unpriced := waiting(f.assets.HYPEHyperEVM)
		priced := waiting(f.assets.ETHBase)

		w := NewWorker(NewRecorder(d.App.DB, unitPrices{"ETH": decimal.RequireFromString("3000")}, fees.NewService(nil, nil, nil), 6), zaptest.NewLogger(t))
		w.batch = 1
		for range 4 {
			_, err := w.chargePending(ctx)
			require.NoError(t, err)
		}
		charged := func(leg model.MovementLeg) int {
			n, err := d.Admin.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", ledger.Key(ledger.KindGasCharge, leg.ID)).Count(ctx)
			require.NoError(t, err)
			return int(n)
		}
		require.Equal(t, 1, charged(priced))
		require.Zero(t, charged(unpriced))
	})

	testdb.LedgerBalanced(t, d)
}

// unitPrices prices only the units it lists.
type unitPrices map[string]decimal.Decimal

// Rate returns a listed unit's price, or a zero rate that means no price.
func (u unitPrices) Rate(_ context.Context, unit, _ string) (decimal.Decimal, string, error) {
	rate, ok := u[unit]
	if !ok {
		return decimal.Zero, "", nil
	}
	return rate, "test-feed", nil
}

// TestCursorAdvance checks that a full page moves the cursor to its last leg and a short page starts over.
func TestCursorAdvance(t *testing.T) {
	page := []uuid.UUID{uuid.New(), uuid.New()}
	var c cursor
	c.advance(page, 2)
	require.Equal(t, cursor(page[1]), c)
	c.advance(page[:1], 2)
	require.Equal(t, cursor{}, c)
}
