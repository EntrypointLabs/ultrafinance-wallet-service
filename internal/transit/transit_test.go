// Runs the executor and sweeper against a real Postgres with fake chains and a fake Iris: same-chain refills and
// sweeps (a failed one retried as its next attempt), CCTP into HyperCore with Circle's fee, dropped, held, replaced,
// reverted and unsignable legs, reverted mints, fair turns, five replicas racing on the same work, unattributed coins
// sent back and posted once, and the EVM adapter's receipts, L1 fee, used nonces and nonce filling.

package transit_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/staffledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// hashSeq makes every fake transaction hash unique.
var hashSeq atomic.Int64

// fakeChain signs and confirms every step, unless told to drop or fail one, to refuse signing, or to settle a
// replaced leg on the earlier attempt that used its nonce.
type fakeChain struct {
	mu            sync.Mutex
	prepared      int
	failBroadcast int
	outcomes      []transit.Outcome
	prepareErr    error
	landEarlier   bool
	steps         []transit.Step
	filled        []int64
}

// Prepare hands out a new fake hash, or the configured error.
func (f *fakeChain) Prepare(_ context.Context, step transit.Step) (transit.Signed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, step)
	if f.prepareErr != nil {
		return transit.Signed{}, f.prepareErr
	}
	f.prepared++
	return transit.Signed{TxHash: fmt.Sprintf("0x%064x", hashSeq.Add(1))}, nil
}

// FillNonce records the nonce it was asked to fill and returns a fixed hash.
func (f *fakeChain) FillNonce(_ context.Context, _ string, nonce int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filled = append(f.filled, nonce)
	return "0xfill", nil
}

// Broadcast fails as many times as asked, then succeeds.
func (f *fakeChain) Broadcast(_ context.Context, _ transit.Step, _ transit.Signed) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failBroadcast > 0 {
		f.failBroadcast--
		return errors.New("node unreachable")
	}
	return nil
}

// Check returns the queued outcomes first, then confirms with a gas fee, on an earlier attempt when told to.
func (f *fakeChain) Check(_ context.Context, step transit.Step) (transit.Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.outcomes) > 0 {
		out := f.outcomes[0]
		f.outcomes = f.outcomes[1:]
		return out, nil
	}
	out := transit.Outcome{State: transit.StateConfirmed, FeeAmount: big.NewInt(21000)}
	if f.landEarlier && len(step.Earlier) > 0 {
		out.TxHash = step.Earlier[0]
	}
	if step.Leg.Action == transit.ActionCCTPBurn {
		out.MessageHash = "0xabc"
	}
	return out, nil
}

// burns returns the burn requests of the steps signed so far.
func (f *fakeChain) burns() []cctp.BurnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []cctp.BurnRequest
	for _, s := range f.steps {
		if s.Burn != nil {
			out = append(out, *s.Burn)
		}
	}
	return out
}

// count returns how many steps were signed.
func (f *fakeChain) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepared
}

// fakeIris quotes fixed fees and attests every burn with a message carrying the given fee.
type fakeIris struct {
	amount int64
	fee    int64
}

// Fees quotes standard and fast transfers.
func (f fakeIris) Fees(_ context.Context, _ cctp.FeeQuery) ([]cctp.RouteFee, error) {
	return []cctp.RouteFee{
		{FinalityThreshold: cctp.FinalityStandard, MinimumFeeBps: 0, ForwardFee: &cctp.ForwardFee{Medium: 200_000}},
		{FinalityThreshold: cctp.FinalityFast, MinimumFeeBps: 1, ForwardFee: &cctp.ForwardFee{Medium: 200_000}},
	}, nil
}

// Messages returns one attested message, already forwarded into HyperCore.
func (f fakeIris) Messages(_ context.Context, _ cctp.Domain, txHash string) ([]cctp.IrisMessage, cctp.AttestationStatus, error) {
	return []cctp.IrisMessage{{
		Message: hexutil.Encode(message(f.amount, f.fee)), Attestation: "0x01", Status: cctp.StatusComplete, EventNonce: "7",
		ForwardState: cctp.ForwardComplete, DestinationMintTxHash: "0xf" + txHash[3:],
	}}, cctp.StatusComplete, nil
}

// Reattest accepts every request.
func (f fakeIris) Reattest(context.Context, string) error {
	return nil
}

// message builds an attested CCTP v2 burn message for an amount and the fee Circle kept.
func message(amount, fee int64) []byte {
	b := make([]byte, 148+228)
	binary.BigEndian.PutUint32(b[0:4], 1)
	body := b[148:]
	big.NewInt(amount).FillBytes(body[68:100])
	big.NewInt(fee * 2).FillBytes(body[132:164])
	big.NewInt(fee).FillBytes(body[164:196])
	return b
}

// gateFunc lets a plain function act as the signing gate.
type gateFunc func() error

// Check calls the function.
func (g gateFunc) Check(context.Context, bun.IDB, model.Movement, model.MovementLeg, signing.Party, bool) error {
	return g()
}

// env is one test database with our reserve and tills on it.
type env struct {
	d        testdb.DB
	a        testdb.Assets
	staff    model.PlatformUser
	reserve  model.PlatformWallet
	baseTill model.PlatformWallet
	coreTill model.PlatformWallet
	chain    *fakeChain
}

// setup creates the database, the reserve on Base and the Base and HyperCore tills.
func setup(t *testing.T) env {
	t.Helper()
	d := testdb.New(t)
	e := env{d: d, a: testdb.Seed(t, d.Admin), staff: testdb.PlatformUser(t, d.Admin, "engineer"), chain: &fakeChain{}}
	e.reserve = platformWallet(t, d, model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe",
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("reserve-1"),
	}, "0x1111111111111111111111111111111111111111")
	e.baseTill = platformWallet(t, d, model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainBase, Custody: "privy",
		PrivyWalletID: ledger.Ptr("pw-base"),
	}, "0x2222222222222222222222222222222222222222")
	e.coreTill = platformWallet(t, d, model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy",
		PrivyWalletID: ledger.Ptr("pw-core"),
	}, "0x3333333333333333333333333333333333333333")
	return e
}

// platformWallet inserts an active platform wallet at an address.
func platformWallet(t *testing.T, d testdb.DB, w model.PlatformWallet, address string) model.PlatformWallet {
	t.Helper()
	w.Label, w.Address, w.Status = w.Role+"-"+w.ChainID, &address, "active"
	_, err := d.Admin.NewInsert().Model(&w).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return w
}

// executor builds an executor over the app role with the fake Base chain and Iris.
func (e env) executor(t *testing.T, iris transit.Attestor, gate transit.SigningGate) *transit.Executor {
	t.Helper()
	if gate == nil {
		gate = gateFunc(func() error { return nil })
	}
	x, err := transit.New(e.d.App.DB, map[string]transit.Chain{testdb.ChainBase: e.chain}, iris, gate, nil,
		transit.Options{EVMDropAfter: time.Nanosecond})
	require.NoError(t, err)
	return x
}

// seed puts our own money into a wallet with a staff equity contribution.
func (e env) seed(t *testing.T, w model.PlatformWallet, assetID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	hold, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assetID, PlatformWalletID: &w.ID})
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key("seed", w.ID), ActorType: ledger.ActorPlatformUser, ActorID: e.staff.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: hold.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// movement inserts a requested movement as the app role.
func (e env) movement(t *testing.T, m model.Movement) model.Movement {
	t.Helper()
	m.Status, m.IdempotencyKey = transit.MovementRequested, uuid.NewString()
	_, err := e.d.App.NewInsert().Model(&m).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return m
}

// drive runs the executor until the movement is closed or a step budget runs out.
func drive(t *testing.T, x *transit.Executor, d testdb.DB, id uuid.UUID) model.Movement {
	t.Helper()
	ctx := context.Background()
	var m model.Movement
	for range 30 {
		_, err := x.RunOnce(ctx)
		require.NoError(t, err)
		require.NoError(t, d.Admin.NewSelect().Model(&m).Where("id = ?", id).Scan(ctx))
		if m.Status == transit.MovementCompleted || m.Status == transit.MovementFailed {
			return m
		}
	}
	return m
}

// balance reads one wallet's ledger balance for an asset, or zero.
func balance(t *testing.T, d testdb.DB, key ledger.AccountKey) string {
	t.Helper()
	ctx := context.Background()
	acc, err := ledger.EnsureAccount(ctx, d.App, key)
	require.NoError(t, err)
	b, err := ledger.Balance(ctx, d.App, acc.ID)
	require.NoError(t, err)
	return b.String()
}

// waitPasses lets every movement the executor backed off after a failure be tried again, as if its wait had passed.
func waitPasses(t *testing.T, d testdb.DB) {
	t.Helper()
	_, err := d.Admin.ExecContext(context.Background(), "update work_backoff set next_attempt_at = now() - interval '1 second'")
	require.NoError(t, err)
}

// legs returns a movement's legs in order.
func legs(t *testing.T, d testdb.DB, id uuid.UUID) []model.MovementLeg {
	t.Helper()
	var out []model.MovementLeg
	require.NoError(t, d.Admin.NewSelect().Model(&out).Where("movement_id = ?", id).OrderExpr("seq, attempt").Scan(context.Background()))
	return out
}

