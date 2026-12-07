// Runs the reserve proposer against a real Postgres with fake chains: a Safe proposal is proposed once, prepared
// once by racing staff, signed by real keys, executed and closed once by racing workers; a wrong execution rewinds;
// cancelling voids a pending proposal and is refused once it is prepared; a Squads proposal closes from its account.

package reserve

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// replicas is how many copies of a call run at once.
const replicas = 4

// fakeEVM serves one receipt, a chain head with a block every two seconds up to now, and a list of logs.
type fakeEVM struct {
	mu      sync.Mutex
	receipt *types.Receipt
	head    uint64
	logs    []types.Log
	queries int
}

// BlockAt returns block n, timed two seconds per block back from now at the head.
func (f *fakeEVM) BlockAt(_ context.Context, n uint64) (evm.BlockRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > f.head {
		return evm.BlockRef{}, evm.ErrNotFound
	}
	return evm.BlockRef{Number: n, Time: uint64(time.Now().Unix()) - (f.head-n)*2}, nil
}

// FilterLogs returns the stored logs of the queried addresses inside the queried blocks.
func (f *fakeEVM) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	var out []types.Log
	for _, l := range f.logs {
		if l.BlockNumber >= q.FromBlock.Uint64() && l.BlockNumber <= q.ToBlock.Uint64() && slices.Contains(q.Addresses, l.Address) {
			out = append(out, l)
		}
	}
	return out, nil
}

// addLog stores one log for FilterLogs to return.
func (f *fakeEVM) addLog(l types.Log) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, l)
}

// Head returns the configured head.
func (f *fakeEVM) Head(context.Context) (evm.BlockRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return evm.BlockRef{Number: f.head, Time: uint64(time.Now().Unix())}, nil
}

// Receipt returns the configured receipt, or not found when there is none.
func (f *fakeEVM) Receipt(context.Context, common.Hash) (*types.Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.receipt == nil {
		return nil, evm.ErrNotFound
	}
	return f.receipt, nil
}

// set replaces the receipt and head.
func (f *fakeEVM) set(r *types.Receipt, head uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receipt, f.head = r, head
}

// nonceBox is a Safe nonce the test can move.
type nonceBox struct {
	mu sync.Mutex
	n  int64
}

// Nonce returns the current nonce.
func (b *nonceBox) Nonce(context.Context, common.Address) (*big.Int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return big.NewInt(b.n), nil
}

// set moves the nonce.
func (b *nonceBox) set(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n = n
}

// fakeCompleter counts the payouts it closes.
type fakeCompleter struct {
	mu        sync.Mutex
	completed int
	failed    int
}

// MovementCompleted counts a completed payout.
func (f *fakeCompleter) MovementCompleted(context.Context, bun.IDB, model.Movement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed++
	return nil
}

// MovementFailed counts a failed payout.
func (f *fakeCompleter) MovementFailed(context.Context, bun.IDB, model.Movement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed++
	return nil
}

// accounts serves Solana account data from a map.
type accounts map[string][]byte

// AccountData returns the stored data for an address, or nil.
func (a accounts) AccountData(_ context.Context, address string) ([]byte, error) {
	return a[address], nil
}

// fixture is one database with a reserve, its signers and a queued reserve payout.
type fixture struct {
	d       testdb.DB
	assets  testdb.Assets
	staff   model.PlatformUser
	actor   audit.Actor
	reserve model.PlatformWallet
	keys    []*ecdsa.PrivateKey
	chain   *fakeEVM
	nonce   *nonceBox
	done    *fakeCompleter
	svc     *Service
}

// insert writes one row as the superuser and reads back what the database filled in.
func (f fixture) insert(t *testing.T, row any) {
	t.Helper()
	_, err := f.d.Admin.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(t, err)
}

// newFixture builds a Base Safe reserve with two active signers and the proposer over it.
func newFixture(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	f := fixture{d: d, assets: testdb.Seed(t, d.Admin), staff: testdb.PlatformUser(t, d.Admin, "admin"), chain: &fakeEVM{head: 100_000}, nonce: &nonceBox{n: 5}, done: &fakeCompleter{}}
	f.actor = audit.Actor{Type: audit.ActorPlatformUser, ID: f.staff.ID.String()}
	f.reserve = model.PlatformWallet{
		Role: roleReserve, ChainID: testdb.ChainBase, Custody: custodySafe, Label: "base reserve", Status: "active",
		Address: ledger.Ptr("0x1111111111111111111111111111111111111111"), Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("r1"),
	}
	f.insert(t, &f.reserve)
	for range 2 {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		f.keys = append(f.keys, key)
		f.insert(t, &model.PlatformWalletSigner{
			PlatformWalletID: f.reserve.ID, Label: "signer", SignerAddress: strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
			Device: "hardware_wallet", Status: "active", AddedAt: ledger.Ptr(time.Now()), ChangedBy: f.staff.ID,
		})
	}
	chains := Chains{
		EVM: map[string]EVMChain{testdb.ChainBase: f.chain}, Safes: map[string]SafeNonces{testdb.ChainBase: f.nonce},
		EVMIDs: map[string]*big.Int{testdb.ChainBase: big.NewInt(84532)},
	}
	f.svc = New(d.App.DB, d.Platform.DB, chains, signing.NewGate(nil), f.done, zaptest.NewLogger(t))
	return f
}

