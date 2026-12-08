// Checks the chain reader against a real database as uf_app with a fake chain: a pass saves, links, confirms and
// credits once; rereading changes nothing; a reorg marks and revives; five replicas act once; a failing row waits
// without stopping the chain and staff hear once; an unexplained transfer between our addresses posts nothing and
// goes to staff. Also checks the HyperCore and EVM sources' conversions.

package chainreader_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/chainreader"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the addresses used by the tests, lower case as the database stores them.
const (
	depositAddr = "0x00000000000000000000000000000000000000d1"
	tillAddr    = "0x00000000000000000000000000000000000000a1"
	gasAddr     = "0x00000000000000000000000000000000000000a2"
	senderAddr  = "0x00000000000000000000000000000000000000e1"
	usdcBase    = "0x036cbd53842c5426634e7929541ec2318f3dcf7e"
	otherToken  = "0x00000000000000000000000000000000000000f1"
)

// fakeChain is an in-memory chain whose block hashes and transfers a test can change.
type fakeChain struct {
	mu        sync.Mutex
	head      int64
	prefix    map[int64]string
	transfers []chainreader.Observed
	headErr   error
}

// hash returns the current hash of a block.
func (f *fakeChain) hash(n int64) string {
	if p, ok := f.prefix[n]; ok {
		return fmt.Sprintf("0x%s%d", p, n)
	}
	return fmt.Sprintf("0xh%d", n)
}

// Head returns the fake chain's newest block.
func (f *fakeChain) Head(_ context.Context) (chainreader.Block, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.headErr != nil {
		return chainreader.Block{}, f.headErr
	}
	return chainreader.Block{Number: f.head, Hash: f.hash(f.head)}, nil
}

// BlockHash returns the current hash of a block.
func (f *fakeChain) BlockHash(_ context.Context, n int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hash(n), nil
}

// Transfers returns the fake transfers in the range that touch one of addrs.
func (f *fakeChain) Transfers(_ context.Context, from, to int64, addrs []string) ([]chainreader.Observed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	watch := map[string]bool{}
	for _, a := range addrs {
		watch[a] = true
	}
	var out []chainreader.Observed
	for _, t := range f.transfers {
		if t.BlockNumber >= from && t.BlockNumber <= to && (watch[t.From] || watch[t.To]) {
			t.BlockHash = f.hash(t.BlockNumber)
			out = append(out, t)
		}
	}
	return out, nil
}

// countingSweeper records every sweep request it is given.
type countingSweeper struct {
	mu       sync.Mutex
	requests []deposit.SweepRequest
}

// RequestSweep records the request.
func (s *countingSweeper) RequestSweep(_ context.Context, _ bun.Tx, req deposit.SweepRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	return nil
}

// count returns how many sweeps were requested.
func (s *countingSweeper) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// fixture holds the rows every reader test starts from.
type fixture struct {
	d       testdb.DB
	app     model.App
	assets  testdb.Assets
	deposit model.BusinessDepositAddress
	legTx   string
}

// setup creates a database with Base, a business deposit address, a till, a gas wallet and one broadcast leg.
func setup(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: depositAddr, PrivyWalletID: "pw-dep-" + uuid.NewString()}
	insert(t, d.Admin, &dep)
	till := privyWallet(t, d.Admin, "till", tillAddr)
	gas := privyWallet(t, d.Admin, "gas", gasAddr)
	move := model.Movement{
		Kind: "gas_top_up", AssetID: assets.USDCBase, Amount: model.NewAmount(5), Route: "same_chain",
		FromPlatformWalletID: &till.ID, ToPlatformWalletID: &gas.ID, IdempotencyKey: "gas:" + uuid.NewString(), Status: "in_progress",
	}
	insert(t, d.Admin, &move)
	legTx := "0x" + fmt.Sprintf("%064x", 7)
	leg := model.MovementLeg{
		MovementID: move.ID, Seq: 1, ChainID: testdb.ChainBase, Action: "transfer", SignerAddress: tillAddr,
		TxHash: &legTx, Status: "broadcast", BroadcastAt: ledger.Ptr(time.Now()),
	}
	insert(t, d.Admin, &leg)
	return fixture{d: d, app: app, assets: assets, deposit: dep, legTx: legTx}
}