// TestReserveRefillPullsAndBooks runs a spending-limit pull on Base and books it as reserve_refill.
func TestReserveRefillPullsAndBooks(t *testing.T) {
	e := setup(t)
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(300_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 1)
	require.Equal(t, transit.ActionSpendingLimitPull, ls[0].Action)
	require.Equal(t, "0x2222222222222222222222222222222222222222", ls[0].SignerAddress)
	require.Equal(t, int64(0), *ls[0].Nonce)
	require.Equal(t, "21000", ls[0].FeeAmount.String())
	require.Equal(t, e.a.ETHBase, *ls[0].FeeAssetID)
	require.Equal(t, "300000000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, PlatformWalletID: &e.baseTill.ID}))
	require.Equal(t, "700000000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, PlatformWalletID: &e.reserve.ID}))
	require.Equal(t, 1, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// insertLimit records an active spending limit from the Base reserve to the Base till.
func insertLimit(t *testing.T, e env) {
	t.Helper()
	l := model.ReserveSpendingLimit{
		ChainID: testdb.ChainBase, ReserveWalletID: e.reserve.ID, TillWalletID: e.baseTill.ID, AssetID: e.a.USDCBase,
		Amount: model.NewAmount(500_000_000), PeriodSeconds: 86400, OnchainRef: ledger.Ptr("allowance-module"), Status: "active",
	}
	_, err := e.d.Admin.NewInsert().Model(&l).Exec(context.Background())
	require.NoError(t, err)
}

// TestHyperCoreRefillOverCCTP burns on Base into HyperCore through the forwarder and books Circle's fee as our expense.
func TestHyperCoreRefillOverCCTP(t *testing.T) {
	e := setup(t)
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	m := e.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: e.a.USDCBase, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &e.baseTill.ID, ToPlatformWalletID: &e.coreTill.ID,
	})

	got := drive(t, e.executor(t, fakeIris{amount: 100_000_000, fee: 210_000}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 2)
	require.Equal(t, transit.ActionCCTPBurn, ls[0].Action)
	require.Equal(t, "0xabc", *ls[0].CCTPMessageHash)
	require.Equal(t, transit.ActionCCTPMint, ls[1].Action)
	require.Equal(t, testdb.ChainHyperEVM, ls[1].ChainID)
	require.Equal(t, transit.LegConfirmed, ls[1].Status)
	require.Equal(t, "99790000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCHyperCore, PlatformWalletID: &e.coreTill.ID}))
	require.Equal(t, "210000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: "USDC"}))
	require.Equal(t, "0", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountInTransit, Unit: "USDC", AssetID: &e.a.USDCBase, TransitRoute: ledger.Ptr(ledger.TransitCCTP)}))
	n, err := e.d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindFeeCharge).Count(context.Background())
	require.NoError(t, err)
	require.Zero(t, n)
	testdb.LedgerBalanced(t, e.d)
}

// TestBusinessCCTPRechargesCircleFee funds a customer's venue account over fast CCTP and charges Circle's fee to the business.
func TestBusinessCCTPRechargesCircleFee(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	app := testdb.App(t, e.d.Admin)
	customer := testdb.Customer(t, e.d.Admin, app)
	venue := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x4444444444444444444444444444444444444444"}
	_, err := e.d.Admin.NewInsert().Model(&venue).Returning("*").Exec(ctx)
	require.NoError(t, err)
	testdb.FundTreasury(t, e.d, app, e.a.USDCBase, model.NewAmount(50_000_000))
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	m := e.movement(t, model.Movement{
		AppID: &app.AppID, CustomerID: &customer.ID, Kind: "fund_customer", AssetID: e.a.USDCBase,
		Amount: model.NewAmount(20_000_000), Route: transit.RouteCCTPFast, FromPlatformWalletID: &e.baseTill.ID, ToVenueAccountID: &venue.ID,
	})

	got := drive(t, e.executor(t, fakeIris{amount: 20_000_000, fee: 202_000}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, "19798000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountVenueHolding, Unit: "USDC", AssetID: &e.a.USDCHyperCore, AppID: &app.AppID, VenueAccountID: &venue.ID}))
	require.Equal(t, "49798000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &app.AppID}))
	require.Equal(t, "202000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountPlatformRevenue, Unit: "USDC"}))
	testdb.LedgerBalanced(t, e.d)
}

// TestSweepRequiresCreditThenSweepsOnce sweeps a credited deposit to the reserve, and asking twice gives one movement.
func TestSweepRequiresCreditThenSweepsOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	app := testdb.App(t, e.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x5555555555555555555555555555555555555555", PrivyWalletID: "pw-dep"}
	_, err := e.d.Admin.NewInsert().Model(&dep).Returning("*").Exec(ctx)
	require.NoError(t, err)
	now := time.Now()
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xdep", BlockNumber: 10, BlockHash: "0xblock", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(25_000_000), FromAddress: "0x9999999999999999999999999999999999999999", ToAddress: dep.Address,
		AppID: &app.AppID, DepositAddressID: &dep.ID, Attribution: "matched", Status: "confirmed", ConfirmedAt: &now,
	}
	_, err = e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)

	sweeper := transit.NewSweeper(e.d.App.DB)
	_, err = sweeper.RequestSweep(ctx, ot.ID)
	require.ErrorIs(t, err, transit.ErrNotCredited)

	depHold, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, AppID: &app.AppID, DepositAddressID: &dep.ID})
	require.NoError(t, err)
	treasury, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &app.AppID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.App, ledger.PostRequest{
		Kind: ledger.KindBusinessDeposit, AppID: &app.AppID, OnchainTransferID: &ot.ID,
		IdempotencyKey: ledger.Key(ledger.KindBusinessDeposit, ot.ID), Entries: []ledger.Entry{
			{AccountID: depHold.ID, Direction: ledger.Debit, Amount: ot.Amount},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: ot.Amount},
		},
	})
	require.NoError(t, err)

	first, err := sweeper.RequestSweep(ctx, ot.ID)
	require.NoError(t, err)
	second, err := sweeper.RequestSweep(ctx, ot.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, first.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, "25000000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, PlatformWalletID: &e.reserve.ID}))
	require.Equal(t, "0", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, AppID: &app.AppID, DepositAddressID: &dep.ID}))
	require.Equal(t, dep.Address, legs(t, e.d, first.ID)[0].SignerAddress)
	testdb.LedgerBalanced(t, e.d)
}

// TestDroppedLegRetriesWithSameNonce drops an unknown transaction and resends it at the same nonce as a new attempt.
func TestDroppedLegRetriesWithSameNonce(t *testing.T) {
	e := setup(t)
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	e.chain.outcomes = []transit.Outcome{{State: transit.StateGone, NonceFree: true, Reason: "unknown"}}
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 2)
	require.Equal(t, transit.LegDropped, ls[0].Status)
	require.Equal(t, transit.LegConfirmed, ls[1].Status)
	require.Equal(t, *ls[0].Nonce, *ls[1].Nonce)
	require.Equal(t, 2, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// TestGateHoldsAndBroadcastFailureRechecks holds a leg while the gate refuses, then survives a failed broadcast without signing twice.
func TestGateHoldsAndBroadcastFailureRechecks(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})

	held := e.executor(t, fakeIris{}, gateFunc(func() error { return errors.New("signing paused") }))
	_, err := held.RunOnce(ctx)
	require.NoError(t, err)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 1)
	require.Equal(t, transit.LegPending, ls[0].Status)
	require.Contains(t, *ls[0].Error, "signing paused")
	require.Nil(t, ls[0].Nonce)
	require.Zero(t, e.chain.count())

	e.chain.failBroadcast = 1
	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// TestReplicasNeverRepeatWork races five replicas on a refill and a CCTP refill and checks each leg is signed and booked once.
func TestReplicasNeverRepeatWork(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	insertLimit(t, e)
	refill := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(5_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})
	cross := e.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: e.a.USDCBase, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &e.baseTill.ID, ToPlatformWalletID: &e.coreTill.ID,
	})

	iris := fakeIris{amount: 100_000_000, fee: 210_000}
	var wg sync.WaitGroup
	for range 5 {
		x := e.executor(t, iris, nil)
		wg.Go(func() {
			for range 40 {
				_, _ = x.RunOnce(ctx)
			}
		})
	}
	wg.Wait()

	for _, id := range []uuid.UUID{refill.ID, cross.ID} {
		var m model.Movement
		require.NoError(t, e.d.Admin.NewSelect().Model(&m).Where("id = ?", id).Scan(ctx))
		require.Equal(t, transit.MovementCompleted, m.Status)
	}
	require.Equal(t, 2, e.chain.count(), "one signature for the pull and one for the burn")
	require.Len(t, legs(t, e.d, refill.ID), 1)
	require.Len(t, legs(t, e.d, cross.ID), 2)
	for _, kind := range []string{ledger.KindReserveRefill, ledger.KindTransitSend, ledger.KindTransitReceive} {
		n, err := e.d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", kind).Count(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, kind)
	}
	testdb.LedgerBalanced(t, e.d)
}

// TestEVMPullOnlyPaysTheTill checks the EVM adapter refuses a spending-limit pull to anyone but the sending till.
func TestEVMPullOnlyPaysTheTill(t *testing.T) {
	addrs, _ := cctp.AddressesFor(cctp.Testnet)
	d, err := safe.DeploymentFor(big.NewInt(84532))
	require.NoError(t, err)
	c := transit.NewEVMChain(nil, nil, big.NewInt(84532), d, addrs)
	till := "0x2222222222222222222222222222222222222222"
	step := transit.Step{
		Leg:  model.MovementLeg{Action: transit.ActionSpendingLimitPull, SignerAddress: till},
		From: transit.End{Address: "0x1111111111111111111111111111111111111111"}, To: transit.End{Address: "0x9999999999999999999999999999999999999999"},
		Token: "0x036cbd53842c5426634e7929541ec2318f3dcf7e", Amount: big.NewInt(5),
	}
	_, _, err = c.Calldata(step)
	require.ErrorIs(t, err, transit.ErrPullNotToTill)

	step.To.Address = till
	to, data, err := c.Calldata(step)
	require.NoError(t, err)
	require.Equal(t, d.AllowanceModule, to)
	require.Equal(t, common.HexToAddress(till).Bytes(), data[4+2*32+12:4+3*32])
}