// payout queues a reserve payout of amount to a new active destination and returns its movement.
func (f fixture) payout(t *testing.T, from model.PlatformWallet, assetID int, address string, amount int64) model.Movement {
	t.Helper()
	app := testdb.App(t, f.d.Admin)
	user := testdb.ConsoleUser(t, f.d.Admin)
	created := time.Now().Add(-48 * time.Hour)
	dest := model.PayoutDestination{
		AppID: app.AppID, Kind: "usdc", Label: "out", ChainID: &from.ChainID, Address: &address, Status: "active",
		RequestedBy: user.ID, ActiveFrom: created.Add(24 * time.Hour), CreatedAt: created,
	}
	f.insert(t, &dest)
	p := model.Payout{
		AppID: app.AppID, PayoutDestinationID: dest.ID, Source: "treasury", AssetID: assetID, Amount: model.NewAmount(amount),
		Status: "held", IdempotencyKey: uuid.NewString(), RequestedBy: user.ID,
	}
	f.insert(t, &p)
	mv := model.Movement{
		AppID: &app.AppID, Kind: kindPayout, AssetID: assetID, Amount: p.Amount, Route: "same_chain",
		FromPlatformWalletID: &from.ID, ToPayoutDestinationID: &dest.ID, PayoutID: &p.ID, Status: "queued", IdempotencyKey: "payout:" + p.ID.String(),
	}
	f.insert(t, &mv)
	return mv
}

// proposal reads the one proposal of a movement.
func (f fixture) proposal(t *testing.T, movementID uuid.UUID) model.ReserveProposal {
	t.Helper()
	var p model.ReserveProposal
	require.NoError(t, f.d.Admin.NewSelect().Model(&p).Where("movement_id = ?", movementID).Scan(context.Background()))
	return p
}

// movementStatus reads a movement's status.
func (f fixture) movementStatus(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var status string
	require.NoError(t, f.d.Admin.NewSelect().Table("movement").Column("status").Where("id = ?", id).Scan(context.Background(), &status))
	return status
}

// sign makes key's EIP-712 signature over a SafeTx hash, with v of 27 or 28.
func sign(t *testing.T, key *ecdsa.PrivateKey, hash string) string {
	t.Helper()
	sig, err := crypto.Sign(common.HexToHash(hash).Bytes(), key)
	require.NoError(t, err)
	sig[64] += 27
	return common.Bytes2Hex(sig)
}

// executionReceipt is a successful receipt at block 10 whose reserve log carries topic and the hash in its data.
func executionReceipt(reserve string, topic, hash common.Hash) *types.Receipt {
	data := append(hash.Bytes(), make([]byte, 32)...)
	return &types.Receipt{
		Status: types.ReceiptStatusSuccessful, BlockNumber: big.NewInt(10),
		Logs: []*types.Log{{Address: common.HexToAddress(reserve), Topics: []common.Hash{topic}, Data: data}},
	}
}

// together runs fn from replicas goroutines at once and returns the first error any of them saw.
func together(fn func() error) error {
	var wg sync.WaitGroup
	errs := make(chan error, replicas)
	for range replicas {
		wg.Go(func() { errs <- fn() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// TestSafeProposalRunsOnce proposes, prepares, signs, executes and closes a Safe proposal, each step once under racing replicas.
func TestSafeProposalRunsOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 7_000_000)

	require.NoError(t, together(func() error { return f.svc.Propose(ctx, mv) }))
	p := f.proposal(t, mv.ID)
	require.Equal(t, StatusPending, p.Status)

	require.NoError(t, together(func() error {
		_, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, p.ID, "")
		return err
	}))
	p = f.proposal(t, mv.ID)
	require.Equal(t, StatusPrepared, p.Status)
	require.Equal(t, "5", p.SafeNonce.String())
	plan, err := f.svc.Get(ctx, p.ID)
	require.NoError(t, err)
	_, hash, err := f.svc.safeHash(plan, *p.SafeNonce)
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(hash.Hex()), *p.SafeTxHash)
	n, err := f.d.Admin.NewSelect().Table("audit_event").Where("action = 'reserve.proposal_prepared'").Count(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	stranger, err := crypto.GenerateKey()
	require.NoError(t, err)
	_, err = f.svc.AddSignature(ctx, f.actor, p.ID, crypto.PubkeyToAddress(stranger.PublicKey).Hex(), sign(t, stranger, *p.SafeTxHash))
	require.ErrorIs(t, err, ErrNotSigner)
	first := crypto.PubkeyToAddress(f.keys[0].PublicKey).Hex()
	_, err = f.svc.AddSignature(ctx, f.actor, p.ID, first, sign(t, f.keys[1], *p.SafeTxHash))
	require.ErrorIs(t, err, safe.ErrSignerMismatch)
	for _, key := range f.keys {
		require.NoError(t, together(func() error {
			_, err := f.svc.AddSignature(ctx, f.actor, p.ID, crypto.PubkeyToAddress(key.PublicKey).Hex(), sign(t, key, *p.SafeTxHash))
			return err
		}))
	}
	plan, err = f.svc.Get(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, plan.Signatures, 2)
	exec, err := f.svc.ExecData(plan)
	require.NoError(t, err)
	require.NotEmpty(t, exec)

	wrong := "0x" + strings.Repeat("a", 64)
	_, err = f.svc.RecordExecution(ctx, f.actor, p.ID, wrong)
	require.NoError(t, err)
	f.chain.set(executionReceipt(*f.reserve.Address, executionSuccess, common.HexToHash("0x01")), 20)
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	p = f.proposal(t, mv.ID)
	require.Equal(t, StatusPrepared, p.Status)
	require.Nil(t, p.ExecutionTxHash)

	right := "0x" + strings.Repeat("b", 64)
	_, err = f.svc.RecordExecution(ctx, f.actor, p.ID, right)
	require.NoError(t, err)
	_, err = f.svc.RecordExecution(ctx, f.actor, p.ID, wrong)
	require.ErrorIs(t, err, ErrOtherExecution)
	f.chain.set(executionReceipt(*f.reserve.Address, executionSuccess, hash), 9)
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, StatusExecuted, f.proposal(t, mv.ID).Status)

	f.chain.set(executionReceipt(*f.reserve.Address, executionSuccess, hash), 20)
	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(ctx)
		return err
	}))
	require.Equal(t, StatusCompleted, f.proposal(t, mv.ID).Status)
	require.Equal(t, "completed", f.movementStatus(t, mv.ID))
	require.Equal(t, 1, f.done.completed)
	require.Zero(t, f.done.failed)
}

