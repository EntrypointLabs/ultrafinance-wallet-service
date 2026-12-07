// Checks the deposit processor against a real database as the uf_app role: USDC at a deposit address is
// credited once however often it is handled, USDC at a customer wallet is held as unattributed, a token we do
// not know is marked without a ledger post, a transfer leaving our wallet unasked is flagged, the
// unattributed list pages newest first for one app only, and five replicas handling one deposit credit it once.

package deposit

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// These are the addresses used by the tests, lower case as the database stores them.
const (
	depositAddr  = "0x00000000000000000000000000000000000000d1"
	customerAddr = "0x00000000000000000000000000000000000000c1"
	senderAddr   = "0x00000000000000000000000000000000000000e1"
	usdcBase     = "0x036cbd53842c5426634e7929541ec2318f3dcf7e"
)

// recordingSweeper records every sweep request it is given.
type recordingSweeper struct {
	mu       sync.Mutex
	requests []SweepRequest
}

// RequestSweep records the request.
func (s *recordingSweeper) RequestSweep(_ context.Context, _ bun.Tx, req SweepRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	return nil
}

// fixture holds the rows every processor test starts from.
type fixture struct {
	d        testdb.DB
	app      model.App
	assets   testdb.Assets
	deposit  model.BusinessDepositAddress
	customer model.CustomerWallet
}

// setup creates a database with an app that has a Base deposit address and a customer wallet.
func setup(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: depositAddr, PrivyWalletID: "pw-" + uuid.NewString()}
	insert(t, d.Admin, &dep)
	cust := testdb.Customer(t, d.Admin, app)
	wallet := model.CustomerWallet{AppID: app.AppID, CustomerID: cust.ID, PrivyWalletID: "pw-" + uuid.NewString(), ChainFamily: "evm", Address: customerAddr}
	insert(t, d.Admin, &wallet)
	return fixture{d: d, app: app, assets: assets, deposit: dep, customer: wallet}
}

// insert writes a fixture row and reads back what the database filled in.
func insert(t *testing.T, db bun.IDB, row any) {
	t.Helper()
	_, err := db.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(t, err)
}

// confirmed inserts a confirmed on-chain transfer as the chain reader would leave it.
func confirmed(t *testing.T, db bun.IDB, row model.OnchainTransfer) model.OnchainTransfer {
	t.Helper()
	row.ChainID = testdb.ChainBase
	row.TxHash = "0x" + uuid.NewString()
	row.BlockNumber, row.BlockHash = 10, "0xh10"
	row.Status, row.ConfirmedAt = "confirmed", ledger.Ptr(time.Now())
	insert(t, db, &row)
	return row
}

// handle runs the processor on one transfer in its own transaction.
func handle(t *testing.T, d testdb.DB, p *Processor, row model.OnchainTransfer) {
	t.Helper()
	require.NoError(t, store.InTx(context.Background(), d.App.DB, func(ctx context.Context, tx bun.Tx) error {
		return p.OnConfirmed(ctx, tx, row)
	}))
}

// attribution reads a transfer's attribution.
func attribution(t *testing.T, db bun.IDB, id uuid.UUID) string {
	t.Helper()
	var row model.OnchainTransfer
	require.NoError(t, db.NewSelect().Model(&row).Where("id = ?", id).Scan(context.Background()))
	return row.Attribution
}

// balance reads the balance of the account with this identity.
func balance(t *testing.T, db bun.IDB, key ledger.AccountKey) string {
	t.Helper()
	acc, err := ledger.EnsureAccount(context.Background(), db, key)
	require.NoError(t, err)
	b, err := ledger.Balance(context.Background(), db, acc.ID)
	require.NoError(t, err)
	return b.String()
}

// TestCreditsDepositOnce credits USDC at a deposit address and posts nothing new when it is handled again.
func TestCreditsDepositOnce(t *testing.T) {
	f := setup(t)
	sweeper := &recordingSweeper{}
	p := NewProcessor(sweeper, zap.NewNop())
	row := confirmed(t, f.d.Admin, model.OnchainTransfer{
		TokenAddress: ledger.Ptr(usdcBase), AssetID: &f.assets.USDCBase, Amount: model.NewAmount(7_000_000),
		FromAddress: senderAddr, ToAddress: depositAddr, AppID: &f.app.AppID, DepositAddressID: &f.deposit.ID,
	})
	handle(t, f.d, p, row)
	handle(t, f.d, p, row)

	require.Equal(t, "matched", attribution(t, f.d.App, row.ID))
	require.Equal(t, "7000000", balance(t, f.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &f.app.AppID}))
	require.Len(t, sweeper.requests, 1)
	require.Equal(t, row.ID, sweeper.requests[0].OnchainTransferID)
	require.Equal(t, f.deposit.ID, sweeper.requests[0].DepositAddressID)
	var queued int
	require.NoError(t, f.d.Admin.NewSelect().Table("outbox").ColumnExpr("count(*)").Where("topic = ?", TopicCredited).Scan(context.Background(), &queued))
	require.Equal(t, 1, queued)
	testdb.LedgerBalanced(t, f.d)
}