// TestRealGateHoldsPausedReserve runs a refill through the service's real signing gate: held while the reserve is paused, sent once it is active.
func TestRealGateHoldsPausedReserve(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	_, err := e.d.Admin.ExecContext(ctx, "update platform_wallet set status = 'paused', paused_reason = 'test' where id = ?", e.reserve.ID)
	require.NoError(t, err)
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(300_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})
	x := e.executor(t, fakeIris{}, signing.NewGate(nil))

	_, _ = x.RunOnce(ctx)
	_, _ = x.RunOnce(ctx)
	require.Zero(t, e.chain.count())

	_, err = e.d.Admin.ExecContext(ctx, "update platform_wallet set status = 'active', paused_reason = null where id = ?", e.reserve.ID)
	require.NoError(t, err)
	got := drive(t, x, e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// TestDepositProcessorQueuesSweepInItsTransaction credits a deposit through the real processor and checks the sweep is queued with it, once.
func TestDepositProcessorQueuesSweepInItsTransaction(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	app := testdb.App(t, e.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x6666666666666666666666666666666666666666", PrivyWalletID: "pw-dep-2"}
	_, err := e.d.Admin.NewInsert().Model(&dep).Returning("*").Exec(ctx)
	require.NoError(t, err)
	now := time.Now()
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xdep2", BlockNumber: 11, BlockHash: "0xblock2", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(7_000_000), FromAddress: "0x9999999999999999999999999999999999999999", ToAddress: dep.Address,
		AppID: &app.AppID, DepositAddressID: &dep.ID, Status: "confirmed", ConfirmedAt: &now,
	}
	_, err = e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)

	processor := deposit.NewProcessor(transit.DepositSweeps{}, zaptest.NewLogger(t))
	for range 2 {
		require.NoError(t, e.d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return processor.OnConfirmed(ctx, tx, ot)
		}))
	}
	var sweeps []model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&sweeps).Where("idempotency_key = ?", transit.SweepKey(ot.ID)).Scan(ctx))
	require.Len(t, sweeps, 1)
	require.Equal(t, e.reserve.ID, *sweeps[0].ToPlatformWalletID)
	require.Equal(t, "7000000", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: "USDC", AppID: &app.AppID}))
	testdb.LedgerBalanced(t, e.d)
}

// TestFailedDepositSweepRetriesAsNextAttempt checks a failed sweep is retried as its next attempt after its wait, never with two live sweeps.
func TestFailedDepositSweepRetriesAsNextAttempt(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	app := testdb.App(t, e.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x6666666666666666666666666666666666666666", PrivyWalletID: "pw-retry"}
	_, err := e.d.Admin.NewInsert().Model(&dep).Returning("*").Exec(ctx)
	require.NoError(t, err)
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xdep-retry", BlockNumber: 12, BlockHash: "0xblock3", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(5_000_000), FromAddress: "0x9999999999999999999999999999999999999999", ToAddress: dep.Address,
		AppID: &app.AppID, DepositAddressID: &dep.ID, Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	_, err = e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)
	sweeper := transit.NewSweeper(e.d.App.DB)
	live := func() int {
		n, err := e.d.Admin.NewSelect().Table("movement").Where("kind = ?", transit.KindDepositSweep).
			Where("status not in ('failed','cancelled')").Count(ctx)
		require.NoError(t, err)
		return int(n)
	}
	concurrently := func(fn func() error) {
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { require.NoError(t, fn()) })
		}
		wg.Wait()
	}

	concurrently(func() error { _, err := transit.QueueSweep(ctx, e.d.App.DB, ot); return err })
	require.Equal(t, 1, live())
	started, err := sweeper.RetryFailed(ctx)
	require.NoError(t, err)
	require.Zero(t, started)

	_, err = e.d.Admin.ExecContext(ctx, "update movement set status = 'failed' where idempotency_key = ?", transit.SweepKey(ot.ID))
	require.NoError(t, err)
	started, err = sweeper.RetryFailed(ctx)
	require.NoError(t, err)
	require.Zero(t, started)
	_, err = e.d.Admin.ExecContext(ctx, "update movement set updated_at = now() - interval '1 minute' where idempotency_key = ?", transit.SweepKey(ot.ID))
	require.NoError(t, err)
	concurrently(func() error { _, err := sweeper.RetryFailed(ctx); return err })
	require.Equal(t, 1, live())
	latest, attempts, err := transit.LatestSweep(ctx, e.d.App.DB, transit.SweepKey(ot.ID))
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Equal(t, transit.SweepKey(ot.ID)+":2", latest.IdempotencyKey)
	require.Equal(t, transit.MovementRequested, latest.Status)
	again, err := transit.QueueSweep(ctx, e.d.App.DB, ot)
	require.NoError(t, err)
	require.Equal(t, latest.ID, again.ID)
}

// TestStillReturnableRefusesClaimed checks the re-check the reserve runs before building a return refuses a claimed transfer.
func TestStillReturnableRefusesClaimed(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xstray-claimed", BlockNumber: 13, BlockHash: "0xblock4", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(1_000_000), FromAddress: "0x7777777777777777777777777777777777777777", ToAddress: *e.reserve.Address,
		PlatformWalletID: &e.reserve.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	_, err := e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)
	check := func() error {
		return e.d.Platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return transit.StillReturnable(ctx, tx, ot.ID)
		})
	}
	require.NoError(t, check())
	_, err = e.d.Admin.ExecContext(ctx, "update onchain_transfer set attribution = 'claimed' where id = ?", ot.ID)
	require.NoError(t, err)
	require.ErrorIs(t, check(), transit.ErrAlreadyClaimed)
}

// TestUnattributedReturnSweepsToReserveFirst queues one sweep and one reserve return from replicas asking together, and posts the return once.
func TestUnattributedReturnSweepsToReserveFirst(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	app := testdb.App(t, e.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x6666666666666666666666666666666666666666", PrivyWalletID: "pw-ret"}
	_, err := e.d.Admin.NewInsert().Model(&dep).Returning("*").Exec(ctx)
	require.NoError(t, err)
	sender := "0x7777777777777777777777777777777777777777"
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xstray", BlockNumber: 10, BlockHash: "0xblock", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(4_000_000), FromAddress: sender, ToAddress: dep.Address,
		AppID: &app.AppID, DepositAddressID: &dep.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	_, err = e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)
	holdKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, AppID: &app.AppID, DepositAddressID: &dep.ID}
	hold, err := ledger.EnsureAccount(ctx, e.d.App, holdKey)
	require.NoError(t, err)
	unattributed, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC", AppID: &app.AppID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.App, ledger.PostRequest{
		Kind: ledger.KindUnattributedReceipt, AppID: &app.AppID, OnchainTransferID: &ot.ID,
		IdempotencyKey: ledger.Key(ledger.KindUnattributedReceipt, ot.ID), Entries: []ledger.Entry{
			{AccountID: hold.ID, Direction: ledger.Debit, Amount: ot.Amount},
			{AccountID: unattributed.ID, Direction: ledger.Credit, Amount: ot.Amount},
		},
	})
	require.NoError(t, err)

	staff := staffledger.NewService(e.d.Platform, e.d.Reconciler.DB, nil, transit.NewReturns(e.d.App.DB))
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: e.staff.ID.String()}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			require.NoError(t, staff.RequestReturn(ctx, actor, e.staff.ID, ot.ID, "wrong address"))
		})
	}
	wg.Wait()
	var ret, sweep model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&ret).Where("idempotency_key = ?", transit.ReturnKey(ot.ID)).Scan(ctx))
	require.NoError(t, e.d.Admin.NewSelect().Model(&sweep).Where("idempotency_key = ?", transit.SweepKey(ot.ID)).Scan(ctx))
	require.Equal(t, e.reserve.ID, *ret.FromPlatformWalletID)
	require.Equal(t, transit.MovementRequested, ret.Status)

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, sweep.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, dep.Address, legs(t, e.d, sweep.ID)[0].SignerAddress)
	require.Equal(t, "0", balance(t, e.d, holdKey))
	reserveKey := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, PlatformWalletID: &e.reserve.ID}
	before := balance(t, e.d, reserveKey)
	require.NoError(t, e.d.Admin.NewSelect().Model(&ret).Where("id = ?", ret.ID).Scan(ctx))
	require.Equal(t, transit.MovementRequested, ret.Status)

	_, err = e.d.Admin.NewUpdate().Table("movement").Set("status = 'completed'").Set("completed_at = now()").Where("id = ?", ret.ID).Exec(ctx)
	require.NoError(t, err)
	for range 2 {
		_, err := staff.PostReturns(ctx)
		require.NoError(t, err)
	}
	require.Equal(t, "0", balance(t, e.d, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC", AppID: &app.AppID}))
	beforeAmount, _ := new(big.Int).SetString(before, 10)
	require.Equal(t, new(big.Int).Sub(beforeAmount, big.NewInt(4_000_000)).String(), balance(t, e.d, reserveKey))
	n, err := e.d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindUnattributedReturn).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	testdb.LedgerBalanced(t, e.d)
}