// TestCancelVoidsPendingAndRefusesPrepared voids a pending proposal on cancel, refuses to prepare it after, and refuses to cancel a prepared one.
func TestCancelVoidsPendingAndRefusesPrepared(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pending := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 1_000_000)
	require.NoError(t, f.svc.Propose(ctx, pending))
	require.NoError(t, f.svc.Withdraw(ctx, f.d.App.DB, *pending.PayoutID))
	p := f.proposal(t, pending.ID)
	require.Equal(t, StatusVoid, p.Status)
	_, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, p.ID, "")
	require.ErrorIs(t, err, ErrNotPending)

	prepared := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 2_000_000)
	require.NoError(t, f.svc.Propose(ctx, prepared))
	_, err = f.svc.Prepare(ctx, f.actor, f.staff.ID, f.proposal(t, prepared.ID).ID, "")
	require.NoError(t, err)
	require.ErrorIs(t, f.svc.Withdraw(ctx, f.d.App.DB, *prepared.PayoutID), ErrBeingSigned)

	third := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 3_000_000)
	require.NoError(t, f.svc.Propose(ctx, third))
	plan, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, f.proposal(t, third.ID).ID, "")
	require.NoError(t, err)
	require.Equal(t, "6", plan.Proposal.SafeNonce.String(), "a second proposal on the same reserve takes the next nonce")
}

// TestWorkerReproposesAndVoids writes the proposal a crash left out and voids the proposal of a cancelled movement.
func TestWorkerReproposesAndVoids(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	orphan := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 1_000_000)
	cancelled := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 2_000_000)
	require.NoError(t, f.svc.Propose(ctx, cancelled))
	_, err := f.d.Admin.NewUpdate().Table("movement").Set("status = 'cancelled'").Where("id = ?", cancelled.ID).Exec(ctx)
	require.NoError(t, err)

	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(ctx)
		return err
	}))
	require.Equal(t, StatusPending, f.proposal(t, orphan.ID).Status)
	require.Equal(t, StatusVoid, f.proposal(t, cancelled.ID).Status)
}

// TestSafeExecutionFailureFailsPayout fails the payout when the Safe ran our transaction and it reverted inside.
func TestSafeExecutionFailureFailsPayout(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 1_000_000)
	require.NoError(t, f.svc.Propose(ctx, mv))
	plan, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, f.proposal(t, mv.ID).ID, "")
	require.NoError(t, err)
	_, err = f.svc.RecordExecution(ctx, f.actor, plan.Proposal.ID, "0x"+strings.Repeat("c", 64))
	require.NoError(t, err)
	f.chain.set(executionReceipt(*f.reserve.Address, executionFailure, common.HexToHash(*plan.Proposal.SafeTxHash)), 20)
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, StatusFailed, f.proposal(t, mv.ID).Status)
	require.Equal(t, "failed", f.movementStatus(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
}

// strayDeposit records an unattributed arrival at a new deposit address and returns it.
func (f fixture) strayDeposit(t *testing.T, hash string, amount int64) model.OnchainTransfer {
	t.Helper()
	app := testdb.App(t, f.d.Admin)
	dep := model.BusinessDepositAddress{AppID: app.AppID, ChainID: testdb.ChainBase, Address: "0x66666666666666666666666666666666666666" + hash[2:4], PrivyWalletID: "pw-" + hash}
	f.insert(t, &dep)
	ot := model.OnchainTransfer{
		ChainID: testdb.ChainBase, TxHash: hash, BlockNumber: 10, BlockHash: "0xblock", AssetID: &f.assets.USDCBase,
		Amount: model.NewAmount(amount), FromAddress: "0x7777777777777777777777777777777777777777", ToAddress: dep.Address,
		AppID: &app.AppID, DepositAddressID: &dep.ID, Attribution: "unattributed", Status: "confirmed", ConfirmedAt: ledger.Ptr(time.Now()),
	}
	f.insert(t, &ot)
	return ot
}

// setMovement moves the movement with key to status, as the transit executor would.
func (f fixture) setMovement(t *testing.T, key, status string) {
	t.Helper()
	q := f.d.Admin.NewUpdate().Table("movement").Set("status = ?", status).Where("idempotency_key = ?", key)
	if status == "completed" {
		q = q.Set("completed_at = now()")
	}
	_, err := q.Exec(context.Background())
	require.NoError(t, err)
}

// TestUnattributedReturnPaysFromReserve sweeps a stray deposit to the reserve, then returns it through a 2-of-3 proposal once.
func TestUnattributedReturnPaysFromReserve(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	returns := transit.NewReturns(f.d.App.DB)
	ot := f.strayDeposit(t, "0xa1", 4_000_000)
	require.NoError(t, together(func() error { return returns.RequestReturn(ctx, ot.ID, f.actor, "wrong address") }))
	var mv model.Movement
	require.NoError(t, f.d.Admin.NewSelect().Model(&mv).Where("idempotency_key = ?", transit.ReturnKey(ot.ID)).Scan(ctx))
	require.Equal(t, f.reserve.ID, *mv.FromPlatformWalletID)
	require.Equal(t, "requested", mv.Status)
	require.Equal(t, "requested", f.movementStatus(t, sweepID(t, f, transit.SweepKey(ot.ID))))

	_, err := f.svc.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, "requested", f.movementStatus(t, mv.ID))
	f.setMovement(t, transit.SweepKey(ot.ID), "completed")
	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(ctx)
		return err
	}))
	require.Equal(t, "queued", f.movementStatus(t, mv.ID))
	p := f.proposal(t, mv.ID)
	require.Equal(t, StatusPending, p.Status)

	plan, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, p.ID, "")
	require.NoError(t, err)
	require.Equal(t, ot.FromAddress, plan.Destination)
	_, err = f.svc.RecordExecution(ctx, f.actor, p.ID, "0x"+strings.Repeat("d", 64))
	require.NoError(t, err)
	f.chain.set(executionReceipt(*f.reserve.Address, executionSuccess, common.HexToHash(*plan.Proposal.SafeTxHash)), 20)
	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(ctx)
		return err
	}))
	require.Equal(t, "completed", f.movementStatus(t, mv.ID))
	var attribution string
	require.NoError(t, f.d.Admin.NewSelect().Table("onchain_transfer").Column("attribution").Where("id = ?", ot.ID).Scan(ctx, &attribution))
	require.Equal(t, "returned", attribution)
	require.Zero(t, f.done.completed)

	failed := f.strayDeposit(t, "0xb2", 1_000_000)
	require.NoError(t, returns.RequestReturn(ctx, failed.ID, f.actor, "wrong address"))
	f.setMovement(t, transit.SweepKey(failed.ID), "failed")
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	var code string
	require.NoError(t, f.d.Admin.NewSelect().Table("movement").Column("failure_code").Where("idempotency_key = ?", transit.ReturnKey(failed.ID)).Scan(ctx, &code))
	require.Equal(t, failureSweep, code)
}