// privyWallet inserts an active Privy platform wallet on Base with the given role and address.
func privyWallet(t *testing.T, db bun.IDB, role, address string) model.PlatformWallet {
	t.Helper()
	w := model.PlatformWallet{
		Role: role, ChainID: testdb.ChainBase, Custody: "privy", Label: role, Address: &address,
		PrivyWalletID: ledger.Ptr("pw-" + uuid.NewString()), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	insert(t, db, &w)
	return w
}

// insert writes a fixture row and reads back what the database filled in.
func insert(t *testing.T, db bun.IDB, row any) {
	t.Helper()
	_, err := db.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(t, err)
}

// observed builds one fake transfer.
func observed(tx string, block int64, token, from, to string, amount int64) chainreader.Observed {
	return chainreader.Observed{TxHash: tx, BlockNumber: block, Token: token, Amount: big.NewInt(amount), From: from, To: to}
}

// transfers reads every onchain_transfer row by transaction hash.
func transfers(t *testing.T, db bun.IDB) map[string]model.OnchainTransfer {
	t.Helper()
	var rows []model.OnchainTransfer
	require.NoError(t, db.NewSelect().Model(&rows).Scan(context.Background()))
	out := map[string]model.OnchainTransfer{}
	for _, r := range rows {
		out[r.TxHash] = r
	}
	return out
}

// TestScanSavesConfirmsAndCreditsOnce reads a batch, credits the deposit, and proves reading again changes nothing.
func TestScanSavesConfirmsAndCreditsOnce(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}, transfers: []chainreader.Observed{
		observed("0xaaa", 95, usdcBase, senderAddr, depositAddr, 2_500_000),
		observed(f.legTx, 96, usdcBase, tillAddr, gasAddr, 5),
		observed("0xbbb", 97, otherToken, senderAddr, depositAddr, 9),
		observed("0xccc", 98, usdcBase, senderAddr, "0x00000000000000000000000000000000000000ff", 1),
	}}
	sweeper := &countingSweeper{}
	reader := chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(sweeper, zap.NewNop()),
		chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop())

	require.NoError(t, reader.Scan(ctx))

	rows := transfers(t, f.d.App)
	require.Len(t, rows, 3)
	credited := rows["0xaaa"]
	require.Equal(t, "confirmed", credited.Status)
	require.Equal(t, "matched", credited.Attribution)
	require.Equal(t, f.deposit.ID, *credited.DepositAddressID)
	require.Equal(t, f.app.AppID, *credited.AppID)
	own := rows[f.legTx]
	require.NotNil(t, own.MovementLegID)
	require.Equal(t, "matched", own.Attribution)
	stranger := rows["0xbbb"]
	require.Nil(t, stranger.AssetID)
	require.Equal(t, "unattributed", stranger.Attribution)
	require.Equal(t, 1, sweeper.count())

	treasury, err := ledger.EnsureAccount(ctx, f.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &f.app.AppID})
	require.NoError(t, err)
	balance, err := ledger.Balance(ctx, f.d.App, treasury.ID)
	require.NoError(t, err)
	require.Equal(t, "2500000", balance.String())

	var cursor model.ChainCursor
	require.NoError(t, f.d.App.NewSelect().Model(&cursor).Where("chain_id = ?", testdb.ChainBase).Scan(ctx))
	require.Equal(t, int64(100), cursor.LastBlock)

	_, err = f.d.Admin.ExecContext(ctx, "update chain_cursor set last_block = 89, last_block_hash = '0xh89'")
	require.NoError(t, err)
	require.NoError(t, reader.Scan(ctx))
	require.NoError(t, reader.Scan(ctx))
	require.Len(t, transfers(t, f.d.App), 3)
	require.Equal(t, 1, sweeper.count())
	balance, err = ledger.Balance(ctx, f.d.App, treasury.ID)
	require.NoError(t, err)
	require.Equal(t, "2500000", balance.String())

	var queued int
	require.NoError(t, f.d.Admin.NewSelect().Table("outbox").ColumnExpr("count(*)").Where("app_id = ?", f.app.AppID).Scan(ctx, &queued))
	require.Equal(t, 2, queued)
	testdb.LedgerBalanced(t, f.d)
}

