// Starts five replicas of the wallet service's migrate step against a database that has only the vendoring
// migrations, all at once, and checks every replica succeeds, each file is recorded once and the seed is in place.
// Also checks the write guards the runtime role cannot get past, the trading policy grants, that the
// signature record is append-only for every role, and the ledger functions' search path.

package migrations_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/migrations"
)

// TestReplicasMigrateOnce runs Apply from five goroutines at once, as five replicas starting together would.
func TestReplicasMigrateOnce(t *testing.T) {
	db := testdb.Vendoring(t)
	ctx := context.Background()
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = migrations.Apply(ctx, db.DB, seed.Testnet)
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	list, err := migrations.New()
	require.NoError(t, err)
	applied, err := db.NewSelect().Table(migrations.TableName).Count(ctx)
	require.NoError(t, err)
	require.Len(t, list.Sorted(), int(applied))
	chains, err := db.NewSelect().Table("chain").Where("id = ?", seed.ChainBase).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, chains)
}

// TestRuntimeWriteGuards checks the runtime role cannot skip a destination's wait or rewrite a transfer it posted against.
func TestRuntimeWriteGuards(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	user := testdb.ConsoleUser(t, d.Admin)
	other := testdb.App(t, d.Admin)

	var dest uuid.UUID
	require.NoError(t, d.App.QueryRowContext(ctx,
		"insert into payout_destination (app_id, kind, label, chain_id, address, requested_by) values (?, 'usdc', 'x', ?, '0xabc', ?) returning id",
		app.AppID, testdb.ChainBase, user.ID).Scan(&dest))
	_, err := d.App.ExecContext(ctx, "update payout_destination set status = 'active' where id = ?", dest)
	require.ErrorContains(t, err, "cannot be active before")
	_, err = d.Admin.ExecContext(ctx,
		"update payout_destination set created_at = now() - interval '25 hours', active_from = now() - interval '1 hour' where id = ?", dest)
	require.NoError(t, err)
	_, err = d.App.ExecContext(ctx, "update payout_destination set status = 'active' where id = ?", dest)
	require.NoError(t, err)

	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(5_000_000))
	_, err = d.App.ExecContext(ctx, "update fiat_transfer set usdc_amount = 9000000 where app_id = ?", app.AppID)
	require.ErrorContains(t, err, "already has a USDC amount")

	var addr uuid.UUID
	require.NoError(t, d.App.QueryRowContext(ctx,
		"insert into business_deposit_address (app_id, chain_id, address, privy_wallet_id) values (?, ?, '0xdep', ?) returning id",
		app.AppID, testdb.ChainBase, uuid.NewString()).Scan(&addr))
	var transfer uuid.UUID
	require.NoError(t, d.App.QueryRowContext(ctx, `insert into onchain_transfer
		(chain_id, tx_hash, event_index, block_number, block_hash, asset_id, amount, from_address, to_address, app_id, deposit_address_id)
		values (?, '0xtx', 0, 1, '0xb', ?, 100, '0xfrom', '0xdep', ?, ?) returning id`,
		testdb.ChainBase, assets.USDCBase, app.AppID, addr).Scan(&transfer))
	_, err = d.App.ExecContext(ctx, "update onchain_transfer set status = 'confirmed', confirmed_at = now() where id = ?", transfer)
	require.NoError(t, err)
	_, err = d.App.ExecContext(ctx, "update onchain_transfer set status = 'reorged', confirmed_at = null where id = ?", transfer)
	require.ErrorContains(t, err, "is confirmed")
	_, err = d.App.ExecContext(ctx, "update onchain_transfer set app_id = ? where id = ?", other.AppID, transfer)
	require.ErrorContains(t, err, "already belongs to app")
}