// sweepID reads the id of the movement with key.
func sweepID(t *testing.T, f fixture, key string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, f.d.Admin.NewSelect().Table("movement").Column("id").Where("idempotency_key = ?", key).Scan(context.Background(), &id))
	return id
}

// anchorAccount starts an Anchor account's data with its 8-byte name prefix.
func anchorAccount(name string) []byte {
	sum := sha256.Sum256([]byte("account:" + name))
	return append([]byte(nil), sum[:8]...)
}

// le64 encodes a little-endian 64-bit number.
func le64(n uint64) []byte {
	return binary.LittleEndian.AppendUint64(nil, n)
}

// le32 encodes a little-endian 32-bit number.
func le32(n uint32) []byte {
	return binary.LittleEndian.AppendUint32(nil, n)
}

// vaultTransactionData stores a compact vault message the way the Squads program does.
func vaultTransactionData(multisig sol.PublicKey, index uint64, msg []byte) []byte {
	out := anchorAccount("VaultTransaction")
	out = append(out, multisig.Bytes()...)
	out = append(out, multisig.Bytes()...)
	out = append(out, le64(index)...)
	out = append(out, 255, 0, 254)
	out = append(out, le32(0)...)
	out = append(out, msg[0], msg[1], msg[2])
	keys := int(msg[3])
	out = append(out, le32(uint32(keys))...)
	out = append(out, msg[4:4+32*keys]...)
	at := 4 + 32*keys
	count := int(msg[at])
	out = append(out, le32(uint32(count))...)
	at++
	for range count {
		out = append(out, msg[at])
		accs := int(msg[at+1])
		out = append(out, le32(uint32(accs))...)
		out = append(out, msg[at+2:at+2+accs]...)
		at += 2 + accs
		size := int(binary.LittleEndian.Uint16(msg[at : at+2]))
		out = append(out, le32(uint32(size))...)
		out = append(out, msg[at+2:at+2+size]...)
		at += 2 + size
	}
	return append(out, le32(0)...)
}

// multisigData is a Squads multisig account with no members at a transaction index and a stale index.
func multisigData(index, stale uint64) []byte {
	out := anchorAccount("Multisig")
	out = append(out, make([]byte, 64)...)
	out = append(out, 2, 0)
	out = append(out, le32(0)...)
	out = append(out, le64(index)...)
	out = append(out, le64(stale)...)
	out = append(out, 0, 255)
	return append(out, le32(0)...)
}

// proposalData is a Squads proposal account at index with a status and the members who approved.
func proposalData(multisig sol.PublicKey, index uint64, status squads.ProposalStatus, approved ...sol.PublicKey) []byte {
	out := anchorAccount("Proposal")
	out = append(out, multisig.Bytes()...)
	out = append(out, le64(index)...)
	out = append(out, byte(status))
	out = append(out, le64(0)...)
	out = append(out, 255)
	out = append(out, le32(uint32(len(approved)))...)
	for _, k := range approved {
		out = append(out, k.Bytes()...)
	}
	out = append(out, le32(0)...)
	return append(out, le32(0)...)
}

// TestSquadsProposalClosesFromAccount copies approvals from the proposal account and completes once it is executed.
func TestSquadsProposalClosesFromAccount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	multisig := sol.NewWallet().PublicKey()
	vault := squads.VaultPDA(multisig, 0)
	solReserve := model.PlatformWallet{
		Role: roleReserve, ChainID: testdb.ChainSolana, Custody: custodySquads, Label: "sol reserve", Status: "active",
		Address: ledger.Ptr(vault.String()), Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("r2"),
	}
	f.insert(t, &solReserve)
	member := sol.NewWallet().PublicKey()
	mv := f.payout(t, solReserve, f.assets.USDCSolana, sol.NewWallet().PublicKey().String(), 1_000_000)
	require.NoError(t, f.svc.Propose(ctx, mv))
	plan, err := f.svc.Get(ctx, f.proposal(t, mv.ID).ID)
	require.NoError(t, err)
	msg, err := vaultMessage(plan, multisig)
	require.NoError(t, err)
	_, err = f.d.Admin.NewUpdate().Table("reserve_proposal").Set("status = 'prepared'").Set("squads_index = 3").Set("vault_message = ?", msg).
		Where("id = ?", plan.Proposal.ID).Exec(ctx)
	require.NoError(t, err)

	chain := accounts{multisig.String(): multisigData(2, 0)}
	f.svc.chains.Solana = chain
	f.svc.chains.MultisigOf = func(model.PlatformWallet) (sol.PublicKey, error) { return multisig, nil }
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, StatusPrepared, f.proposal(t, mv.ID).Status)

	chain[multisig.String()] = multisigData(3, 0)
	chain[squads.TransactionPDA(multisig, 3).String()] = vaultTransactionData(multisig, 3, msg)
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalActive, member)
	_, err = f.svc.RunOnce(ctx)
	require.NoError(t, err)
	plan, err = f.svc.Get(ctx, plan.Proposal.ID)
	require.NoError(t, err)
	require.Len(t, plan.Signatures, 1)
	require.Equal(t, member.String(), plan.Signatures[0].SignerAddress)

	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalExecuted, member)
	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(ctx)
		return err
	}))
	require.Equal(t, StatusCompleted, f.proposal(t, mv.ID).Status)
	require.Equal(t, 1, f.done.completed)
}