// TestReplicasScanOnce runs five readers for one chain at once, as five replicas would, and proves every effect happens once.
func TestReplicasScanOnce(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}, transfers: []chainreader.Observed{
		observed("0xaaa", 95, usdcBase, senderAddr, depositAddr, 2_500_000),
		observed(f.legTx, 96, usdcBase, tillAddr, gasAddr, 5),
		observed("0xbbb", 97, otherToken, senderAddr, depositAddr, 9),
	}}
	sweeper := &countingSweeper{}
	errs := make(chan error, 15)
	var wg sync.WaitGroup
	for range 5 {
		reader := chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(sweeper, zap.NewNop()),
			chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop())
		wg.Go(func() {
			for range 3 {
				errs <- reader.Scan(ctx)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.NoError(t, chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(sweeper, zap.NewNop()),
		chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop()).Scan(ctx))

	rows := transfers(t, f.d.App)
	require.Len(t, rows, 3)
	require.Equal(t, "confirmed", rows["0xaaa"].Status)
	require.Equal(t, 1, sweeper.count())
	var queued, posts int
	require.NoError(t, f.d.Admin.NewSelect().Table("outbox").ColumnExpr("count(*)").Where("app_id = ?", f.app.AppID).Scan(ctx, &queued))
	require.NoError(t, f.d.Admin.NewSelect().Table("ledger_transaction").ColumnExpr("count(*)").Where("kind = 'business_deposit'").Scan(ctx, &posts))
	require.Equal(t, 2, queued)
	require.Equal(t, 1, posts)
	testdb.LedgerBalanced(t, f.d)
}

// TestReorgMarksAndRevives drops an unconfirmed row when its block is replaced and brings it back on its new block.
func TestReorgMarksAndRevives(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	_, err := f.d.Admin.ExecContext(ctx, "update chain set confirmations_required = 10 where id = ?", testdb.ChainBase)
	require.NoError(t, err)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}, transfers: []chainreader.Observed{
		observed("0xaaa", 95, usdcBase, senderAddr, depositAddr, 1_000_000),
	}}
	reader := chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(&countingSweeper{}, zap.NewNop()),
		chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90, ReorgDepth: 10}, zap.NewNop())
	require.NoError(t, reader.Scan(ctx))
	require.Equal(t, "seen", transfers(t, f.d.App)["0xaaa"].Status)

	chain.mu.Lock()
	for n := int64(94); n <= 101; n++ {
		chain.prefix[n] = "r"
	}
	chain.transfers[0].BlockNumber = 96
	chain.head = 101
	chain.mu.Unlock()

	require.NoError(t, reader.Scan(ctx))
	row := transfers(t, f.d.App)["0xaaa"]
	require.Equal(t, "seen", row.Status)
	require.Equal(t, int64(96), row.BlockNumber)
	require.Equal(t, "0xr96", row.BlockHash)

	chain.mu.Lock()
	chain.head = 120
	chain.mu.Unlock()
	require.NoError(t, reader.Scan(ctx))
	require.Equal(t, "confirmed", transfers(t, f.d.App)["0xaaa"].Status)
	testdb.LedgerBalanced(t, f.d)
}

// setHeadErr makes the fake chain's head fail with err, or succeed again when err is nil.
func (f *fakeChain) setHeadErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headErr = err
}

// TestNodeBehindPassesQuietly checks a lagging node ends passes quietly until it lasts too long, and other errors fail.
func TestNodeBehindPassesQuietly(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}}
	reader := chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(&countingSweeper{}, zap.NewNop()),
		chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop())

	for _, behind := range []error{fmt.Errorf("x: %w", solana.ErrBlockNotReady), fmt.Errorf("x: %w", evm.ErrBlockNotReady)} {
		chain.setHeadErr(behind)
		for range 12 {
			require.NoError(t, reader.Scan(ctx))
		}
		require.ErrorIs(t, reader.Scan(ctx), behind)
		chain.setHeadErr(nil)
		require.NoError(t, reader.Scan(ctx))
	}

	chain.setHeadErr(errors.New("rpc down"))
	require.Error(t, reader.Scan(ctx))
}