// TestReturnFromReserveIsQueuedAtOnce queues a return of coins that landed in the reserve itself, with no sweep.
func TestReturnFromReserveIsQueuedAtOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xstray2", BlockNumber: 11, BlockHash: "0xblock", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(1), FromAddress: "0x7777777777777777777777777777777777777777", ToAddress: *e.reserve.Address,
		PlatformWalletID: &e.reserve.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	_, err := e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, transit.NewReturns(e.d.App.DB).RequestReturn(ctx, ot.ID, audit.Actor{Type: audit.ActorPlatformUser, ID: e.staff.ID.String()}, "wrong address"))
	var ret model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&ret).Where("idempotency_key = ?", transit.ReturnKey(ot.ID)).Scan(ctx))
	require.Equal(t, transit.MovementQueued, ret.Status)
	n, err := e.d.Admin.NewSelect().Table("movement").Where("kind <> ?", transit.KindUnattributedReturn).Where("idempotency_key like ?", "%"+ot.ID.String()).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

// switchIris is a fake Iris whose forward state, expiry and mint recipient a test can change while the executor runs.
type switchIris struct {
	fakeIris
	mu         sync.Mutex
	state      cctp.ForwardState
	expiry     int64
	recipient  [32]byte
	reattested int
}

// Messages returns the burn's message as the test has set it up now.
func (f *switchIris) Messages(_ context.Context, _ cctp.Domain, txHash string) ([]cctp.IrisMessage, cctp.AttestationStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	msg := message(f.amount, f.fee)
	copy(msg[148+36:148+68], f.recipient[:])
	big.NewInt(f.expiry).FillBytes(msg[148+196 : 148+228])
	return []cctp.IrisMessage{{
		Message: hexutil.Encode(msg), Attestation: "0x01", Status: cctp.StatusComplete, EventNonce: "7",
		ForwardState: f.state, DestinationMintTxHash: "0xf" + txHash[3:],
	}}, cctp.StatusComplete, nil
}

// Reattest moves the expiry on, as Circle does when it signs the message again.
func (f *switchIris) Reattest(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reattested++
	f.expiry += 1000
	return nil
}

// set changes the forward state Iris reports.
func (f *switchIris) set(state cctp.ForwardState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

// stuckAlerts records the stuck legs the executor reports.
type stuckAlerts struct {
	mu   sync.Mutex
	seen []transit.StuckLeg
}

// StuckLeg records one alert.
func (a *stuckAlerts) StuckLeg(_ context.Context, s transit.StuckLeg) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, s)
	return nil
}

// codes returns the codes of the alerts seen so far.
func (a *stuckAlerts) codes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, s := range a.seen {
		out = append(out, s.Code)
	}
	return out
}

// TestForwardedMintWaitsForCircle keeps a forwarded mint open while Iris says PENDING or an undocumented state,
// alerts staff once it has waited too long, and completes only when Iris reports the forward COMPLETE.
func TestForwardedMintWaitsForCircle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	m := e.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: e.a.USDCBase, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &e.baseTill.ID, ToPlatformWalletID: &e.coreTill.ID,
	})
	iris := &switchIris{fakeIris: fakeIris{amount: 100_000_000, fee: 210_000}, state: cctp.ForwardPending}
	alerts := &stuckAlerts{}
	x, err := transit.New(e.d.App.DB, map[string]transit.Chain{testdb.ChainBase: e.chain}, iris, gateFunc(func() error { return nil }), nil,
		transit.Options{EVMDropAfter: time.Nanosecond, Alerts: alerts})
	require.NoError(t, err)

	got := drive(t, x, e.d, m.ID)
	require.Equal(t, transit.MovementInProgress, got.Status)
	require.Empty(t, alerts.codes())
	ls := legs(t, e.d, m.ID)
	require.Equal(t, transit.LegPending, ls[1].Status)

	iris.set("RETRYING")
	_, err = e.d.Admin.NewUpdate().Table("movement_leg").Set("updated_at = now() - interval '2 hours'").Where("id = ?", ls[1].ID).Exec(ctx)
	require.NoError(t, err)
	got = drive(t, x, e.d, m.ID)
	require.Equal(t, transit.MovementInProgress, got.Status)
	require.Contains(t, alerts.codes(), "cctp_forward_unknown_state")

	iris.set(cctp.ForwardComplete)
	got = drive(t, x, e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	testdb.LedgerBalanced(t, e.d)
}

// fakeSolanaRPC is a Solana node in memory: it hands out a blockhash, keeps every sent transaction, confirms
// each one unless told to fail some, writes a burn's event account with the message, and closes the event account
// on a reclaim.
type fakeSolanaRPC struct {
	mu       sync.Mutex
	addrs    cctp.Addresses
	accounts map[string][]byte
	sent     []*sol.Transaction
	msg      []byte
	failing  int
	blocks   byte
}

// LatestBlockhash returns a new blockhash on every call, as a moving chain does.
func (f *fakeSolanaRPC) LatestBlockhash(context.Context) (solana.Blockhash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks++
	return solana.Blockhash{Hash: sol.Hash{7, f.blocks}.String(), LastValidBlockHeight: 1000}, nil
}

// Send keeps the transaction and applies the CCTP burn or reclaim it carries.
func (f *fakeSolanaRPC) Send(_ context.Context, tx *sol.Transaction) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, tx)
	for _, ix := range tx.Message.Instructions {
		prog := tx.Message.AccountKeys[ix.ProgramIDIndex]
		switch {
		case prog == f.addrs.SolanaTokenMessenger && len(ix.Accounts) > 11:
			event := tx.Message.AccountKeys[ix.Accounts[11]]
			data := append(anchorPrefix("MessageSent"), tx.Message.AccountKeys[0][:]...)
			data = binary.LittleEndian.AppendUint64(data, 1)
			data = binary.LittleEndian.AppendUint32(data, uint32(len(f.msg)))
			f.accounts[event.String()] = append(data, f.msg...)
		case prog == f.addrs.SolanaMessageTransmitter && len(ix.Accounts) == 3:
			delete(f.accounts, tx.Message.AccountKeys[ix.Accounts[2]].String())
		}
	}
	return tx.Signatures[0].String(), nil
}

// Confirm says every transaction landed, after reporting as many as asked as failed on chain.
func (f *fakeSolanaRPC) Confirm(context.Context, string, uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing > 0 {
		f.failing--
		return fmt.Errorf("%w: custom program error", solana.ErrTxFailed)
	}
	return nil
}

// AccountData returns an account's data, or nil when it does not exist.
func (f *fakeSolanaRPC) AccountData(_ context.Context, address string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[address], nil
}

// FeePayerSpent reports a fee of 5000 lamports plus 2,000,000 of rent for every transaction.
func (f *fakeSolanaRPC) FeePayerSpent(context.Context, string) (uint64, error) {
	return 2_005_000, nil
}

// sentCount returns how many transactions were sent.
func (f *fakeSolanaRPC) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// anchorPrefix returns the 8 byte Anchor prefix of an account type.
func anchorPrefix(name string) []byte {
	sum := sha256.Sum256([]byte("account:" + name))
	return append([]byte(nil), sum[:8]...)
}

// keySigner stands in for Privy: it signs as one local key and keeps every other signature already on the transaction.
type keySigner struct {
	key sol.PrivateKey
}

// SignTransaction signs a serialized transaction as the key, refusing any other address.
func (k keySigner) SignTransaction(_ context.Context, address string, unsigned []byte) ([]byte, error) {
	if address != k.key.PublicKey().String() {
		return nil, errors.New("not this signer's address")
	}
	tx, err := sol.TransactionFromBytes(unsigned)
	if err != nil {
		return nil, err
	}
	if _, err := tx.PartialSign(func(pk sol.PublicKey) *sol.PrivateKey {
		if pk.Equals(k.key.PublicKey()) {
			return &k.key
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return tx.MarshalBinary()
}

// solanaEnv adds a Solana till, a fake Solana node and the real Solana adapter to a test database.
type solanaEnv struct {
	env
	till    model.PlatformWallet
	key     sol.PrivateKey
	rpc     *fakeSolanaRPC
	adapter *transit.SolanaChain
	addrs   cctp.Addresses
}

// setupSolana builds the Solana till and adapter on top of setup.
func setupSolana(t *testing.T) solanaEnv {
	t.Helper()
	e := setup(t)
	addrs, ok := cctp.AddressesFor(cctp.Testnet)
	require.True(t, ok)
	key, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	till := platformWallet(t, e.d, model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainSolana, Custody: "privy", PrivyWalletID: ledger.Ptr("pw-sol"),
	}, key.PublicKey().String())
	rpc := &fakeSolanaRPC{addrs: addrs, accounts: map[string][]byte{}}
	adapter := transit.NewSolanaChain(rpc, keySigner{key: key}, transit.SquadsMultisig([]byte(strings.Repeat("s", 32))), addrs, time.Second)
	return solanaEnv{env: e, till: till, key: key, rpc: rpc, adapter: adapter, addrs: addrs}
}

// executor builds an executor with the fake Base chain and the real Solana adapter.
func (s solanaEnv) executor(t *testing.T, iris transit.Attestor) *transit.Executor {
	t.Helper()
	x, err := transit.New(s.d.App.DB, map[string]transit.Chain{testdb.ChainBase: s.chain, testdb.ChainSolana: s.adapter}, iris,
		gateFunc(func() error { return nil }), nil, transit.Options{EVMDropAfter: time.Nanosecond})
	require.NoError(t, err)
	return x
}

// TestSolanaBurnAndReclaim burns from the Solana till with a co-signed event account, reads the message back from
// it, mints on Base, and once Circle's window has passed reclaims the event account exactly once across replicas.
func TestSolanaBurnAndReclaim(t *testing.T) {
	s := setupSolana(t)
	ctx := context.Background()
	s.seed(t, s.till, s.a.USDCSolana, 500_000_000)
	s.rpc.msg = message(100_000_000, 10_000)
	m := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCSolana, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &s.till.ID, ToPlatformWalletID: &s.baseTill.ID,
	})
	x := s.executor(t, fakeIris{amount: 100_000_000, fee: 10_000})

	got := drive(t, x, s.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, s.d, m.ID)
	burn := ls[0]
	require.Equal(t, testdb.ChainSolana, burn.ChainID)
	require.NotNil(t, burn.SolanaEventAccount)
	require.Equal(t, crypto.Keccak256Hash(s.rpc.msg).Hex(), *burn.CCTPMessageHash)
	require.Equal(t, "2005000", burn.FeeAmount.String(), "fee and the event account's rent, from the transaction's balances")
	require.Equal(t, s.a.SOLSolana, *burn.FeeAssetID)
	sent := s.rpc.sent[0]
	require.Len(t, sent.Signatures, 2)
	require.Contains(t, sent.Message.AccountKeys, sol.MustPublicKeyFromBase58(*burn.SolanaEventAccount))
	require.NoError(t, sent.VerifySignatures())
	require.Equal(t, "99990000", balance(t, s.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &s.a.USDCBase, PlatformWalletID: &s.baseTill.ID}))

	n, err := x.ReclaimEventAccounts(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	_, err = s.d.Admin.NewUpdate().Table("movement_leg").Set("confirmed_at = now() - interval '6 days'").Where("id = ?", burn.ID).Exec(ctx)
	require.NoError(t, err)
	before := s.rpc.sentCount()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			_, err := x.ReclaimEventAccounts(ctx)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	require.Equal(t, before+1, s.rpc.sentCount())
	_, err = x.ReclaimEventAccounts(ctx)
	require.NoError(t, err)
	burn = legs(t, s.d, m.ID)[0]
	require.NotNil(t, burn.SolanaEventReclaimTx)
	require.NotNil(t, burn.SolanaEventReclaimedAt)
	require.Equal(t, before+1, s.rpc.sentCount())
	testdb.LedgerBalanced(t, s.d)
}