// recordedAlerts keeps the reserve alerts the worker raised.
type recordedAlerts struct {
	mu   sync.Mutex
	list []Alert
}

// ReserveProposal records one alert.
func (r *recordedAlerts) ReserveProposal(_ context.Context, a Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, a)
	return nil
}

// codes returns the codes of the alerts raised so far.
func (r *recordedAlerts) codes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, a := range r.list {
		out = append(out, a.Code)
	}
	return out
}

// prepared queues a reserve payout and prepares its Safe proposal.
func (f fixture) prepared(t *testing.T, amount int64) (model.Movement, Plan) {
	t.Helper()
	ctx := context.Background()
	mv := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", amount)
	require.NoError(t, f.svc.Propose(ctx, mv))
	plan, err := f.svc.Prepare(ctx, f.actor, f.staff.ID, f.proposal(t, mv.ID).ID, "")
	require.NoError(t, err)
	return mv, plan
}

// executedLog is the Safe's ExecutionSuccess for hash, with the hash indexed, in transaction tx at block.
func executedLog(reserve, hash string, tx common.Hash, block uint64) types.Log {
	return types.Log{
		Address: common.HexToAddress(reserve), Topics: []common.Hash{executionSuccess, common.HexToHash(hash)},
		Data: make([]byte, 32), TxHash: tx, BlockNumber: block,
	}
}

// failureCode reads a movement's failure code.
func (f fixture) failureCode(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var code string
	require.NoError(t, f.d.Admin.NewSelect().Table("movement").Column("failure_code").Where("id = ?", id).Scan(context.Background(), &code))
	return code
}

// runReplicas runs the worker from every replica at once.
func (f fixture) runReplicas(t *testing.T) {
	t.Helper()
	require.NoError(t, together(func() error {
		_, err := f.svc.RunOnce(context.Background())
		return err
	}))
}

// TestSafeNonceUsedByOtherVoidsOnce voids a prepared proposal once another transaction used its nonce, releases the payout once and tells staff once.
func TestSafeNonceUsedByOtherVoidsOnce(t *testing.T) {
	f := newFixture(t)
	alerts := &recordedAlerts{}
	f.svc.SetAlerter(alerts)
	mv, plan := f.prepared(t, 1_000_000)
	f.runReplicas(t)
	require.Equal(t, StatusPrepared, f.proposal(t, mv.ID).Status, "nothing happens while the nonce is still ahead")

	f.nonce.set(6)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, plan.Proposal.MovementID).Status)
	require.Equal(t, "failed", f.movementStatus(t, mv.ID))
	require.Equal(t, failureSlotUsed, f.failureCode(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
	require.Equal(t, []string{AlertSlotUsed}, alerts.codes())
	testdb.LedgerBalanced(t, f.d)
}

// TestSafeNonceUsedByUsRecordsExecution finds our own execution in the Safe's logs when staff never recorded it, and completes once.
func TestSafeNonceUsedByUsRecordsExecution(t *testing.T) {
	f := newFixture(t)
	mv, plan := f.prepared(t, 1_000_000)
	tx := common.HexToHash("0xabc0000000000000000000000000000000000000000000000000000000000001")
	f.chain.addLog(executedLog(*f.reserve.Address, *plan.Proposal.SafeTxHash, tx, 99_990))
	f.nonce.set(6)
	f.runReplicas(t)
	p := f.proposal(t, mv.ID)
	require.Equal(t, StatusExecuted, p.Status)
	require.Equal(t, strings.ToLower(tx.Hex()), *p.ExecutionTxHash)

	receipt := executionReceipt(*f.reserve.Address, executionSuccess, common.HexToHash(*plan.Proposal.SafeTxHash))
	receipt.BlockNumber = big.NewInt(99_990)
	f.chain.set(receipt, 100_000)
	f.runReplicas(t)
	require.Equal(t, StatusCompleted, f.proposal(t, mv.ID).Status)
	require.Equal(t, 1, f.done.completed)
	require.Zero(t, f.done.failed)
	testdb.LedgerBalanced(t, f.d)
}

// TestUnreadableHistoryOnlyAlerts leaves a proposal alone when the chain history since it is beyond the lookback.
func TestUnreadableHistoryOnlyAlerts(t *testing.T) {
	f := newFixture(t)
	alerts := &recordedAlerts{}
	f.svc.SetAlerter(alerts)
	f.svc.chains.SafeLookback = 10
	mv, _ := f.prepared(t, 1_000_000)
	_, err := f.d.Admin.NewUpdate().Table("reserve_proposal").Set("created_at = now() - interval '1 day'").Where("movement_id = ?", mv.ID).Exec(context.Background())
	require.NoError(t, err)
	f.nonce.set(6)
	_, err = f.svc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, StatusPrepared, f.proposal(t, mv.ID).Status)
	require.Equal(t, "queued", f.movementStatus(t, mv.ID))
	require.Equal(t, []string{AlertCannotProve}, alerts.codes())
}