// failingHandler fails on one transaction hash and hands every other transfer to the deposit processor.
type failingHandler struct {
	bad  string
	next chainreader.Handler
}

// OnConfirmed fails on the bad transaction and passes the rest on.
func (h failingHandler) OnConfirmed(ctx context.Context, tx bun.Tx, t model.OnchainTransfer) error {
	if t.TxHash == h.bad {
		return errors.New("handler broke")
	}
	return h.next.OnConfirmed(ctx, tx, t)
}

// recordingAlerts keeps every review the reader asked staff for.
type recordingAlerts struct {
	mu   sync.Mutex
	seen []chainreader.Review
}

// TransferNeedsReview records the review.
func (a *recordingAlerts) TransferNeedsReview(_ context.Context, r chainreader.Review) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, r)
	return nil
}

// codes returns the review codes seen, in order.
func (a *recordingAlerts) codes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, r := range a.seen {
		out = append(out, r.Code)
	}
	return out
}

// TestFailingRowDoesNotStopTheChain fails one row's confirmation and checks the rows after it confirm, staff hear once and the row is retried after its wait.
func TestFailingRowDoesNotStopTheChain(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}, transfers: []chainreader.Observed{
		observed("0xbad", 95, usdcBase, senderAddr, depositAddr, 1_000_000),
		observed("0xgood", 96, usdcBase, senderAddr, depositAddr, 2_000_000),
	}}
	alerts := &recordingAlerts{}
	handler := failingHandler{bad: "0xbad", next: deposit.NewProcessor(&countingSweeper{}, zap.NewNop())}
	reader := chainreader.New(f.d.App.DB, chain, handler, chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop()).WithAlerter(alerts)

	require.NoError(t, reader.Scan(ctx))
	require.NoError(t, reader.Scan(ctx))
	rows := transfers(t, f.d.App)
	require.Equal(t, "seen", rows["0xbad"].Status)
	require.Equal(t, "confirmed", rows["0xgood"].Status)
	require.Equal(t, []string{chainreader.ReviewConfirmFailing}, alerts.codes())

	_, err := f.d.Admin.ExecContext(ctx, "update work_backoff set next_attempt_at = now() - interval '1 second'")
	require.NoError(t, err)
	require.NoError(t, reader.Scan(ctx))
	require.Equal(t, []string{chainreader.ReviewConfirmFailing}, alerts.codes(), "staff hear about a failing row once")
	var attempts int
	require.NoError(t, f.d.Admin.NewSelect().Table("work_backoff").Column("attempts").Scan(ctx, &attempts))
	require.Equal(t, 2, attempts)
	testdb.LedgerBalanced(t, f.d)
}

// TestUnexplainedInternalTransferGoesToStaff moves coins between two of our addresses with no leg and checks nothing is posted and staff are told.
func TestUnexplainedInternalTransferGoesToStaff(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	chain := &fakeChain{head: 100, prefix: map[int64]string{}, transfers: []chainreader.Observed{
		observed("0xinside", 95, usdcBase, tillAddr, depositAddr, 3_000_000),
	}}
	alerts := &recordingAlerts{}
	reader := chainreader.New(f.d.App.DB, chain, deposit.NewProcessor(&countingSweeper{}, zap.NewNop()),
		chainreader.Config{ChainID: testdb.ChainBase, StartBlock: 90}, zap.NewNop()).WithAlerter(alerts)

	require.NoError(t, reader.Scan(ctx))
	row := transfers(t, f.d.App)["0xinside"]
	require.Equal(t, "confirmed", row.Status)
	require.Equal(t, "internal", row.Attribution)
	require.Equal(t, []string{chainreader.ReviewInternalUnmatched}, alerts.codes())
	posted, err := f.d.Admin.NewSelect().Table("ledger_transaction").Where("onchain_transfer_id = ?", row.ID).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, posted)
	testdb.LedgerBalanced(t, f.d)
}

// fakeHyperCore returns fixed ledger updates for any account.
type fakeHyperCore struct {
	updates []hyperliquid.LedgerUpdate
}