// TestMintIntoSolana burns on Base and mints into the Solana till's USDC account with Circle's fee recipient read
// from chain, refusing a message that would mint anywhere else.
func TestMintIntoSolana(t *testing.T) {
	s := setupSolana(t)
	s.seed(t, s.baseTill, s.a.USDCBase, 500_000_000)
	messenger, _, err := sol.FindProgramAddress([][]byte{[]byte("token_messenger")}, s.addrs.SolanaTokenMessenger)
	require.NoError(t, err)
	feeOwner, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	data := append(anchorPrefix("TokenMessenger"), make([]byte, 32*3+4+1)...)
	s.rpc.accounts[messenger.String()] = append(data, feeOwner.PublicKey().Bytes()...)
	ata, _, err := sol.FindAssociatedTokenAddress(s.key.PublicKey(), s.addrs.SolanaUSDC)
	require.NoError(t, err)

	wrong := &switchIris{fakeIris: fakeIris{amount: 50_000_000, fee: 5_000}}
	m := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCBase, Amount: model.NewAmount(50_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &s.baseTill.ID, ToPlatformWalletID: &s.till.ID,
	})
	got := drive(t, s.executor(t, wrong), s.d, m.ID)
	require.Equal(t, transit.MovementInProgress, got.Status)
	require.Zero(t, s.rpc.sentCount())

	waitPasses(t, s.d)
	right := &switchIris{fakeIris: fakeIris{amount: 50_000_000, fee: 5_000}, recipient: cctp.SolanaAddressToBytes32(ata)}
	got = drive(t, s.executor(t, right), s.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, s.rpc.sentCount())
	require.NoError(t, s.rpc.sent[0].VerifySignatures())
	require.Contains(t, s.rpc.sent[0].Message.AccountKeys, ata)
	require.Equal(t, "49995000", balance(t, s.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &s.a.USDCSolana, PlatformWalletID: &s.till.ID}))
	testdb.LedgerBalanced(t, s.d)
}

// TestExpiredFastMintIsReattested fails the first fast mint on chain, asks Circle to attest again, waits for the
// new attestation instead of reusing the expired one, and mints with it on a second attempt.
func TestExpiredFastMintIsReattested(t *testing.T) {
	s := setupSolana(t)
	s.seed(t, s.till, s.a.USDCSolana, 500_000_000)
	s.rpc.msg = message(100_000_000, 10_000)
	iris := &switchIris{fakeIris: fakeIris{amount: 100_000_000, fee: 10_000}, expiry: 500}
	s.chain.outcomes = []transit.Outcome{{State: transit.StateFailed, Reason: "message expired"}}
	m := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCSolana, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPFast, FromPlatformWalletID: &s.till.ID, ToPlatformWalletID: &s.baseTill.ID,
	})

	got := drive(t, s.executor(t, iris), s.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, iris.reattested)
	ls := legs(t, s.d, m.ID)
	require.Len(t, ls, 3)
	require.Equal(t, transit.LegDropped, ls[1].Status)
	require.Equal(t, transit.LegConfirmed, ls[2].Status)
	require.NotEqual(t, *ls[1].CCTPMessageHash, *ls[2].CCTPMessageHash)
	testdb.LedgerBalanced(t, s.d)
}

// fakeHyperCore records the withdrawals it is asked to sign and submit, and can refuse them.
type fakeHyperCore struct {
	mu       sync.Mutex
	requests []hyperliquid.SendToEvmRequest
	submits  int
	refuse   bool
}

// SendToEvmWithData records the request and returns an empty action.
func (f *fakeHyperCore) SendToEvmWithData(r hyperliquid.SendToEvmRequest) (hyperliquid.Action, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	return hyperliquid.Action{Signer: r.From, Nonce: r.Nonce}, nil
}

// Sign returns a fixed signature.
func (f *fakeHyperCore) Sign(context.Context, hyperliquid.Action) (hyperliquid.Signature, error) {
	return hyperliquid.Signature{R: "0x01", S: "0x02", V: 27}, nil
}

// Submit counts the submission, or refuses it outright when told to.
func (f *fakeHyperCore) Submit(context.Context, hyperliquid.Action, hyperliquid.Signature) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits++
	if f.refuse {
		return fmt.Errorf("%w: insufficient balance", venue.ErrRejected)
	}
	return nil
}

// submitted returns how many withdrawals were submitted.
func (f *fakeHyperCore) submitted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submits
}

// fakeHyperEVM is a HyperEVM with a block a second up to now at the head and the logs it was given.
type fakeHyperEVM struct {
	mu   sync.Mutex
	head uint64
	logs []types.Log
}

// Head returns the head block, timed now.
func (f *fakeHyperEVM) Head(context.Context) (evm.BlockRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return evm.BlockRef{Number: f.head, Time: uint64(time.Now().Unix())}, nil
}

// BlockAt returns block n, one second per block back from now.
func (f *fakeHyperEVM) BlockAt(_ context.Context, n uint64) (evm.BlockRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return evm.BlockRef{Number: n, Time: uint64(time.Now().Unix()) - (f.head - n)}, nil
}

// FilterLogs returns the stored logs inside the queried blocks.
func (f *fakeHyperEVM) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []types.Log
	for _, l := range f.logs {
		if l.BlockNumber >= q.FromBlock.Uint64() && l.BlockNumber <= q.ToBlock.Uint64() {
			out = append(out, l)
		}
	}
	return out, nil
}

// burn adds the MessageSent of a HyperCore withdrawal burn to block head-3 and returns its transaction hash.
func (f *fakeHyperEVM) burn(t *testing.T, addrs cctp.Addresses, to common.Address, amount int64, tag byte) common.Hash {
	t.Helper()
	b := make([]byte, 148+228)
	binary.BigEndian.PutUint32(b[0:4], 1)
	binary.BigEndian.PutUint32(b[4:8], uint32(cctp.DomainHyperEVM))
	binary.BigEndian.PutUint32(b[8:12], uint32(cctp.DomainBase))
	b[43] = tag
	body := b[148:]
	copy(body[16:36], addrs.HyperEVMUSDC.Bytes())
	copy(body[48:68], to.Bytes())
	big.NewInt(amount).FillBytes(body[68:100])
	copy(body[112:132], addrs.CoreDepositWallet.Bytes())
	data, err := abi.Arguments{{Type: mustABIType(t, "bytes")}}.Pack(b)
	require.NoError(t, err)
	tx := common.BytesToHash(append(make([]byte, 31), tag))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, types.Log{
		Address: addrs.MessageTransmitterV2, Topics: []common.Hash{crypto.Keccak256Hash([]byte("MessageSent(bytes)"))},
		Data: data, TxHash: tx, BlockNumber: f.head - 3,
	})
	return tx
}

// mustABIType parses an ABI type name.
func mustABIType(t *testing.T, name string) abi.Type {
	t.Helper()
	typ, err := abi.NewType(name, "", nil)
	require.NoError(t, err)
	return typ
}

// withdrawEnv is the test database with a HyperCore withdrawal adapter over fakes.
type withdrawEnv struct {
	env
	hl    *fakeHyperCore
	evm   *fakeHyperEVM
	addrs cctp.Addresses
}

// setupWithdraw builds the database, seeds the HyperCore till and wires the fakes.
func setupWithdraw(t *testing.T) withdrawEnv {
	t.Helper()
	e := setup(t)
	e.seed(t, e.coreTill, e.a.USDCHyperCore, 500_000_000)
	addrs, ok := cctp.AddressesFor(cctp.Testnet)
	require.True(t, ok)
	return withdrawEnv{env: e, hl: &fakeHyperCore{}, evm: &fakeHyperEVM{head: 50_000}, addrs: addrs}
}