// TestAbandonSafeCancelsAtSameNonce abandons a prepared Safe payout from racing admins: one cancel is built at the
// same nonce, and the payout is released once, only after the signers execute the cancel.
func TestAbandonSafeCancelsAtSameNonce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv, plan := f.prepared(t, 1_000_000)
	require.NoError(t, together(func() error {
		_, err := f.svc.Abandon(ctx, f.actor, plan.Proposal.ID)
		return err
	}))
	require.Equal(t, StatusAbandoned, f.proposal(t, mv.ID).Status)
	var cancels []model.ReserveProposal
	require.NoError(t, f.d.Admin.NewSelect().Model(&cancels).Where("purpose = ?", PurposeCancel).Where("reference_id = ?", plan.Proposal.ID).Scan(ctx))
	require.Len(t, cancels, 1)
	cancel := cancels[0]
	require.Equal(t, "5", cancel.SafeNonce.String())
	safeAddr := common.HexToAddress(*f.reserve.Address)
	want := cancelTransaction(safeAddr, big.NewInt(5)).Hash(big.NewInt(84532), safeAddr)
	require.Equal(t, strings.ToLower(want.Hex()), *cancel.SafeTxHash)

	cancelPlan, err := f.svc.Get(ctx, cancel.ID)
	require.NoError(t, err)
	for _, key := range f.keys {
		_, err := f.svc.AddSignature(ctx, f.actor, cancel.ID, strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()), sign(t, key, *cancel.SafeTxHash))
		require.NoError(t, err)
	}
	cancelPlan, err = f.svc.Get(ctx, cancel.ID)
	require.NoError(t, err)
	exec, err := f.svc.ExecData(cancelPlan)
	require.NoError(t, err)
	require.NotEmpty(t, exec, "two signatures give the execTransaction calldata for the cancel")

	f.runReplicas(t)
	require.Equal(t, "queued", f.movementStatus(t, mv.ID), "the payout stays held until the nonce is used")

	tx := common.HexToHash("0xcc00000000000000000000000000000000000000000000000000000000000001")
	f.chain.addLog(executedLog(*f.reserve.Address, *cancel.SafeTxHash, tx, 99_995))
	f.nonce.set(6)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, failureAbandoned, f.failureCode(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
	require.Zero(t, f.done.completed)

	receipt := executionReceipt(*f.reserve.Address, executionSuccess, common.HexToHash(*cancel.SafeTxHash))
	receipt.BlockNumber = big.NewInt(99_995)
	f.chain.set(receipt, 100_000)
	f.runReplicas(t)
	var closed model.ReserveProposal
	require.NoError(t, f.d.Admin.NewSelect().Model(&closed).Where("id = ?", cancel.ID).Scan(ctx))
	require.Equal(t, StatusCompleted, closed.Status)
	require.Equal(t, 1, f.done.failed)

	_, err = f.svc.Abandon(ctx, f.actor, plan.Proposal.ID)
	require.ErrorIs(t, err, ErrCannotAbandon)
	testdb.LedgerBalanced(t, f.d)
}

// TestAbandonedButExecutedCompletes completes a payout whose abandoned proposal the signers executed anyway, and tells staff.
func TestAbandonedButExecutedCompletes(t *testing.T) {
	f := newFixture(t)
	alerts := &recordedAlerts{}
	f.svc.SetAlerter(alerts)
	mv, plan := f.prepared(t, 1_000_000)
	_, err := f.svc.Abandon(context.Background(), f.actor, plan.Proposal.ID)
	require.NoError(t, err)
	tx := common.HexToHash("0xdd00000000000000000000000000000000000000000000000000000000000001")
	f.chain.addLog(executedLog(*f.reserve.Address, *plan.Proposal.SafeTxHash, tx, 99_990))
	f.nonce.set(6)
	f.runReplicas(t)
	receipt := executionReceipt(*f.reserve.Address, executionSuccess, common.HexToHash(*plan.Proposal.SafeTxHash))
	receipt.BlockNumber = big.NewInt(99_990)
	f.chain.set(receipt, 100_000)
	f.runReplicas(t)
	require.Equal(t, StatusCompleted, f.proposal(t, mv.ID).Status)
	require.Equal(t, 1, f.done.completed)
	require.Zero(t, f.done.failed)
	require.Equal(t, []string{AlertAbandonedRan}, alerts.codes())
}

// TestAbandonPendingReleasesOnce releases a payout whose proposal was abandoned before staff built it.
func TestAbandonPendingReleasesOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv := f.payout(t, f.reserve, f.assets.USDCBase, "0x4444444444444444444444444444444444444444", 1_000_000)
	require.NoError(t, f.svc.Propose(ctx, mv))
	_, err := f.svc.Abandon(ctx, f.actor, f.proposal(t, mv.ID).ID)
	require.NoError(t, err)
	require.ErrorIs(t, f.svc.Withdraw(ctx, f.d.App.DB, *mv.PayoutID), ErrBeingSigned)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, failureAbandoned, f.failureCode(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
}

// TestTrackedChangesTakeTheirOwnNonces records spending-limit changes from racing replicas: each change gets one row
// at its own nonce after the waiting payout, and asking again for the same change returns the same nonce.
func TestTrackedChangesTakeTheirOwnNonces(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.prepared(t, 1_000_000)
	first, second := uuid.New(), uuid.New()
	build := func(ref uuid.UUID) func(*big.Int) (string, error) {
		return func(n *big.Int) (string, error) {
			return crypto.Keccak256Hash(ref[:], n.Bytes()).Hex(), nil
		}
	}
	track := func(ref uuid.UUID) (*big.Int, error) {
		return TrackSafe(ctx, f.d.Platform.DB, Tracked{Reserve: f.reserve, Purpose: PurposeSpendingLimit, ReferenceID: ref}, big.NewInt(5), build(ref))
	}
	require.NoError(t, together(func() error {
		if _, err := track(first); err != nil {
			return err
		}
		_, err := track(second)
		return err
	}))
	a, err := track(first)
	require.NoError(t, err)
	b, err := track(second)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{6, 7}, []int64{a.Int64(), b.Int64()})
	n, err := f.d.Admin.NewSelect().Model((*model.ReserveProposal)(nil)).Where("purpose = ?", PurposeSpendingLimit).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)

	index, _, err := TrackSquads(ctx, f.d.Platform.DB, Tracked{Reserve: f.reserve, Purpose: PurposeSignerChange, ReferenceID: first}, 9, notOnChain)
	require.NoError(t, err)
	again, _, err := TrackSquads(ctx, f.d.Platform.DB, Tracked{Reserve: f.reserve, Purpose: PurposeSignerChange, ReferenceID: first}, 9, notOnChain)
	require.NoError(t, err)
	require.Equal(t, uint64(10), index)
	require.Equal(t, index, again)
}