// LedgerUpdates returns the fixed updates.
func (f fakeHyperCore) LedgerUpdates(_ context.Context, _ string, _, _ time.Time) ([]hyperliquid.LedgerUpdate, error) {
	return f.updates, nil
}

// update builds one HyperCore ledger update with the given delta.
func update(t *testing.T, ms int64, hash string, delta map[string]string) hyperliquid.LedgerUpdate {
	t.Helper()
	raw, err := json.Marshal(delta)
	require.NoError(t, err)
	return hyperliquid.LedgerUpdate{Time: ms, Hash: hash, Delta: raw}
}

// TestHyperCoreSourceReadsUSDCSends turns USDC sends into 6-decimal base units, rounding extra digits down, and ignores the rest.
func TestHyperCoreSourceReadsUSDCSends(t *testing.T) {
	src := chainreader.NewHyperCoreSource(fakeHyperCore{updates: []hyperliquid.LedgerUpdate{
		update(t, 1000, "0xAA", map[string]string{"type": "internalTransfer", "usdc": "1.5", "user": "0xAB", "destination": "0xCD"}),
		update(t, 1001, "0xBB", map[string]string{"type": "spotTransfer", "token": "HYPE", "amount": "3", "user": "0xab", "destination": "0xcd"}),
		update(t, 1002, "0xCC", map[string]string{"type": "deposit", "usdc": "10"}),
		update(t, 1003, "0xEE", map[string]string{"type": "spotTransfer", "token": "USDC", "amount": "0.12345678", "user": "0xab", "destination": "0xcd"}),
		update(t, 1004, "0xFF", map[string]string{"type": "send", "token": "USDC", "amount": "0.00000099", "user": "0xab", "destination": "0xcd"}),
		update(t, 5000, "0xDD", map[string]string{"type": "send", "token": "USDC", "amount": "2", "user": "0xab", "destination": "0xcd"}),
	}}, "0", 6, func() time.Time { return time.UnixMilli(10_000) })
	got, err := src.Transfers(context.Background(), 0, 2000, []string{"0xab", "0xcd"})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "1500000", got[0].Amount.String())
	require.Equal(t, "123456", got[1].Amount.String())
	require.Equal(t, "0xaa", got[0].TxHash)
	require.Equal(t, "0xab", got[0].From)
	require.Equal(t, "0", got[0].Token)
	head, err := src.Head(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(5000), head.Number)
}

// fakeEVM returns one fixed transfer log and fixed block hashes.
type fakeEVM struct{}

// Head returns block 10.
func (fakeEVM) Head(_ context.Context) (evm.BlockRef, error) {
	return evm.BlockRef{Number: 10, Hash: common.HexToHash("0xAB")}, nil
}

// BlockAt returns a block whose hash is its number.
func (fakeEVM) BlockAt(_ context.Context, n uint64) (evm.BlockRef, error) {
	return evm.BlockRef{Number: n, Hash: common.BigToHash(new(big.Int).SetUint64(n))}, nil
}

// TransfersTouching returns one mixed-case transfer log.
func (fakeEVM) TransfersTouching(_ context.Context, _, _ uint64, tokens, _ []common.Address) ([]evm.Transfer, error) {
	if tokens != nil {
		return nil, fmt.Errorf("token filter must be empty so wrong tokens are seen")
	}
	return []evm.Transfer{{
		Token: common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e"), From: common.HexToAddress("0xE1"),
		To: common.HexToAddress("0xD1"), Amount: big.NewInt(3), TxHash: common.HexToHash("0xF00D"), LogIndex: 4, BlockNumber: 9,
		BlockHash: common.HexToHash("0xBEEF"),
	}}, nil
}

// TestEVMSourceLowercases reads every token and returns addresses and hashes in lower case.
func TestEVMSourceLowercases(t *testing.T) {
	got, err := chainreader.NewEVMSource(fakeEVM{}).Transfers(context.Background(), 1, 10, []string{depositAddr})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, usdcBase, got[0].Token)
	require.Equal(t, depositAddr, got[0].To)
	require.Equal(t, 4, got[0].EventIndex)
	require.Equal(t, int64(9), got[0].BlockNumber)
}