// executor builds an executor whose HyperCore chain is the withdrawal adapter over the fakes.
func (w withdrawEnv) executor(t *testing.T) *transit.Executor {
	t.Helper()
	chains := map[string]transit.Chain{
		testdb.ChainBase: w.chain, testdb.ChainHyperCore: transit.NewHyperCoreChain(w.hl, w.evm, w.addrs),
	}
	x, err := transit.New(w.d.App.DB, chains, fakeIris{amount: 100_000_000, fee: 200_000}, gateFunc(func() error { return nil }), nil,
		transit.Options{EVMDropAfter: time.Nanosecond})
	require.NoError(t, err)
	return x
}

// withdrawal queues a HyperCore till to Base till rebalance of amount.
func (w withdrawEnv) withdrawal(t *testing.T, amount int64) model.Movement {
	t.Helper()
	return w.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: w.a.USDCHyperCore, Amount: model.NewAmount(amount),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &w.coreTill.ID, ToPlatformWalletID: &w.baseTill.ID,
	})
}

// driveReplicas runs several executors at once until the movement closes or a step budget runs out.
func driveReplicas(t *testing.T, xs []*transit.Executor, d testdb.DB, id uuid.UUID) model.Movement {
	t.Helper()
	ctx := context.Background()
	var m model.Movement
	for range 30 {
		var wg sync.WaitGroup
		for _, x := range xs {
			wg.Go(func() {
				_, err := x.RunOnce(ctx)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		require.NoError(t, d.Admin.NewSelect().Model(&m).Where("id = ?", id).Scan(ctx))
		if m.Status == transit.MovementCompleted || m.Status == transit.MovementFailed {
			return m
		}
	}
	return m
}

// TestHyperCoreWithdrawalFindsBurnAndForwards withdraws from the HyperCore till to the Base till from racing
// replicas: one signed sendToEvmWithData, the HyperEVM burn found and claimed, the forwarded mint followed through Iris.
func TestHyperCoreWithdrawalFindsBurnAndForwards(t *testing.T) {
	w := setupWithdraw(t)
	tx := w.evm.burn(t, w.addrs, common.HexToAddress(*w.baseTill.Address), 100_000_000, 1)
	m := w.withdrawal(t, 100_000_000)
	got := driveReplicas(t, []*transit.Executor{w.executor(t), w.executor(t), w.executor(t), w.executor(t)}, w.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, w.hl.submitted())
	require.Zero(t, w.chain.count(), "Circle forwards the mint; nothing is signed on Base")
	req := w.hl.requests[0]
	require.Equal(t, uint32(cctp.DomainBase), req.DestinationDomain)
	require.Equal(t, *w.baseTill.Address, req.Recipient)
	require.Equal(t, hyperliquid.EncodingHex, req.Encoding)
	require.Equal(t, "100", req.Amount)
	require.Empty(t, req.HookData, "empty hook data asks Circle to forward")

	ls := legs(t, w.d, m.ID)
	require.Len(t, ls, 2)
	require.Equal(t, transit.ActionHyperCoreWithdraw, ls[0].Action)
	require.Equal(t, strings.ToLower(tx.Hex()), *ls[0].TxHash)
	require.NotNil(t, ls[0].CCTPMessageHash)
	require.Equal(t, transit.ActionCCTPMint, ls[1].Action)
	require.Equal(t, testdb.ChainBase, ls[1].ChainID)
	require.Equal(t, transit.LegConfirmed, ls[1].Status)
	require.Equal(t, "400000000", balance(t, w.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &w.a.USDCHyperCore, PlatformWalletID: &w.coreTill.ID}))
	require.Equal(t, "99800000", balance(t, w.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &w.a.USDCBase, PlatformWalletID: &w.baseTill.ID}))
	require.Equal(t, "200000", balance(t, w.d, ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: "USDC"}))
	testdb.LedgerBalanced(t, w.d)
}

// TestHyperCoreBurnIsClaimedOnce lets two equal withdrawals share no burn: the first burn confirms one of them and
// the other waits until its own burn shows up.
func TestHyperCoreBurnIsClaimedOnce(t *testing.T) {
	w := setupWithdraw(t)
	to := common.HexToAddress(*w.baseTill.Address)
	w.evm.burn(t, w.addrs, to, 100_000_000, 1)
	first, second := w.withdrawal(t, 100_000_000), w.withdrawal(t, 100_000_000)
	xs := []*transit.Executor{w.executor(t), w.executor(t), w.executor(t)}
	ctx := context.Background()
	for range 10 {
		var wg sync.WaitGroup
		for _, x := range xs {
			wg.Go(func() {
				_, err := x.RunOnce(ctx)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	}
	var done int
	for _, id := range []uuid.UUID{first.ID, second.ID} {
		ls := legs(t, w.d, id)
		if ls[0].Status == transit.LegConfirmed {
			done++
		}
	}
	require.Equal(t, 1, done, "one burn confirms one withdrawal")

	w.evm.burn(t, w.addrs, to, 100_000_000, 2)
	require.Equal(t, transit.MovementCompleted, driveReplicas(t, xs, w.d, first.ID).Status)
	require.Equal(t, transit.MovementCompleted, driveReplicas(t, xs, w.d, second.ID).Status)
	a, b := legs(t, w.d, first.ID)[0], legs(t, w.d, second.ID)[0]
	require.NotEqual(t, *a.CCTPMessageHash, *b.CCTPMessageHash)
	require.Equal(t, 2, w.hl.submitted())
	testdb.LedgerBalanced(t, w.d)
}

// TestHyperCoreWithdrawalBelowForwardFeeIsRefused fails a withdrawal not above Circle's forwarding fee before anything is signed.
func TestHyperCoreWithdrawalBelowForwardFeeIsRefused(t *testing.T) {
	w := setupWithdraw(t)
	m := w.withdrawal(t, 200_020)
	got := drive(t, w.executor(t), w.d, m.ID)
	require.Equal(t, transit.MovementFailed, got.Status)
	require.Equal(t, "below_forwarding_fee", *got.FailureCode)
	require.Zero(t, w.hl.submitted())
	require.Empty(t, w.hl.requests)
	ls := legs(t, w.d, m.ID)
	require.Len(t, ls, 1)
	require.Equal(t, transit.LegFailed, ls[0].Status)
	testdb.LedgerBalanced(t, w.d)
}

// TestHyperCoreWithdrawalRefusedByVenueFails fails a withdrawal Hyperliquid refuses outright, without booking anything.
func TestHyperCoreWithdrawalRefusedByVenueFails(t *testing.T) {
	w := setupWithdraw(t)
	w.hl.refuse = true
	m := w.withdrawal(t, 100_000_000)
	got := drive(t, w.executor(t), w.d, m.ID)
	require.Equal(t, transit.MovementFailed, got.Status)
	require.Equal(t, 1, w.hl.submitted())
	require.Equal(t, "500000000", balance(t, w.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &w.a.USDCHyperCore, PlatformWalletID: &w.coreTill.ID}))
	testdb.LedgerBalanced(t, w.d)
}

// TestRetryFailedReturn retries a failed return only once it and its proposal are closed, from replicas asking
// together, and finds the same attempt when asked again.
func TestRetryFailedReturn(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: "0xstray3", BlockNumber: 12, BlockHash: "0xblock", AssetID: &e.a.USDCBase,
		Amount: model.NewAmount(2_000_000), FromAddress: "0x7777777777777777777777777777777777777777", ToAddress: *e.reserve.Address,
		PlatformWalletID: &e.reserve.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	_, err := e.d.Admin.NewInsert().Model(&ot).Returning("*").Exec(ctx)
	require.NoError(t, err)
	hold, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.a.USDCBase, PlatformWalletID: &e.reserve.ID})
	require.NoError(t, err)
	unattributed, err := ledger.EnsureAccount(ctx, e.d.App, ledger.AccountKey{Kind: ledger.AccountUnattributed, Unit: "USDC"})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, e.d.App, ledger.PostRequest{
		Kind: ledger.KindUnattributedReceipt, OnchainTransferID: &ot.ID,
		IdempotencyKey: ledger.Key(ledger.KindUnattributedReceipt, ot.ID), Entries: []ledger.Entry{
			{AccountID: hold.ID, Direction: ledger.Debit, Amount: ot.Amount},
			{AccountID: unattributed.ID, Direction: ledger.Credit, Amount: ot.Amount},
		},
	})
	require.NoError(t, err)
	staff := staffledger.NewService(e.d.Platform, e.d.Reconciler.DB, nil, transit.NewReturns(e.d.App.DB))
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: e.staff.ID.String()}

	_, _, err = staff.RetryReturn(ctx, actor, ot.ID, 2, "retry")
	require.ErrorIs(t, err, transit.ErrNoReturnToRetry)
	require.NoError(t, staff.RequestReturn(ctx, actor, e.staff.ID, ot.ID, "wrong address"))
	var first model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&first).Where("idempotency_key = ?", transit.ReturnKey(ot.ID)).Scan(ctx))
	_, _, err = staff.RetryReturn(ctx, actor, ot.ID, 2, "retry")
	require.ErrorIs(t, err, transit.ErrReturnInFlight)

	_, err = e.d.Admin.NewUpdate().Table("movement").Set("status = 'failed'").Where("id = ?", first.ID).Exec(ctx)
	require.NoError(t, err)
	proposal := model.ReserveProposal{MovementID: first.ID, PlatformWalletID: e.reserve.ID, ChainID: testdb.ChainBase, Status: "pending"}
	_, err = e.d.Admin.NewInsert().Model(&proposal).Returning("*").Exec(ctx)
	require.NoError(t, err)
	_, _, err = staff.RetryReturn(ctx, actor, ot.ID, 2, "retry")
	require.ErrorIs(t, err, transit.ErrReturnInFlight)
	_, err = e.d.Admin.NewUpdate().Table("reserve_proposal").Set("status = 'void'").Where("id = ?", proposal.ID).Exec(ctx)
	require.NoError(t, err)
	_, _, err = staff.RetryReturn(ctx, actor, ot.ID, 3, "retry")
	require.ErrorIs(t, err, transit.ErrAttemptOutOfOrder)

	var made atomic.Int32
	ids := make([]uuid.UUID, 4)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			mv, created, err := staff.RetryReturn(ctx, actor, ot.ID, 2, "retry")
			require.NoError(t, err)
			if created {
				made.Add(1)
			}
			ids[i] = mv.ID
		})
	}
	wg.Wait()
	require.Equal(t, int32(1), made.Load())
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	var second model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&second).Where("id = ?", ids[0]).Scan(ctx))
	require.Equal(t, transit.ReturnAttemptKey(ot.ID, 2), second.IdempotencyKey)
	require.Equal(t, transit.MovementQueued, second.Status)
	n, err := e.d.Admin.NewSelect().Table("audit_event").Where("action = 'ledger.unattributed_return_retried'").Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, _, err = staff.RetryReturn(ctx, actor, ot.ID, 3, "retry")
	require.ErrorIs(t, err, transit.ErrReturnInFlight)
}