// squadsFixture prepares a Squads payout at index 3 on a fake multisig and returns its movement, plan and accounts.
func (f fixture) squadsFixture(t *testing.T) (model.Movement, Plan, sol.PublicKey, accounts) {
	t.Helper()
	ctx := context.Background()
	multisig := sol.NewWallet().PublicKey()
	solReserve := model.PlatformWallet{
		Role: roleReserve, ChainID: testdb.ChainSolana, Custody: custodySquads, Label: "sol reserve", Status: "active",
		Address: ledger.Ptr(squads.VaultPDA(multisig, 0).String()), Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("r3"),
	}
	f.insert(t, &solReserve)
	mv := f.payout(t, solReserve, f.assets.USDCSolana, sol.NewWallet().PublicKey().String(), 1_000_000)
	require.NoError(t, f.svc.Propose(ctx, mv))
	plan, err := f.svc.Get(ctx, f.proposal(t, mv.ID).ID)
	require.NoError(t, err)
	msg, err := vaultMessage(plan, multisig)
	require.NoError(t, err)
	_, err = f.d.Admin.NewUpdate().Table("reserve_proposal").Set("status = 'prepared'").Set("squads_index = 3").Set("vault_message = ?", msg).
		Where("id = ?", plan.Proposal.ID).Exec(ctx)
	require.NoError(t, err)
	chain := accounts{multisig.String(): multisigData(3, 0)}
	chain[squads.TransactionPDA(multisig, 3).String()] = vaultTransactionData(multisig, 3, msg)
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalActive)
	f.svc.chains.Solana = chain
	f.svc.chains.MultisigOf = func(model.PlatformWallet) (sol.PublicKey, error) { return multisig, nil }
	plan, err = f.svc.Get(ctx, plan.Proposal.ID)
	require.NoError(t, err)
	return mv, plan, multisig, chain
}

// TestAbandonSquadsReleasesOnReject gives members the reject vote for an abandoned Squads payout being voted on, the
// cancel once it is approved, and releases it once they reject.
func TestAbandonSquadsReleasesOnReject(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv, plan, multisig, chain := f.squadsFixture(t)
	plan, err := f.svc.Abandon(ctx, f.actor, plan.Proposal.ID)
	require.NoError(t, err)
	member := sol.NewWallet().PublicKey()
	ixs, err := f.svc.AbandonInstructions(ctx, plan, member.String())
	require.NoError(t, err)
	require.Len(t, ixs, 1)
	require.Equal(t, squads.NewProposalReject(multisig, 3, member, "abandon "+plan.Proposal.ID.String()), ixs[0])
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalApproved)
	ixs, err = f.svc.AbandonInstructions(ctx, plan, member.String())
	require.NoError(t, err)
	require.Equal(t, []sol.Instruction{squads.NewProposalCancel(multisig, 3, member, "abandon "+plan.Proposal.ID.String())}, ixs)
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalActive)
	var none int
	require.NoError(t, f.d.Admin.NewSelect().Model((*model.ReserveProposal)(nil)).ColumnExpr("count(*)").Where("purpose = ?", PurposeCancel).Scan(ctx, &none))
	require.Zero(t, none, "a Squads proposal is stopped by votes, not by a second transaction")

	f.runReplicas(t)
	require.Equal(t, "queued", f.movementStatus(t, mv.ID))
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalRejected)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, failureAbandoned, f.failureCode(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
}

// TestSquadsIndexTakenOrStaleVoids voids a Squads payout whose index another vault transaction took, and one a config change made stale.
func TestSquadsIndexTakenOrStaleVoids(t *testing.T) {
	f := newFixture(t)
	alerts := &recordedAlerts{}
	f.svc.SetAlerter(alerts)
	mv, plan, multisig, chain := f.squadsFixture(t)
	other := plan
	other.Destination = sol.NewWallet().PublicKey().String()
	otherMsg, err := vaultMessage(other, multisig)
	require.NoError(t, err)
	chain[squads.TransactionPDA(multisig, 3).String()] = vaultTransactionData(multisig, 3, otherMsg)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, failureSlotUsed, f.failureCode(t, mv.ID))

	g := newFixture(t)
	mv2, _, multisig2, chain2 := g.squadsFixture(t)
	chain2[multisig2.String()] = multisigData(4, 4)
	g.runReplicas(t)
	require.Equal(t, StatusVoid, g.proposal(t, mv2.ID).Status)
	require.Equal(t, 1, f.done.failed)
	require.Equal(t, 1, g.done.failed)
	require.Equal(t, []string{AlertSlotUsed}, alerts.codes())
}

// notOnChain says no config transaction of ours stands at any index.
func notOnChain(context.Context, uint64) (bool, error) {
	return false, nil
}

// unbuilt moves the fixture's Squads payout back to before its vault transaction was created at index 3.
func unbuilt(chain accounts, multisig sol.PublicKey) {
	chain[multisig.String()] = multisigData(2, 0)
	delete(chain, squads.TransactionPDA(multisig, 3).String())
	delete(chain, squads.ProposalPDA(multisig, 3).String())
}