// TestTradingPolicyGrants checks the runtime role reads the trading policy and a market's asset class and cannot write the policy.
func TestTradingPolicyGrants(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	app := testdb.App(t, d.Admin)

	testdb.TradingPolicy(t, d.Admin, app.AppID, map[string]any{"max_leverage": 20})
	var leverage string
	require.NoError(t, d.App.QueryRowContext(ctx, "select max_leverage::text from app_trading_policy where app_id = ?", app.AppID).Scan(&leverage))
	require.Equal(t, "20.0", leverage)
	_, err := d.App.ExecContext(ctx, "update app_trading_policy set max_leverage = 1 where app_id = ?", app.AppID)
	require.ErrorContains(t, err, "permission denied")
	_, err = d.App.ExecContext(ctx, "insert into app_trading_policy (app_id, version, changed_by_actor) values (?, 9, 'wallet')", app.AppID)
	require.ErrorContains(t, err, "permission denied")

	_, err = d.Admin.ExecContext(ctx, "insert into market (venue, product, symbol, status, asset_class) values ('phoenix', 'perps', 'NVDA-PERP', 'listed', 'equities')")
	require.NoError(t, err)
	var class string
	require.NoError(t, d.App.QueryRowContext(ctx, "select asset_class from market where symbol = 'NVDA-PERP'").Scan(&class))
	require.Equal(t, "equities", class)
}

// TestSignatureRecordIsAppendOnly checks the runtime role may only add signature records, and no role, the table
// owner and the superuser included, can change, delete or truncate one or rewrite a signature checkpoint.
func TestSignatureRecordIsAppendOnly(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	testdb.Seed(t, d.Admin)
	wallet, sig := "0xabc", "0xsig"
	rec := model.SignatureRecord{
		AttemptID: uuid.New(), WalletAddress: &wallet, WalletKind: "platform", Purpose: "transfer", Outcome: "signed",
		RequestHash: make([]byte, 32), Signature: &sig, Caller: "system",
	}
	_, err := d.App.NewInsert().Model(&rec).ExcludeColumn("seq", "id", "occurred_at").Returning("seq").Exec(ctx)
	require.NoError(t, err)
	_, err = d.App.NewInsert().Model(&rec).ExcludeColumn("seq", "id", "occurred_at").Exec(ctx)
	require.ErrorContains(t, err, "signature_record_signed_once_idx", "one signed row per wallet, purpose and request")

	_, err = d.App.ExecContext(ctx, "update signature_record set caller = 'x' where seq = ?", rec.Seq)
	require.ErrorContains(t, err, "permission denied")
	for _, role := range []string{"", "ledger_owner"} {
		for _, stmt := range []string{
			"update signature_record set caller = 'x'", "delete from signature_record", "truncate signature_record",
		} {
			tx, err := d.Admin.BeginTx(ctx, nil)
			require.NoError(t, err)
			if role != "" {
				_, err = tx.ExecContext(ctx, "set local role "+role)
				require.NoError(t, err)
			}
			_, err = tx.ExecContext(ctx, stmt)
			require.ErrorContains(t, err, "the signature record cannot be changed", "%s as %q", stmt, role)
			require.NoError(t, tx.Rollback())
		}
	}
	_, err = d.Admin.ExecContext(ctx, "insert into signature_checkpoint (from_seq, to_seq, entry_count, digest) values (1, 1, 1, '\\x00')")
	require.NoError(t, err)
	_, err = d.Admin.ExecContext(ctx, "update signature_checkpoint set digest = '\\x01'")
	require.ErrorContains(t, err, "can only be stamped with its anchor")
	_, err = d.Admin.ExecContext(ctx, "delete from signature_checkpoint")
	require.ErrorContains(t, err, "can only be stamped with its anchor")
}

// TestDefinerFunctionsSearchTempLast checks every security definer function names pg_temp last in its search path.
func TestDefinerFunctionsSearchTempLast(t *testing.T) {
	d := testdb.New(t)
	rows, err := d.Admin.QueryContext(context.Background(),
		"select p.proname, coalesce(array_to_string(p.proconfig, ','), '') from pg_proc p join pg_namespace n on n.oid = p.pronamespace where n.nspname = 'public' and p.prosecdef")
	require.NoError(t, err)
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var name, config string
		require.NoError(t, rows.Scan(&name, &config))
		require.True(t, strings.HasSuffix(config, "pg_temp"), "%s has search path %q", name, config)
		seen++
	}
	require.NoError(t, rows.Err())
	require.Positive(t, seen)
}