// flakyIris fails its first fee quotes, as Iris does when it answers 5xx, then quotes as fakeIris.
type flakyIris struct {
	fakeIris
	fails atomic.Int32
}

// Fees fails while failures remain, then quotes.
func (f *flakyIris) Fees(ctx context.Context, q cctp.FeeQuery) ([]cctp.RouteFee, error) {
	if f.fails.Add(-1) >= 0 {
		return nil, errors.New("iris: 503")
	}
	return f.fakeIris.Fees(ctx, q)
}

// TestClaimedLegIsGatedAgainAfterAFailedStep claims a burn, fails its fee quote, pauses signing, and checks the
// leg went back to pending and is never signed while the gate refuses, then signs once it allows again.
func TestClaimedLegIsGatedAgainAfterAFailedStep(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	m := e.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: e.a.USDCBase, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &e.baseTill.ID, ToPlatformWalletID: &e.coreTill.ID,
	})
	var paused atomic.Bool
	gate := gateFunc(func() error {
		if paused.Load() {
			return errors.New("app signing paused")
		}
		return nil
	})
	iris := &flakyIris{fakeIris: fakeIris{amount: 100_000_000, fee: 210_000}}
	iris.fails.Store(1)
	x := e.executor(t, iris, gate)

	_, err := x.RunOnce(ctx)
	require.NoError(t, err)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 1)
	require.Equal(t, transit.LegPending, ls[0].Status, "a claimed leg whose step failed goes back to pending")
	require.Contains(t, *ls[0].Error, "503")

	paused.Store(true)
	waitPasses(t, e.d)
	for range 3 {
		_, err := x.RunOnce(ctx)
		require.NoError(t, err)
	}
	require.Zero(t, e.chain.count(), "nothing is signed while the gate refuses")
	require.Contains(t, *legs(t, e.d, m.ID)[0].Error, "app signing paused")

	paused.Store(false)
	got := drive(t, x, e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	require.Equal(t, 1, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// TestUnsignableLegFillsItsNonceAndFails keeps failing to sign a refill until the executor gives up: it fills the
// leg's nonce through the signer, fails the leg and the movement, and tells staff, once.
func TestUnsignableLegFillsItsNonceAndFails(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	e.chain.prepareErr = errors.New("privy: policy denied")
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})
	alerts := &stuckAlerts{}
	x, err := transit.New(e.d.App.DB, map[string]transit.Chain{testdb.ChainBase: e.chain}, fakeIris{}, gateFunc(func() error { return nil }), nil,
		transit.Options{EVMDropAfter: time.Nanosecond, PrepareTries: 3, PrepareGiveUpAfter: time.Nanosecond, Alerts: alerts})
	require.NoError(t, err)

	for range 6 {
		_, err := x.RunOnce(ctx)
		require.NoError(t, err)
		waitPasses(t, e.d)
	}
	var got model.Movement
	require.NoError(t, e.d.Admin.NewSelect().Model(&got).Where("id = ?", m.ID).Scan(ctx))
	require.Equal(t, transit.MovementFailed, got.Status)
	require.Equal(t, "leg_failed:prepare", *got.FailureCode)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 1)
	require.Equal(t, transit.LegFailed, ls[0].Status)
	require.Contains(t, *ls[0].Error, "nonce filled by 0xfill")
	require.Equal(t, []int64{*ls[0].Nonce}, e.chain.filled)
	require.Equal(t, []string{"leg_unsignable"}, alerts.codes())
	require.Zero(t, e.chain.count())
	testdb.LedgerBalanced(t, e.d)
}

// TestReplacedTransactionSettlesOnTheAttemptThatLanded drops a refill whose node forgot it, retries at the same
// nonce, and when the first transaction is the one that landed, confirms that attempt and books the refill once.
func TestReplacedTransactionSettlesOnTheAttemptThatLanded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	e.chain.outcomes = []transit.Outcome{{State: transit.StateGone, NonceFree: true, Reason: "unknown"}}
	e.chain.landEarlier = true
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, e.d, m.ID)
	require.Len(t, ls, 2)
	require.Equal(t, transit.LegConfirmed, ls[0].Status)
	require.Equal(t, "replaced", ls[1].Status)
	require.Equal(t, "21000", ls[0].FeeAmount.String())
	n, err := e.d.Admin.NewSelect().Table("ledger_transaction").Where("kind = ?", ledger.KindReserveRefill).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	testdb.LedgerBalanced(t, e.d)
}

// TestRevertedLegKeepsItsGas fails a refill on chain and checks the failed leg still records the gas it paid.
func TestRevertedLegKeepsItsGas(t *testing.T) {
	e := setup(t)
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	insertLimit(t, e)
	e.chain.outcomes = []transit.Outcome{{State: transit.StateFailed, Reason: "transaction reverted", FeeAmount: big.NewInt(30_000)}}
	m := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})

	got := drive(t, e.executor(t, fakeIris{}, nil), e.d, m.ID)
	require.Equal(t, transit.MovementFailed, got.Status)
	ls := legs(t, e.d, m.ID)
	require.Equal(t, transit.LegFailed, ls[0].Status)
	require.Equal(t, "30000", ls[0].FeeAmount.String())
	require.Equal(t, e.a.ETHBase, *ls[0].FeeAssetID)
}

// pendingIris quotes fees but never attests a burn.
type pendingIris struct {
	fakeIris
}

// Messages reports the burn as not attested yet.
func (pendingIris) Messages(context.Context, cctp.Domain, string) ([]cctp.IrisMessage, cctp.AttestationStatus, error) {
	return nil, cctp.StatusPendingConfirmations, nil
}

// TestWaitingMovementDoesNotStarveNewerOnes runs one movement per round: an older CCTP transfer that waits on Circle
// forever must not stop a newer refill from completing.
func TestWaitingMovementDoesNotStarveNewerOnes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(t, e.reserve, e.a.USDCBase, 1_000_000_000)
	e.seed(t, e.baseTill, e.a.USDCBase, 500_000_000)
	insertLimit(t, e)
	e.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: e.a.USDCBase, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &e.baseTill.ID, ToPlatformWalletID: &e.coreTill.ID,
	})
	refill := e.movement(t, model.Movement{
		Kind: transit.KindReserveToTill, AssetID: e.a.USDCBase, Amount: model.NewAmount(1_000_000),
		Route: transit.RouteSameChain, FromPlatformWalletID: &e.reserve.ID, ToPlatformWalletID: &e.baseTill.ID,
	})
	x, err := transit.New(e.d.App.DB, map[string]transit.Chain{testdb.ChainBase: e.chain}, pendingIris{}, gateFunc(func() error { return nil }), nil,
		transit.Options{EVMDropAfter: time.Nanosecond, BatchSize: 1})
	require.NoError(t, err)

	got := drive(t, x, e.d, refill.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	_ = ctx
}

// TestBurnsNameTheirMinter checks a plain burn names the receiving wallet as the only caller allowed to mint it:
// the Solana till's own key for a mint into Solana, the Base till's address for a mint into Base.
func TestBurnsNameTheirMinter(t *testing.T) {
	s := setupSolana(t)
	s.seed(t, s.baseTill, s.a.USDCBase, 500_000_000)
	s.seed(t, s.till, s.a.USDCSolana, 500_000_000)
	s.rpc.msg = message(100_000_000, 10_000)
	toSolana := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCBase, Amount: model.NewAmount(50_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &s.baseTill.ID, ToPlatformWalletID: &s.till.ID,
	})
	toBase := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCSolana, Amount: model.NewAmount(100_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &s.till.ID, ToPlatformWalletID: &s.baseTill.ID,
	})
	x := s.executor(t, pendingIris{fakeIris{}})
	ctx := context.Background()
	for range 4 {
		_, err := x.RunOnce(ctx)
		require.NoError(t, err)
	}
	require.NotEmpty(t, legs(t, s.d, toSolana.ID))
	burns := s.chain.burns()
	require.Len(t, burns, 1)
	require.Equal(t, cctp.SolanaAddressToBytes32(s.key.PublicKey()), burns[0].DestinationCaller)
	require.NotEqual(t, burns[0].MintRecipient, burns[0].DestinationCaller, "on Solana the recipient is the till's USDC account")

	require.NotEmpty(t, legs(t, s.d, toBase.ID))
	var data []byte
	for _, ix := range s.rpc.sent[0].Message.Instructions {
		if s.rpc.sent[0].Message.AccountKeys[ix.ProgramIDIndex] == s.addrs.SolanaTokenMessenger {
			data = ix.Data
		}
	}
	require.GreaterOrEqual(t, len(data), 84)
	caller := cctp.AddressToBytes32(common.HexToAddress(*s.baseTill.Address))
	require.Equal(t, caller[:], []byte(data[52:84]))
}