// TestAbandonedSquadsIndexStaysTaken abandons a Squads payout never created on chain: its index is not handed out
// again, members get a do-nothing transaction that uses it, and once that lands the payout is released once.
func TestAbandonedSquadsIndexStaysTaken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alerts := &recordedAlerts{}
	f.svc.SetAlerter(alerts)
	mv, plan, multisig, chain := f.squadsFixture(t)
	unbuilt(chain, multisig)
	plan, err := f.svc.Abandon(ctx, f.actor, plan.Proposal.ID)
	require.NoError(t, err)

	next, _, err := TrackSquads(ctx, f.d.Platform.DB, Tracked{Reserve: plan.Reserve, Purpose: PurposeSignerChange, ReferenceID: uuid.New()}, 2, notOnChain)
	require.NoError(t, err)
	require.Equal(t, uint64(4), next, "the abandoned payout still holds index 3")

	member := sol.NewWallet().PublicKey()
	chain[multisig.String()] = multisigData(1, 0)
	_, err = f.svc.AbandonInstructions(ctx, plan, member.String())
	require.ErrorIs(t, err, ErrEarlierWaiting)
	chain[multisig.String()] = multisigData(2, 0)
	ixs, err := f.svc.AbandonInstructions(ctx, plan, member.String())
	require.NoError(t, err)
	require.Len(t, ixs, 1)
	require.Equal(t, squads.TransactionPDA(multisig, 3), ixs[0].Accounts()[1].PublicKey)
	empty, _, err := squads.CompileVaultMessage(squads.VaultPDA(multisig, 0), nil)
	require.NoError(t, err)

	f.runReplicas(t)
	require.Equal(t, "queued", f.movementStatus(t, mv.ID), "nothing is released while the index is still free")
	chain[multisig.String()] = multisigData(3, 0)
	chain[squads.TransactionPDA(multisig, 3).String()] = vaultTransactionData(multisig, 3, empty)
	f.runReplicas(t)
	f.runReplicas(t)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, failureAbandoned, f.failureCode(t, mv.ID))
	require.Equal(t, 1, f.done.failed)
	require.Zero(t, f.done.completed)
	require.Equal(t, []string{AlertAbandonReleased}, alerts.codes())
	ixs, err = f.svc.AbandonInstructions(ctx, plan, member.String())
	require.NoError(t, err)
	require.Empty(t, ixs)
}

// TestConfigChangeIndexTakenByVaultTransactionVoids voids a config change whose index a vault transaction took,
// even when that transaction executed, instead of marking the change done.
func TestConfigChangeIndexTakenByVaultTransactionVoids(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mv, plan, multisig, chain := f.squadsFixture(t)
	_, err := f.d.Admin.NewUpdate().Table("reserve_proposal").Set("status = 'void'").Where("id = ?", plan.Proposal.ID).Exec(ctx)
	require.NoError(t, err)
	ref := uuid.New()
	index, created, err := TrackSquads(ctx, f.d.Platform.DB, Tracked{Reserve: plan.Reserve, Purpose: PurposeSignerChange, ReferenceID: ref}, 2, notOnChain)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, uint64(3), index)
	chain[squads.ProposalPDA(multisig, 3).String()] = proposalData(multisig, 3, squads.ProposalExecuted)
	f.runReplicas(t)
	var row model.ReserveProposal
	require.NoError(t, f.d.Admin.NewSelect().Model(&row).Where("reference_id = ?", ref).Scan(ctx))
	require.Equal(t, StatusVoid, row.Status)
	require.Equal(t, "queued", f.movementStatus(t, mv.ID))
}

// TestSquadsConfigOnChainIsNotRebuilt asks again for a config change whose transaction is already on chain and gets
// its index back with nothing to create; once its vote is rejected, asking again builds a new one.
func TestSquadsConfigOnChainIsNotRebuilt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	track := Tracked{Reserve: f.reserve, Purpose: PurposeSpendingLimit, ReferenceID: uuid.New()}
	index, created, err := TrackSquads(ctx, f.d.Platform.DB, track, 9, notOnChain)
	require.NoError(t, err)
	require.Equal(t, uint64(10), index)
	require.False(t, created)
	standing := true
	onChain := func(_ context.Context, at uint64) (bool, error) {
		return standing && at == 10, nil
	}
	require.NoError(t, together(func() error {
		again, created, err := TrackSquads(ctx, f.d.Platform.DB, track, 10, onChain)
		if err == nil && (again != 10 || !created) {
			err = fmt.Errorf("got index %d created %v", again, created)
		}
		return err
	}))
	n, err := f.d.Admin.NewSelect().Model((*model.ReserveProposal)(nil)).Where("reference_id = ?", track.ReferenceID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	standing = false
	index, created, err = TrackSquads(ctx, f.d.Platform.DB, track, 10, onChain)
	require.NoError(t, err)
	require.Equal(t, uint64(11), index)
	require.False(t, created)
}

// TestStuckProposalsDoNotHideNewerOnes puts more unreadable proposals than one page ahead of a Safe payout whose
// nonce another transaction used, and expects the worker to reach the payout in the same round.
func TestStuckProposalsDoNotHideNewerOnes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	solReserve := model.PlatformWallet{
		Role: roleReserve, ChainID: testdb.ChainSolana, Custody: custodySquads, Label: "sol reserve", Status: "active",
		Address: ledger.Ptr(squads.VaultPDA(sol.NewWallet().PublicKey(), 0).String()), Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("r9"),
	}
	f.insert(t, &solReserve)
	for i := range batch + 1 {
		f.insert(t, &model.ReserveProposal{
			PlatformWalletID: solReserve.ID, ChainID: testdb.ChainSolana, Status: StatusPrepared, Purpose: PurposeSignerChange,
			ReferenceID: ledger.Ptr(uuid.New()), SquadsIndex: ledger.Ptr(int64(i + 1)), CreatedAt: time.Now().Add(-time.Hour),
		})
	}
	mv, _ := f.prepared(t, 1_000_000)
	f.nonce.set(6)
	_, err := f.svc.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, StatusVoid, f.proposal(t, mv.ID).Status)
	require.Equal(t, 1, f.done.failed)
}
