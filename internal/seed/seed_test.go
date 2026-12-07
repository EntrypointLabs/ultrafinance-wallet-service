// Checks the seed against a real database: testnet rows carry testnet chain ids and USDC addresses, USDC has 6
// decimals on every chain, running it twice returns the same ids without new rows, an existing asset with other
// decimals is refused, and an unknown network is refused.

package seed_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// TestApply checks the testnet seed is correct and safe to run again.
func TestApply(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t)
	first := testdb.Seed(t, db.Admin)
	again, err := seed.Apply(ctx, db.Admin, seed.Testnet)
	require.NoError(t, err)
	require.Equal(t, first, again)

	var base model.Chain
	require.NoError(t, db.Admin.NewSelect().Model(&base).Where("id = ?", seed.ChainBase).Scan(ctx))
	require.Equal(t, int64(84532), *base.EVMChainID)
	require.Equal(t, "testnet", base.Network)
	var usdc model.Asset
	require.NoError(t, db.Admin.NewSelect().Model(&usdc).Where("id = ?", first.USDCBase).Scan(ctx))
	require.Equal(t, "0x036cbd53842c5426634e7929541ec2318f3dcf7e", *usdc.ContractAddress)
	count, err := db.Admin.NewSelect().Model((*model.Asset)(nil)).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 7, count)

	for _, id := range []int{first.USDCBase, first.USDCSolana, first.USDCHyperEVM, first.USDCHyperCore} {
		var a model.Asset
		require.NoError(t, db.Admin.NewSelect().Model(&a).Where("id = ?", id).Scan(ctx))
		require.EqualValues(t, 6, a.Decimals, a.ChainID)
	}

	_, err = db.Admin.NewUpdate().Model((*model.Asset)(nil)).Set("decimals = 8").Where("id = ?", first.USDCHyperCore).Exec(ctx)
	require.NoError(t, err)
	_, err = seed.Apply(ctx, db.Admin, seed.Testnet)
	require.ErrorIs(t, err, seed.ErrDecimalsMismatch)

	_, err = seed.Apply(ctx, db.Admin, "devnet")
	require.Error(t, err)
}