// TestReplicasCreditOnce hands one deposit to five replicas at once and proves one sweep, one outbox row and one ledger post.
func TestReplicasCreditOnce(t *testing.T) {
	f := setup(t)
	sweeper := &recordingSweeper{}
	row := confirmed(t, f.d.Admin, model.OnchainTransfer{
		TokenAddress: ledger.Ptr(usdcBase), AssetID: &f.assets.USDCBase, Amount: model.NewAmount(3_000_000),
		FromAddress: senderAddr, ToAddress: depositAddr, AppID: &f.app.AppID, DepositAddressID: &f.deposit.ID,
	})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			handle(t, f.d, NewProcessor(sweeper, zap.NewNop()), row)
		})
	}
	wg.Wait()

	require.Len(t, sweeper.requests, 1)
	require.Equal(t, "3000000", balance(t, f.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &f.app.AppID}))
	ctx := context.Background()
	var queued, posts int
	require.NoError(t, f.d.Admin.NewSelect().Table("outbox").ColumnExpr("count(*)").Where("topic = ?", TopicCredited).Scan(ctx, &queued))
	require.NoError(t, f.d.Admin.NewSelect().Table("ledger_transaction").ColumnExpr("count(*)").Where("onchain_transfer_id = ?", row.ID).Scan(ctx, &posts))
	require.Equal(t, 1, queued)
	require.Equal(t, 1, posts)
	testdb.LedgerBalanced(t, f.d)
}

// TestHoldsStrayArrivals records USDC at a customer wallet and an unknown token at a deposit address as unattributed.
func TestHoldsStrayArrivals(t *testing.T) {
	f := setup(t)
	sweeper := &recordingSweeper{}
	p := NewProcessor(sweeper, zap.NewNop())
	stray := confirmed(t, f.d.Admin, model.OnchainTransfer{
		TokenAddress: ledger.Ptr(usdcBase), AssetID: &f.assets.USDCBase, Amount: model.NewAmount(3),
		FromAddress: senderAddr, ToAddress: customerAddr, AppID: &f.app.AppID, CustomerWalletID: &f.customer.ID,
	})
	unknown := confirmed(t, f.d.Admin, model.OnchainTransfer{
		TokenAddress: ledger.Ptr("0x00000000000000000000000000000000000000f1"), Amount: model.NewAmount(9),
		FromAddress: senderAddr, ToAddress: depositAddr, AppID: &f.app.AppID, DepositAddressID: &f.deposit.ID,
	})
	handle(t, f.d, p, stray)
	handle(t, f.d, p, stray)
	handle(t, f.d, p, unknown)

	require.Equal(t, "unattributed", attribution(t, f.d.App, stray.ID))
	require.Equal(t, "unattributed", attribution(t, f.d.App, unknown.ID))
	require.Empty(t, sweeper.requests)
	require.Equal(t, "3", balance(t, f.d.App, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC", AppID: &f.app.AppID}))
	require.Equal(t, "0", balance(t, f.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &f.app.AppID}))
	testdb.LedgerBalanced(t, f.d)
}

// TestFlagsUnaskedOutflow marks a transfer leaving our deposit address without a leg as unattributed, with no posting.
func TestFlagsUnaskedOutflow(t *testing.T) {
	f := setup(t)
	p := NewProcessor(&recordingSweeper{}, zap.NewNop())
	out := confirmed(t, f.d.Admin, model.OnchainTransfer{
		TokenAddress: ledger.Ptr(usdcBase), AssetID: &f.assets.USDCBase, Amount: model.NewAmount(1),
		FromAddress: depositAddr, ToAddress: senderAddr, AppID: &f.app.AppID, DepositAddressID: &f.deposit.ID,
	})
	handle(t, f.d, p, out)
	require.Equal(t, "unattributed", attribution(t, f.d.App, out.ID))
	var posted int
	require.NoError(t, f.d.Admin.NewSelect().Table("ledger_transaction").ColumnExpr("count(*)").Scan(context.Background(), &posted))
	require.Zero(t, posted)
}

// TestListsUnattributedNewestFirst pages through one app's unattributed transfers and never shows another app's.
func TestListsUnattributedNewestFirst(t *testing.T) {
	f := setup(t)
	other := testdb.App(t, f.d.Admin)
	var ids []uuid.UUID
	for i := range 3 {
		row := confirmed(t, f.d.Admin, model.OnchainTransfer{
			TokenAddress: ledger.Ptr(usdcBase), Amount: model.NewAmount(int64(i + 1)), FromAddress: senderAddr,
			ToAddress: depositAddr, AppID: &f.app.AppID, DepositAddressID: &f.deposit.ID, Attribution: "unattributed",
		})
		ids = append(ids, row.ID)
	}
	ctx := context.Background()
	first, err := listUnattributed(ctx, f.d.App, f.app.AppID, store.Page{Limit: 2})
	require.NoError(t, err)
	require.Len(t, first, 3)
	require.Equal(t, ids[2], first[0].ID)
	require.Equal(t, ids[1], first[1].ID)
	rest, err := listUnattributed(ctx, f.d.App, f.app.AppID, store.Page{Limit: 2, After: first[1].ID})
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Equal(t, ids[0], rest[0].ID)
	none, err := listUnattributed(ctx, f.d.App, other.AppID, store.Page{Limit: 2})
	require.NoError(t, err)
	require.Empty(t, none, fmt.Sprintf("app %d must not see app %d's transfers", other.AppID, f.app.AppID))
}
