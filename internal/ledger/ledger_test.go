// Checks the ledger against a real database as the uf_app role: a funded treasury allocates to a customer and
// back, a retry with the same key posts nothing new, the same key with a different request and an overdraft are
// refused, staff-only kinds are refused to the app, direct writes to ledger tables are refused, parallel
// allocations never overdraw, Phoenix collateral moves from and to the customer's one Solana wallet holding, and
// every unit still nets to zero at the end.

package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	sol "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// allocation builds an allocate request moving amount from the treasury to the customer under key.
func allocation(app model.App, customer model.Customer, treasury, balance model.LedgerAccount, key string, amount int64) ledger.PostRequest {
	return ledger.PostRequest{
		Kind:           ledger.KindAllocate,
		AppID:          &app.AppID,
		CustomerID:     &customer.ID,
		IdempotencyKey: key,
		Entries: []ledger.Entry{
			{AccountID: treasury.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: balance.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	}
}

// customerAccount returns the customer's USDC balance account, creating it if needed.
func customerAccount(t *testing.T, db bun.IDB, app model.App, customer model.Customer) model.LedgerAccount {
	t.Helper()
	acc, err := ledger.EnsureAccount(context.Background(), db, ledger.AccountKey{
		Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID,
	})
	require.NoError(t, err)
	return acc
}

// TestAllocateAndDeallocate checks the round trip, idempotent replay, key reuse and overdraft refusals.
func TestAllocateAndDeallocate(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(1_000_000))
	balance := customerAccount(t, d.App, app, customer)

	again, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &app.AppID, CustomerID: &customer.ID})
	require.NoError(t, err)
	require.Equal(t, balance.ID, again.ID)

	first, err := ledger.Post(ctx, d.App, allocation(app, customer, treasury, balance, "alloc:1", 250_000))
	require.NoError(t, err)
	replay, err := ledger.Post(ctx, d.App, allocation(app, customer, treasury, balance, "alloc:1", 250_000))
	require.NoError(t, err)
	require.Equal(t, first, replay)

	_, err = ledger.Post(ctx, d.App, allocation(app, customer, treasury, balance, "alloc:1", 1))
	require.ErrorIs(t, err, ledger.ErrKeyReused)
	_, err = ledger.Post(ctx, d.App, allocation(app, customer, treasury, balance, "alloc:2", 750_001))
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)

	back := ledger.PostRequest{
		Kind: ledger.KindDeallocate, AppID: &app.AppID, CustomerID: &customer.ID, IdempotencyKey: "dealloc:1",
		Entries: []ledger.Entry{
			{AccountID: balance.ID, Direction: ledger.Debit, Amount: model.NewAmount(50_000)},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: model.NewAmount(50_000)},
		},
	}
	_, err = ledger.Post(ctx, d.App, back)
	require.NoError(t, err)

	got, err := ledger.Balance(ctx, d.App, treasury.ID)
	require.NoError(t, err)
	require.Equal(t, "800000", got.String())
	got, err = ledger.Balance(ctx, d.App, balance.ID)
	require.NoError(t, err)
	require.Equal(t, "200000", got.String())

	entries, err := ledger.Entries(ctx, d.App, balance.ID, ledger.EntryPage{Limit: 10})
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, "200000", entries[1].BalanceAfter.String())
	txs, err := ledger.Transactions(ctx, d.App, app.AppID, ledger.EntryPage{Limit: 10})
	require.NoError(t, err)
	require.Len(t, txs, 3)

	testdb.LedgerBalanced(t, d)
}

// TestLedgerRefusesAppOutsideItsLane checks that the app role cannot post staff kinds or write ledger tables directly.
func TestLedgerRefusesAppOutsideItsLane(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	equity, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	transit, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountInTransit, Unit: "USDC", AssetID: &assets.USDCBase, TransitRoute: ledger.Ptr(ledger.TransitCCTP)})
	require.NoError(t, err)

	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: "equity:1",
		Entries: []ledger.Entry{
			{AccountID: transit.ID, Direction: ledger.Debit, Amount: model.NewAmount(1)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(1)},
		},
	})
	require.ErrorIs(t, err, ledger.ErrStaffOnly)

	_, err = d.App.ExecContext(ctx, "update ledger_account set status = 'frozen' where id = ?", equity.ID)
	require.Error(t, err)
	_, err = d.App.ExecContext(ctx, "delete from ledger_account where id = ?", equity.ID)
	require.Error(t, err)
	_, err = d.App.ExecContext(ctx, "insert into account_balance (ledger_account_id, unit, balance, last_entry_seq) values (?, 'USDC', 5, 1)", equity.ID)
	require.Error(t, err)
	testdb.LedgerBalanced(t, d)
}