// solanaMint sets up a mint from the Base till into the Solana till with Circle's fee recipient on chain and returns
// the movement and an Iris that attests it to the till's USDC account.
func solanaMint(t *testing.T, s solanaEnv) (model.Movement, *switchIris) {
	t.Helper()
	s.seed(t, s.baseTill, s.a.USDCBase, 500_000_000)
	messenger, _, err := sol.FindProgramAddress([][]byte{[]byte("token_messenger")}, s.addrs.SolanaTokenMessenger)
	require.NoError(t, err)
	feeOwner, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	data := append(anchorPrefix("TokenMessenger"), make([]byte, 32*3+4+1)...)
	s.rpc.accounts[messenger.String()] = append(data, feeOwner.PublicKey().Bytes()...)
	ata, _, err := sol.FindAssociatedTokenAddress(s.key.PublicKey(), s.addrs.SolanaUSDC)
	require.NoError(t, err)
	m := s.movement(t, model.Movement{
		Kind: transit.KindTillRebalance, AssetID: s.a.USDCBase, Amount: model.NewAmount(50_000_000),
		Route: transit.RouteCCTPStandard, FromPlatformWalletID: &s.baseTill.ID, ToPlatformWalletID: &s.till.ID,
	})
	return m, &switchIris{fakeIris: fakeIris{amount: 50_000_000, fee: 5_000}, recipient: cctp.SolanaAddressToBytes32(ata)}
}

// TestRevertedMintAlreadyReceivedSettles reverts our mint into Solana while the message's used-nonce account exists,
// as when someone else minted it first, and settles the movement as received with the gas our attempt paid.
func TestRevertedMintAlreadyReceivedSettles(t *testing.T) {
	s := setupSolana(t)
	m, iris := solanaMint(t, s)
	used, _, err := sol.FindProgramAddress([][]byte{[]byte("used_nonce"), make([]byte, 32)}, s.addrs.SolanaMessageTransmitter)
	require.NoError(t, err)
	s.rpc.accounts[used.String()] = []byte{1}
	s.rpc.failing = 1

	got := drive(t, s.executor(t, iris), s.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, s.d, m.ID)
	require.Len(t, ls, 2)
	require.Equal(t, transit.LegConfirmed, ls[1].Status)
	require.Equal(t, "2005000", ls[1].FeeAmount.String())
	require.Equal(t, "49995000", balance(t, s.d, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &s.a.USDCSolana, PlatformWalletID: &s.till.ID}))
	testdb.LedgerBalanced(t, s.d)
}

// TestRevertedMintRetries reverts our mint into Solana with the message not received and mints it on a new
// attempt, keeping the gas the reverted attempt paid.
func TestRevertedMintRetries(t *testing.T) {
	s := setupSolana(t)
	m, iris := solanaMint(t, s)
	s.rpc.failing = 1

	got := drive(t, s.executor(t, iris), s.d, m.ID)
	require.Equal(t, transit.MovementCompleted, got.Status)
	ls := legs(t, s.d, m.ID)
	require.Len(t, ls, 3)
	require.Equal(t, transit.LegDropped, ls[1].Status)
	require.Equal(t, "2005000", ls[1].FeeAmount.String())
	require.Equal(t, transit.LegConfirmed, ls[2].Status)
	require.Equal(t, 2, s.rpc.sentCount())
	testdb.LedgerBalanced(t, s.d)
}

// fakeEVMRPC is an EVM node in memory with receipts by hash, an L1 data fee per hash, a pending nonce and a
// usedNonces answer.
type fakeEVMRPC struct {
	head     uint64
	pending  uint64
	receipts map[common.Hash]*types.Receipt
	l1       map[common.Hash]*big.Int
	used     bool
	sent     [][]byte
}

// Head returns the fixed head.
func (f *fakeEVMRPC) Head(context.Context) (evm.BlockRef, error) {
	return evm.BlockRef{Number: f.head}, nil
}

// PendingNonce returns the fixed pending nonce.
func (f *fakeEVMRPC) PendingNonce(context.Context, common.Address) (uint64, error) {
	return f.pending, nil
}

// SuggestFees returns fixed fees.
func (f *fakeEVMRPC) SuggestFees(context.Context) (evm.FeeQuote, error) {
	return evm.FeeQuote{TipCap: big.NewInt(1), FeeCap: big.NewInt(10)}, nil
}

// EstimateGas returns a plain transfer's gas.
func (f *fakeEVMRPC) EstimateGas(context.Context, common.Address, common.Address, *big.Int, []byte) (uint64, error) {
	return 21_000, nil
}

// SendRawTransaction keeps the raw transaction.
func (f *fakeEVMRPC) SendRawTransaction(_ context.Context, raw []byte) (common.Hash, error) {
	f.sent = append(f.sent, raw)
	return common.Hash{}, nil
}

// Receipt returns the receipt stored for a hash, or not found.
func (f *fakeEVMRPC) Receipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	r, ok := f.receipts[hash]
	if !ok {
		return nil, evm.ErrNotFound
	}
	return r, nil
}

// L1Fee returns the L1 data fee stored for a hash, or none.
func (f *fakeEVMRPC) L1Fee(_ context.Context, hash common.Hash) (*big.Int, error) {
	return f.l1[hash], nil
}

// Call answers usedNonces with one when the message was received.
func (f *fakeEVMRPC) Call(context.Context, common.Address, []byte, *big.Int) ([]byte, error) {
	out := make([]byte, 32)
	if f.used {
		out[31] = 1
	}
	return out, nil
}

// keyEVMSigner signs EVM transactions with a local key.
type keyEVMSigner struct {
	key *ecdsa.PrivateKey
}

// SignTransaction signs the transaction for its chain and returns it encoded.
func (k keyEVMSigner) SignTransaction(_ context.Context, _ common.Address, tx *types.Transaction) ([]byte, error) {
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), k.key)
	if err != nil {
		return nil, err
	}
	return signed.MarshalBinary()
}

// TestEVMChainSettlesReplacedAndChargesL1Fee checks the EVM adapter: a hash the node forgot while its nonce is used
// settles on the earlier attempt that landed, gas includes Base's L1 data fee, a received message is reported, and
// a nonce is filled with a signed zero-value self-transfer only while it is still free.
func TestEVMChainSettlesReplacedAndChargesL1Fee(t *testing.T) {
	ctx := context.Background()
	addrs, _ := cctp.AddressesFor(cctp.Testnet)
	d, err := safe.DeploymentFor(big.NewInt(84532))
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signer := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	landed := common.HexToHash("0x01")
	rpc := &fakeEVMRPC{
		head: 100, pending: 8,
		receipts: map[common.Hash]*types.Receipt{landed: {
			Status: types.ReceiptStatusSuccessful, GasUsed: 50_000, EffectiveGasPrice: big.NewInt(2), BlockNumber: big.NewInt(90), TxHash: landed,
		}},
		l1: map[common.Hash]*big.Int{landed: big.NewInt(7_000)},
	}
	c := transit.NewEVMChain(rpc, keyEVMSigner{key: key}, big.NewInt(84532), d, addrs)
	step := transit.Step{
		Leg:     model.MovementLeg{Action: transit.ActionTransfer, SignerAddress: signer, Nonce: ledger.Ptr(int64(7)), TxHash: ledger.Ptr("0x02")},
		Earlier: []string{landed.Hex()}, Confirmations: 1,
	}
	out, err := c.Check(ctx, step)
	require.NoError(t, err)
	require.Equal(t, transit.StateConfirmed, out.State)
	require.Equal(t, strings.ToLower(landed.Hex()), out.TxHash)
	require.Equal(t, "107000", out.FeeAmount.String(), "gas used at its price plus the L1 data fee")

	step.Earlier = nil
	out, err = c.Check(ctx, step)
	require.NoError(t, err)
	require.Equal(t, transit.StatePending, out.State)

	received, err := c.MintReceived(ctx, transit.Step{Message: message(1, 0)})
	require.NoError(t, err)
	require.False(t, received)
	rpc.used = true
	received, err = c.MintReceived(ctx, transit.Step{Message: message(1, 0)})
	require.NoError(t, err)
	require.True(t, received)

	hash, err := c.FillNonce(ctx, signer, 7)
	require.NoError(t, err)
	require.Empty(t, hash, "a used nonce needs no filling")
	rpc.pending = 7
	hash, err = c.FillNonce(ctx, signer, 7)
	require.NoError(t, err)
	require.Len(t, rpc.sent, 1)
	var tx types.Transaction
	require.NoError(t, tx.UnmarshalBinary(rpc.sent[0]))
	require.Equal(t, strings.ToLower(tx.Hash().Hex()), hash)
	require.Equal(t, uint64(7), tx.Nonce())
	require.Equal(t, common.HexToAddress(signer), *tx.To())
	require.Zero(t, tx.Value().Sign())
}