// TestParallelAllocationsNeverOverdraw checks that 50 parallel allocations against a treasury covering 40 let exactly 40 through.
func TestParallelAllocationsNeverOverdraw(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(40))
	balance := customerAccount(t, d.App, app, customer)

	var ok, short atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			err := d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				_, err := ledger.Post(ctx, tx, allocation(app, customer, treasury, balance, fmt.Sprintf("alloc:%d", i), 1))
				return err
			})
			switch {
			case err == nil:
				ok.Add(1)
			case isShort(err):
				short.Add(1)
			default:
				t.Errorf("allocation %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(40), ok.Load())
	require.Equal(t, int32(10), short.Load())
	got, err := ledger.Balance(ctx, d.App, treasury.ID)
	require.NoError(t, err)
	require.True(t, got.IsZero())
	testdb.LedgerBalanced(t, d)
}

// isShort reports whether a posting failed because the treasury could not cover it.
func isShort(err error) bool {
	return errors.Is(err, ledger.ErrInsufficientFunds)
}

// solanaWallet makes a customer with one account per Solana venue on one address and a Solana till holding 100 USDC, returning both.
func solanaWallet(t *testing.T, d testdb.DB, assets testdb.Assets) (map[string]model.VenueAccount, model.LedgerAccount) {
	t.Helper()
	ctx := context.Background()
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	address := sol.NewWallet().PublicKey().String()
	vas := map[string]model.VenueAccount{}
	for _, v := range provisioning.SolanaVenues {
		va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: v, AccountAddress: address}
		_, err := d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
		require.NoError(t, err)
		vas[v] = va
	}
	tillAddress := sol.NewWallet().PublicKey().String()
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainSolana, Custody: "privy", Label: "solana till", Address: &tillAddress,
		PrivyWalletID: ledger.Ptr("privy-" + tillAddress), Status: "active",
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
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(100_000_000)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(100_000_000)},
		},
	})
	require.NoError(t, err)
	return vas, holding
}

// fundVenue posts a fund_customer of amount from the till into one venue account's own holding, as fundings did before one wallet holding.
func fundVenue(t *testing.T, d testdb.DB, assets testdb.Assets, va model.VenueAccount, till model.LedgerAccount, amount int64) model.LedgerAccount {
	t.Helper()
	ctx := context.Background()
	holding, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCSolana, AppID: &va.AppID, VenueAccountID: &va.ID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind: ledger.KindFundCustomer, AppID: &va.AppID, CustomerID: &va.CustomerID, IdempotencyKey: ledger.Key(ledger.KindFundCustomer, va.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: till.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
	return holding
}

// balanceOf returns an account's balance as a string.
func balanceOf(t *testing.T, db bun.IDB, account model.LedgerAccount) string {
	t.Helper()
	b, err := ledger.Balance(context.Background(), db, account.ID)
	require.NoError(t, err)
	return b.String()
}

// TestVenueCollateralMovesFromTheSolanaWallet deposits Phoenix collateral from the wallet holding once, withdraws part, and refuses an overdraw or a move to itself.
func TestVenueCollateralMovesFromTheSolanaWallet(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	require.Equal(t, provisioning.VenueJupiter, ledger.SolanaWalletVenue)
	vas, till := solanaWallet(t, d, assets)
	wallet := fundVenue(t, d, assets, vas[provisioning.VenueJupiter], till, 10_000_000)
	found, err := ledger.SolanaWalletHolding(ctx, d.App, vas["jupiter"].AppID, vas["jupiter"].CustomerID, assets.USDCSolana)
	require.NoError(t, err)
	require.Equal(t, wallet.ID, found.ID)

	deposit := ledger.VenueCollateral{Venue: vas[provisioning.VenuePhoenix], AssetID: assets.USDCSolana, Amount: model.NewAmount(4_000_000), Ref: "sig-deposit"}
	first, err := ledger.PostVenueCollateral(ctx, d.App, deposit)
	require.NoError(t, err)
	again, err := ledger.PostVenueCollateral(ctx, d.App, deposit)
	require.NoError(t, err)
	require.Equal(t, first, again)
	withdraw := ledger.VenueCollateral{Venue: vas[provisioning.VenuePhoenix], AssetID: assets.USDCSolana, Amount: model.NewAmount(1_000_000), Withdraw: true, Ref: "sig-withdraw"}
	_, err = ledger.PostVenueCollateral(ctx, d.App, withdraw)
	require.NoError(t, err)

	phoenix := vas[provisioning.VenuePhoenix]
	collateral, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &assets.USDCSolana, AppID: &phoenix.AppID, VenueAccountID: &phoenix.ID})
	require.NoError(t, err)
	require.Equal(t, "7000000", balanceOf(t, d.App, wallet))
	require.Equal(t, "3000000", balanceOf(t, d.App, collateral))

	deposit.Ref, deposit.Amount = "sig-too-much", model.NewAmount(8_000_000)
	_, err = ledger.PostVenueCollateral(ctx, d.App, deposit)
	require.ErrorIs(t, err, ledger.ErrInsufficientFunds)
	deposit.Venue, deposit.Amount = vas[provisioning.VenueJupiter], model.NewAmount(1)
	_, err = ledger.PostVenueCollateral(ctx, d.App, deposit)
	require.ErrorIs(t, err, ledger.ErrBadCollateral)
	testdb.LedgerBalanced(t, d)
}
