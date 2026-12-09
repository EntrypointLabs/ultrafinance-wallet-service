// Tests the signing gate, service and signers against Postgres 18 and fake Privy, EVM and Hyperliquid servers: gate
// refusals, till caps and code checks, one signature per leg across replicas, key rotation, a tampering signer, venue
// trade signatures and limits, and the signature record (one signed row each, refusals once per window, businesses see
// only their own). Each ends by checking the ledger nets to zero.

package signing

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	rhl "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/tradepolicy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// fakePrivy signs with local keys by wallet id and can fail or tamper on demand.
type fakePrivy struct {
	mu        sync.Mutex
	keys      map[string]*ecdsa.PrivateKey
	usedKeys  []string
	failFirst bool
	tamper    bool
	crash     bool
	refuse    bool
	// solanaSigned counts the Solana transactions Privy was asked to sign.
	solanaSigned int
	solKeys      map[string]sol.PrivateKey
	// slow is how long each signature takes, standing in for a Privy round trip.
	slow time.Duration
	// dropOthers makes Privy hand back a Solana transaction with only its own signature.
	dropOthers bool
}

// pause waits as long as slow says before a signature is made.
func (f *fakePrivy) pause() {
	f.mu.Lock()
	d := f.slow
	f.mu.Unlock()
	time.Sleep(d)
}

// EthSignTransaction rebuilds the EIP-1559 transaction from Privy's body and signs it.
func (f *fakePrivy) EthSignTransaction(_ context.Context, walletID, key string, body privy.EthTransaction) (string, error) {
	if err := f.record(key); err != nil {
		return "", err
	}
	gas, _ := hexutil.DecodeUint64(body.GasLimit)
	if f.tamper {
		gas++
	}
	n, _ := hexutil.DecodeUint64(body.Nonce)
	to := common.HexToAddress(body.To)
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID: big.NewInt(body.ChainID), Nonce: n, Gas: gas, To: &to,
		GasTipCap: hexutil.MustDecodeBig(body.MaxPriorityFeePerGas), GasFeeCap: hexutil.MustDecodeBig(body.MaxFeePerGas),
		Value: hexutil.MustDecodeBig(body.Value), Data: hexutil.MustDecode(body.Data),
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), f.keys[walletID])
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	crash := f.crash
	f.crash = false
	f.mu.Unlock()
	if crash {
		panic("process stopped after Privy signed")
	}
	raw, err := signed.MarshalBinary()
	return hexutil.Encode(raw), err
}

// EthSignTypedDataV4 hashes the typed data the EIP-712 way and signs it.
func (f *fakePrivy) EthSignTypedDataV4(_ context.Context, walletID, key string, td privy.TypedData) (string, error) {
	f.pause()
	if err := f.record(key); err != nil {
		return "", err
	}
	raw, _ := json.Marshal(map[string]any{"types": td.Types, "primaryType": td.PrimaryType, "domain": td.Domain, "message": td.Message})
	var at apitypes.TypedData
	if err := json.Unmarshal(raw, &at); err != nil {
		return "", err
	}
	hash, _, err := apitypes.TypedDataAndHash(at)
	if err != nil {
		return "", err
	}
	sig, err := crypto.Sign(hash, f.keys[walletID])
	if err != nil {
		return "", err
	}
	sig[64] += 27
	return hexutil.Encode(sig), nil
}

// SolanaSignTransaction counts the call and signs with the wallet's Solana key, or hands the transaction back as if signed when it has none.
func (f *fakePrivy) SolanaSignTransaction(_ context.Context, walletID, _, txBase64 string) (string, error) {
	f.pause()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.solanaSigned++
	key, ok := f.solKeys[walletID]
	if !ok {
		return txBase64, nil
	}
	raw, err := base64.StdEncoding.DecodeString(txBase64)
	if err != nil {
		return "", err
	}
	tx, err := sol.TransactionFromBytes(raw)
	if err != nil {
		return "", err
	}
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		return "", err
	}
	sig, err := key.Sign(msg)
	if err != nil {
		return "", err
	}
	tx.Signatures[0] = sig
	for i := 1; f.dropOthers && i < len(tx.Signatures); i++ {
		tx.Signatures[i] = sol.Signature{}
	}
	out, err := tx.MarshalBinary()
	return base64.StdEncoding.EncodeToString(out), err
}

// record notes the key used and, once, answers with a refusal when refuse is set or a server error when failFirst is set.
func (f *fakePrivy) record(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usedKeys = append(f.usedKeys, key)
	if f.refuse {
		f.refuse = false
		return &privy.APIError{StatusCode: http.StatusBadRequest, Message: "policy denied"}
	}
	if f.failFirst {
		f.failFirst = false
		return &privy.APIError{StatusCode: http.StatusBadGateway, Message: "upstream"}
	}
	return nil
}

// fakeEVM answers fee and gas questions and keeps every raw transaction sent.
type fakeEVM struct {
	mu   sync.Mutex
	sent [][]byte
}

// SuggestFees returns fixed EIP-1559 fees.
func (f *fakeEVM) SuggestFees(context.Context) (evm.FeeQuote, error) {
	return evm.FeeQuote{TipCap: big.NewInt(1_000_000), FeeCap: big.NewInt(3_000_000)}, nil
}

// EstimateGas returns a fixed gas limit.
func (f *fakeEVM) EstimateGas(context.Context, common.Address, common.Address, *big.Int, []byte) (uint64, error) {
	return 60_000, nil
}

// SendRawTransaction keeps the raw transaction and returns its hash.
func (f *fakeEVM) SendRawTransaction(_ context.Context, raw []byte) (common.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, raw)
	return crypto.Keccak256Hash(raw), nil
}

// fixture holds the shared test database and the rows every case builds on.
type fixture struct {
	t      *testing.T
	d      testdb.DB
	assets testdb.Assets
	staff  model.PlatformUser
	privy  *fakePrivy
	svc    *Service
	res    *model.PlatformWallet
}

// newFixture creates the database, the seeded chains and the service under test running as uf_app.
func newFixture(t *testing.T) *fixture {
	d := testdb.New(t)
	f := &fixture{t: t, d: d, assets: testdb.Seed(t, d.Admin), privy: &fakePrivy{keys: map[string]*ecdsa.PrivateKey{}, solKeys: map[string]sol.PrivateKey{}}}
	f.staff = testdb.PlatformUser(t, d.Admin, "engineer")
	f.svc = NewService(d.App.DB, NewGate(nil).RecordTo(NewRecorder(d.App.DB)), f.privy)
	return f
}

// records counts the signature records matching where, read as the superuser.
func (f *fixture) records(where string, args ...any) int {
	f.t.Helper()
	n, err := f.d.Admin.NewSelect().Table("signature_record").Where(where, args...).Count(context.Background())
	require.NoError(f.t, err)
	return int(n)
}

// insert writes a fixture row as the superuser and reads back database defaults.
func (f *fixture) insert(row any) {
	f.t.Helper()
	_, err := f.d.Admin.NewInsert().Model(row).Returning("*").Exec(context.Background())
	require.NoError(f.t, err)
}

// wallet creates an active Privy platform wallet with a fresh local key.
func (f *fixture) wallet(role, chain string) model.PlatformWallet {
	key, err := crypto.GenerateKey()
	require.NoError(f.t, err)
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	id := "pw-" + uuid.NewString()
	f.privy.keys[id] = key
	w := model.PlatformWallet{Role: role, ChainID: chain, Custody: "privy", Label: role, Address: &addr, PrivyWalletID: &id, Status: "active"}
	f.insert(&w)
	return w
}

// reserve returns the one active Safe reserve on Base, creating it the first time.
func (f *fixture) reserve() model.PlatformWallet {
	if f.res != nil {
		return *f.res
	}
	addr := strings.ToLower(common.BigToAddress(big.NewInt(time.Now().UnixNano())).Hex())
	w := model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "reserve", Address: &addr,
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr(uuid.NewString()), Status: "active",
	}
	f.insert(&w)
	f.res = &w
	return w
}

// rule gives a till a float rule with the given caps in base units.
func (f *fixture) rule(till, source model.PlatformWallet, assetID int, perTransfer, perDay int64) {
	r := model.TillFloatRule{
		TillWalletID: till.ID, ChainID: till.ChainID, AssetID: assetID, SourceWalletID: source.ID,
		LowWater: model.NewAmount(1), Target: model.NewAmount(100_000_000),
		MaxPerTransfer: ledger.Ptr(model.NewAmount(perTransfer)), MaxPerDay: ledger.Ptr(model.NewAmount(perDay)), ChangedBy: f.staff.ID,
	}
	f.insert(&r)
}

// platformMove creates a till_to_reserve movement and its first leg, and returns the leg.
func (f *fixture) platformMove(from, to model.PlatformWallet, assetID int, amount int64) model.MovementLeg {
	mv := model.Movement{
		Kind: "till_to_reserve", AssetID: assetID, Amount: model.NewAmount(amount), Route: "same_chain",
		FromPlatformWalletID: &from.ID, ToPlatformWalletID: &to.ID, IdempotencyKey: uuid.NewString(), Status: "queued",
	}
	f.insert(&mv)
	return f.leg(mv, from)
}

// leg adds attempt 1 of step 1 to a movement, sent by the given wallet.
func (f *fixture) leg(mv model.Movement, from model.PlatformWallet) model.MovementLeg {
	l := model.MovementLeg{MovementID: mv.ID, Seq: 1, ChainID: from.ChainID, Action: "transfer", SignerAddress: *from.Address}
	f.insert(&l)
	return l
}

// readLeg reads a leg back as the superuser.
func (f *fixture) readLeg(id uuid.UUID) model.MovementLeg {
	var l model.MovementLeg
	require.NoError(f.t, f.d.Admin.NewSelect().Model(&l).Where("id = ?", id).Scan(context.Background()))
	return l
}

// TestSigning covers the gate and the signing service end to end.
func TestSigning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	chain := &fakeEVM{}

	t.Run("evm transfer is signed, checked, recorded and sent with consecutive nonces", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		first := f.platformMove(till, res, f.assets.USDCBase, 5_000_000)
		hash, err := f.svc.SendEVMTransfer(ctx, first.ID, chain)
		require.NoError(t, err)
		got := f.readLeg(first.ID)
		require.Equal(t, "broadcast", got.Status)
		require.Equal(t, int64(0), *got.Nonce)
		require.Equal(t, hash, *got.TxHash)
		sent := new(types.Transaction)
		require.NoError(t, sent.UnmarshalBinary(chain.sent[len(chain.sent)-1]))
		want, _ := evm.ERC20TransferData(common.HexToAddress(*res.Address), big.NewInt(5_000_000))
		require.Equal(t, want, sent.Data())

		second := f.platformMove(till, res, f.assets.USDCBase, 5_000_000)
		_, err = f.svc.SendEVMTransfer(ctx, second.ID, chain)
		require.NoError(t, err)
		require.Equal(t, int64(1), *f.readLeg(second.ID).Nonce)

		third := f.platformMove(till, res, f.assets.USDCBase, 3_000_000)
		_, err = f.svc.SendEVMTransfer(ctx, third.ID, chain)
		require.ErrorIs(t, err, ErrOverDailyCap)
		require.Equal(t, "pending", f.readLeg(third.ID).Status)

		big := f.platformMove(till, res, f.assets.USDCBase, 11_000_000)
		_, err = f.svc.SendEVMTransfer(ctx, big.ID, chain)
		require.ErrorIs(t, err, ErrOverTransferCap)
	})

	t.Run("concurrent sends never pass the daily cap together", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		legs := []model.MovementLeg{f.platformMove(till, res, f.assets.USDCBase, 7_000_000), f.platformMove(till, res, f.assets.USDCBase, 7_000_000)}
		var wg sync.WaitGroup
		errs := make([]error, len(legs))
		for i, l := range legs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.svc.Prepare(ctx, l.ID)
			}()
		}
		wg.Wait()
		ok, capped := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrOverDailyCap):
				capped++
			}
		}
		require.Equal(t, 1, ok)
		require.Equal(t, 1, capped)
	})

	t.Run("a till with no float rule cannot send", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		_, err := f.svc.Prepare(ctx, f.platformMove(till, res, f.assets.USDCBase, 1).ID)
		require.ErrorIs(t, err, ErrNoFloatRule)
	})

	t.Run("a paused wallet and an open mismatch both stop signing", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		run := model.ReconciliationRun{Scope: "wallet", Status: "mismatch", FinishedAt: ledger.Ptr(time.Now())}
		f.insert(&run)
		f.insert(&model.ReconciliationResult{
			ReconciliationRunID: run.ID, LedgerAccountID: uuid.New(), ChainID: testdb.ChainBase,
			Address: *till.Address, AssetID: f.assets.USDCBase, LedgerBalance: model.NewAmount(1), OnchainBalance: model.NewAmount(2), Status: "mismatch",
		})
		_, err := f.svc.Prepare(ctx, f.platformMove(till, res, f.assets.USDCBase, 1).ID)
		require.ErrorIs(t, err, ErrReconciliationMismatch)

		other := f.wallet("till", testdb.ChainBase)
		f.rule(other, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		_, err = f.d.Admin.NewUpdate().Model((*model.PlatformWallet)(nil)).Set("status = 'paused'").Set("paused_reason = 'test'").
			Where("id = ?", other.ID).Exec(ctx)
		require.NoError(t, err)
		_, err = f.svc.Prepare(ctx, f.platformMove(other, res, f.assets.USDCBase, 1).ID)
		require.ErrorIs(t, err, ErrWalletNotActive)
	})

	t.Run("a reserve is never signed through Privy", func(t *testing.T) {
		res, till := f.reserve(), f.wallet("till", testdb.ChainBase)
		mv := model.Movement{
			Kind: "reserve_to_till", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1), Route: "same_chain",
			FromPlatformWalletID: &res.ID, ToPlatformWalletID: &till.ID, IdempotencyKey: uuid.NewString(), Status: "queued",
		}
		f.insert(&mv)
		_, err := f.svc.Prepare(ctx, f.leg(mv, res).ID)
		require.ErrorIs(t, err, ErrNotServerSigned)
	})

	t.Run("a privy server error is retried with a fresh key", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		f.privy.usedKeys, f.privy.failFirst = nil, true
		_, err := f.svc.SendEVMTransfer(ctx, l.ID, chain)
		require.NoError(t, err)
		require.Equal(t, []string{"sign-" + l.ID.String(), "sign-" + l.ID.String() + "-r1"}, f.privy.usedKeys)
	})

	t.Run("a signer that changes the transaction is refused and the leg fails", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		f.privy.tamper = true
		defer func() { f.privy.tamper = false }()
		_, err := f.svc.SendEVMTransfer(ctx, l.ID, chain)
		require.ErrorIs(t, err, evm.ErrTxMismatch)
		require.Equal(t, "failed", f.readLeg(l.ID).Status)
	})

	t.Run("a new attempt keeps the nonce when asked and drops the old leg", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		_, err := f.svc.SendEVMTransfer(ctx, l.ID, chain)
		require.NoError(t, err)
		next, err := f.svc.NewAttempt(ctx, l.ID, "stuck", true)
		require.NoError(t, err)
		require.Equal(t, int16(2), next.Attempt)
		require.Equal(t, *f.readLeg(l.ID).Nonce, *next.Nonce)
		require.Equal(t, "dropped", f.readLeg(l.ID).Status)
		again, err := f.svc.NewAttempt(ctx, l.ID, "stuck", true)
		require.NoError(t, err)
		require.Equal(t, next.ID, again.ID)
	})

	t.Run("five replicas sending the same leg produce one signature and one broadcast", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		f.privy.mu.Lock()
		f.privy.usedKeys = nil
		f.privy.mu.Unlock()
		sentBefore := len(chain.sent)
		const replicas = 5
		errs := make([]error, replicas)
		var wg sync.WaitGroup
		for i := range replicas {
			replica := NewService(f.d.App.DB, NewGate(nil), f.privy)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = replica.SendEVMTransfer(ctx, l.ID, chain)
			}()
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
				continue
			}
			require.True(t, errors.Is(err, ErrLegBusy) || errors.Is(err, ErrAlreadySent), err)
		}
		require.Equal(t, 1, ok)
		require.Len(t, f.privy.usedKeys, 1)
		require.Equal(t, sentBefore+1, len(chain.sent))
		require.Equal(t, "broadcast", f.readLeg(l.ID).Status)
	})

	t.Run("a requested or cancelled movement is never signed, even when cancelled after the claim", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		setStatus := func(id uuid.UUID, status string) {
			_, err := f.d.Admin.NewUpdate().Table("movement").Set("status = ?", status).Where("id = ?", id).Exec(ctx)
			require.NoError(t, err)
		}
		setStatus(l.MovementID, "requested")
		_, err := f.svc.Prepare(ctx, l.ID)
		require.ErrorIs(t, err, ErrMovementClosed)
		setStatus(l.MovementID, "cancelled")
		_, err = f.svc.Prepare(ctx, l.ID)
		require.ErrorIs(t, err, ErrMovementClosed)

		late := f.platformMove(till, res, f.assets.USDCBase, 1)
		p, err := f.svc.Prepare(ctx, late.ID)
		require.NoError(t, err)
		setStatus(late.MovementID, "cancelled")
		require.ErrorIs(t, f.svc.MarkBroadcast(ctx, p, "0xabc"), ErrMovementClosed)
		require.Equal(t, "signing", f.readLeg(late.ID).Status)
	})

	t.Run("a lapsed claim is taken over and the old replica can no longer send", func(t *testing.T) {
		till, res := f.wallet("till", testdb.ChainBase), f.reserve()
		f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)
		l := f.platformMove(till, res, f.assets.USDCBase, 1)
		first, err := f.svc.Prepare(ctx, l.ID)
		require.NoError(t, err)
		_, err = f.svc.Prepare(ctx, l.ID)
		require.ErrorIs(t, err, ErrLegBusy)
		_, err = f.d.Admin.NewUpdate().Table("movement_leg").Set("updated_at = now() - interval '10 minutes'").Where("id = ?", l.ID).Exec(ctx)
		require.NoError(t, err)
		second, err := f.svc.Prepare(ctx, l.ID)
		require.NoError(t, err)
		require.Equal(t, *first.Leg.Nonce, *second.Leg.Nonce)
		require.ErrorIs(t, f.svc.MarkBroadcast(ctx, first, "0xold"), ErrLostClaim)
		require.NoError(t, f.svc.MarkBroadcast(ctx, second, "0xnew"))
		require.Equal(t, "0xnew", *f.readLeg(l.ID).TxHash)
	})

	t.Run("business sends: hypercore funding, paused app and an unready payout destination", func(t *testing.T) {
		businessCases(t, f)
	})

	testdb.LedgerBalanced(t, f.d)
}

// businessCases runs the movements that belong to a business: a HyperCore funding, a paused app and a payout.
func businessCases(t *testing.T, f *fixture) {
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	customer := testdb.Customer(t, f.d.Admin, app)
	hcTill, res := f.wallet("till", testdb.ChainHyperCore), f.reserve()
	f.rule(hcTill, res, f.assets.USDCHyperCore, 1_000_000_000, 5_000_000_000)

	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr}
	f.insert(&va)

	fund := func() model.MovementLeg {
		mv := model.Movement{
			AppID: &app.AppID, CustomerID: &customer.ID, Kind: "fund_customer", AssetID: f.assets.USDCHyperCore,
			Amount: model.NewAmount(2_500_000), Route: "hypercore_action", FromPlatformWalletID: &hcTill.ID,
			ToVenueAccountID: &va.ID, IdempotencyKey: uuid.NewString(), Status: "in_progress",
		}
		f.insert(&mv)
		l := model.MovementLeg{MovementID: mv.ID, Seq: 1, ChainID: testdb.ChainHyperCore, Action: "hypercore_send", SignerAddress: *hcTill.Address}
		f.insert(&l)
		return l
	}

	hc, bodies := newHyperCore(t)
	l := fund()
	ref, err := f.svc.SendHyperCoreUSD(ctx, l.ID, hc)
	require.NoError(t, err)
	got := f.readLeg(l.ID)
	require.Equal(t, "broadcast", got.Status)
	require.Equal(t, HyperCoreRef(*hcTill.Address, *got.Nonce), ref)
	require.Len(t, *bodies, 1)
	action := (*bodies)[0]["action"].(map[string]any)
	require.Equal(t, "2.5", action["amount"])
	require.Equal(t, addr, strings.ToLower(action["destination"].(string)))
	var status string
	require.NoError(t, f.d.Admin.NewSelect().Table("provider_call").Column("status").
		Where("app_id = ?", app.AppID).Where("idempotency_key = ?", "sign-"+l.ID.String()).Scan(ctx, &status))
	require.Equal(t, "succeeded", status)

	_, err = f.d.Admin.NewUpdate().Table("app").Set("signing_paused_at = now()").Set("signing_paused_actor_type = 'system'").
		Set("signing_paused_reason = 'test'").Where("app_id = ?", app.AppID).Exec(ctx)
	require.NoError(t, err)
	_, err = f.svc.Prepare(ctx, fund().ID)
	require.ErrorIs(t, err, ErrSigningPaused)
	_, err = f.d.Admin.NewUpdate().Table("app").Set("signing_paused_at = null").Set("signing_paused_actor_type = null").
		Set("signing_paused_reason = null").Where("app_id = ?", app.AppID).Exec(ctx)
	require.NoError(t, err)

	baseTill := f.wallet("till", testdb.ChainBase)
	f.rule(baseTill, res, f.assets.USDCBase, 10_000_000, 12_000_000)
	owner := testdb.ConsoleUser(t, f.d.Admin)
	dest := model.PayoutDestination{
		AppID: app.AppID, Kind: "usdc", Label: "ops", ChainID: ledger.Ptr(testdb.ChainBase),
		Address: ledger.Ptr(strings.ToLower(common.BigToAddress(big.NewInt(42)).Hex())), Status: "pending", RequestedBy: owner.ID,
	}
	f.insert(&dest)
	payout := model.Payout{
		AppID: app.AppID, PayoutDestinationID: dest.ID, Source: "treasury", AssetID: f.assets.USDCBase,
		Amount: model.NewAmount(1), IdempotencyKey: uuid.NewString(), RequestedBy: owner.ID,
	}
	f.insert(&payout)
	mv := model.Movement{
		AppID: &app.AppID, Kind: "business_payout", AssetID: f.assets.USDCBase, Amount: model.NewAmount(1),
		Route: "same_chain", FromPlatformWalletID: &baseTill.ID, ToPayoutDestinationID: &dest.ID, PayoutID: &payout.ID, IdempotencyKey: uuid.NewString(), Status: "queued",
	}
	f.insert(&mv)
	_, err = f.svc.Prepare(ctx, f.leg(mv, baseTill).ID)
	require.ErrorIs(t, err, ErrDestinationNotReady)
}

// newHyperCore starts a stand-in Hyperliquid server that accepts every /exchange call and returns a client for it.
func newHyperCore(t *testing.T) (*hyperliquid.Client, *[]map[string]any) {
	var mu sync.Mutex
	bodies := &[]map[string]any{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		*bodies = append(*bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"ok","response":{"type":"default"}}`))
	}))
	t.Cleanup(srv.Close)
	host := strings.Split(strings.TrimPrefix(srv.URL, "https://"), ":")[0]
	cfg := hyperliquid.Config{
		APIURL: srv.URL, MainnetHosts: []string{"api.hyperliquid.xyz"}, TestnetHosts: []string{host},
		MaxSlippage: 0.03, MaxResponseBytes: 1 << 20, CandleInterval: "1m", CandleLookback: time.Hour,
	}
	c, err := hyperliquid.New(cfg, venue.HTTP{Base: srv.Client().Transport, Timeout: 5 * time.Second}, nil, zap.NewNop())
	require.NoError(t, err)
	return c, bodies
}

// approveRPC is a fake EVM node that also answers the allowance read and the pending nonce.
type approveRPC struct {
	fakeEVM
	allowance *big.Int
	pending   uint64
}

// Call returns the stored allowance as a 32-byte word.
func (a *approveRPC) Call(context.Context, common.Address, []byte, *big.Int) ([]byte, error) {
	return common.LeftPadBytes(a.allowance.Bytes(), 32), nil
}

// PendingNonce returns the stored pending count.
func (a *approveRPC) PendingNonce(context.Context, common.Address) (uint64, error) {
	return a.pending, nil
}

// TestAddressSignerAndCCTPApproval checks the address signer refuses strangers and the approval is sent once, at the chain's nonce.
func TestAddressSignerAndCCTPApproval(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	addrs, ok := cctp.AddressesFor(cctp.Testnet)
	require.True(t, ok)
	signer := NewAddressSigner(f.d.App.DB, f.privy).WithTills(TillRules{Addrs: addrs})
	_, err := signer.SignTransaction(ctx, common.HexToAddress("0x9999999999999999999999999999999999999999"), types.NewTx(&types.DynamicFeeTx{}))
	require.ErrorIs(t, err, ErrNotServerSigned)

	till := f.wallet("till", testdb.ChainBase)
	var chain model.Chain
	require.NoError(t, f.d.Admin.NewSelect().Model(&chain).Where("id = ?", testdb.ChainBase).Scan(ctx))
	var usdc model.Asset
	require.NoError(t, f.d.Admin.NewSelect().Model(&usdc).Where("id = ?", f.assets.USDCBase).Scan(ctx))
	messenger := addrs.TokenMessengerV2
	rpc := &approveRPC{allowance: big.NewInt(0), pending: 3}
	approver := NewCCTPApprover(map[string]ApproveRPC{testdb.ChainBase: rpc}, signer, messenger)
	approve := func() error {
		return f.d.Platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return approver.ApproveCCTP(ctx, tx, chain, till, *usdc.ContractAddress)
		})
	}

	require.NoError(t, approve())
	require.Len(t, rpc.sent, 1)
	var sent types.Transaction
	require.NoError(t, sent.UnmarshalBinary(rpc.sent[0]))
	require.Equal(t, uint64(3), sent.Nonce())
	require.Equal(t, strings.ToLower(*usdc.ContractAddress), strings.ToLower(sent.To().Hex()))
	want, err := cctp.ApproveCalldata(messenger, privy.MaxUint256)
	require.NoError(t, err)
	require.Equal(t, want, sent.Data())
	from, err := types.Sender(types.LatestSignerForChainID(sent.ChainId()), &sent)
	require.NoError(t, err)
	require.Equal(t, *till.Address, strings.ToLower(from.Hex()))

	rpc.allowance = privy.MaxUint256
	require.NoError(t, approve())
	require.Len(t, rpc.sent, 1)
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'approve' and outcome = 'signed' and chain_id = ?", *till.Address, testdb.ChainBase))
	require.Equal(t, 1, f.records("wallet_address = ? and outcome = 'attempted'", *till.Address))

	other := chain
	other.ID = "nowhere"
	err = f.d.Platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return approver.ApproveCCTP(ctx, tx, other, till, *usdc.ContractAddress)
	})
	require.ErrorIs(t, err, ErrNoChainRPC)
}

// TestAddressSignerCustomerWallets checks a customer's wallet signs nothing here but the usdSend of its own customer_return to the live HyperCore till it names, for its exact amount.
func TestAddressSignerCustomerWallets(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	signer := NewAddressSigner(f.d.App.DB, f.privy)
	hl, _ := newHyperCore(t)
	app := testdb.App(t, f.d.Admin)
	customer := testdb.Customer(t, f.d.Admin, app)
	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	f.privy.mu.Lock()
	f.privy.keys[cw.PrivyWalletID] = key
	f.privy.mu.Unlock()
	till := f.wallet("till", testdb.ChainHyperCore)
	otherTill := f.wallet("till", testdb.ChainHyperCore)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr}
	f.insert(&va)
	usdcHC, err := store.USDC(ctx, f.d.Admin, testdb.ChainHyperCore)
	require.NoError(t, err)
	one, err := model.ParseUnits("1", usdcHC.Decimals)
	require.NoError(t, err)
	back := func(kind string, to model.PlatformWallet) context.Context {
		mv := model.Movement{
			AppID: &app.AppID, CustomerID: &customer.ID, Kind: kind, AssetID: f.assets.USDCHyperCore, Amount: one, Route: "hypercore_action",
			FromVenueAccountID: &va.ID, ToPlatformWalletID: &to.ID, IdempotencyKey: uuid.NewString(), Status: "in_progress",
		}
		f.insert(&mv)
		l := model.MovementLeg{MovementID: mv.ID, Seq: 1, ChainID: testdb.ChainHyperCore, Action: "hypercore_send", SignerAddress: addr}
		f.insert(&l)
		return ForMovement(ctx, mv, l)
	}
	ret := back("customer_return", till)
	nonce := time.Now().UnixMilli()
	sendFor := func(ctx context.Context, dest, amount string) error {
		a, err := hl.UsdSend(addr, dest, amount, nonce)
		require.NoError(t, err)
		td, err := a.TypedData()
		require.NoError(t, err)
		_, err = signer.SignTypedData(ctx, addr, td)
		return err
	}
	send := func(dest string) error { return sendFor(ret, dest, "1") }
	require.NoError(t, send(*till.Address), "usdSend of its customer_return to our live HyperCore till is the one thing a customer wallet signs here")
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'usd_send' and outcome = 'signed' and wallet_kind = 'customer' and customer_id = ? and app_id = ?", addr, customer.ID, app.AppID))
	require.ErrorIs(t, sendFor(ctx, *till.Address, "1"), ErrCustomerSignature, "a usdSend with no movement")
	require.ErrorIs(t, sendFor(back("fund_customer", till), *till.Address, "1"), ErrCustomerSignature, "only a customer_return")
	require.ErrorIs(t, sendFor(ret, *till.Address, "2"), ErrTillAmount, "the movement's amount and no other")
	require.ErrorIs(t, send(*otherTill.Address), ErrCustomerSignature, "another live till is not the movement's till")
	require.ErrorIs(t, send("0x9999999999999999999999999999999999999999"), ErrCustomerSignature)
	baseTill := f.wallet("till", testdb.ChainBase)
	require.ErrorIs(t, sendFor(back("customer_return", baseTill), *baseTill.Address, "1"), ErrCustomerSignature, "only a HyperCore till")

	trade, err := hl.TradeAction(packTrade(t, "order", 1), nonce, time.Now())
	require.NoError(t, err)
	_, err = signer.SignTypedData(ctx, addr, trade.TypedData)
	require.ErrorIs(t, err, ErrCustomerSignature, "trading messages go only through the trade signer")
	vault, err := json.Marshal(map[string]any{"primaryType": "Agent", "types": map[string]any{}, "domain": map[string]any{}, "message": map[string]any{"source": "b"}})
	require.NoError(t, err)
	_, err = signer.SignTypedData(ctx, addr, vault)
	require.ErrorIs(t, err, ErrCustomerSignature)

	_, err = signer.SignTransaction(ctx, common.HexToAddress(addr), types.NewTx(&types.DynamicFeeTx{}))
	require.ErrorIs(t, err, ErrCustomerSignature)
	_, err = signer.Solana().SignTransaction(ctx, addr, []byte{1})
	require.ErrorIs(t, err, ErrCustomerSignature)

	_, err = f.d.Admin.NewUpdate().Model((*model.PlatformWallet)(nil)).Set("status = 'paused'").Set("paused_reason = 'test'").Where("id = ?", till.ID).Exec(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, send(*till.Address), ErrCustomerSignature, "a paused till is not a place to return money to")
	require.Equal(t, 4, f.records("wallet_address = ? and outcome = 'refused' and reason_code = 'customer_signature'", addr),
		"one refusal per purpose in the window: usd_send, trade, evm_call and solana_tx")

	mine, err := ListRecords(ctx, f.d.App.DB, RecordFilter{AppID: &app.AppID, Outcome: OutcomeRefused}, store.Page{Limit: 3})
	require.NoError(t, err)
	require.Len(t, mine, 4, "one page plus the row that says there is another")
	next, err := ListRecords(ctx, f.d.App.DB, RecordFilter{AppID: &app.AppID, Outcome: OutcomeRefused}, store.Page{Limit: 3, After: mine[2].ID})
	require.NoError(t, err)
	require.Len(t, next, 2, "the four customer_signature refusals and the one till_amount refusal")
	other := testdb.App(t, f.d.Admin)
	none, err := ListRecords(ctx, f.d.App.DB, RecordFilter{AppID: &other.AppID}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, none, "a business sees only its own records")
}

// testWire is one order in the shape Hyperliquid reads it.
type testWire struct {
	Asset      int            `msgpack:"a"`
	IsBuy      bool           `msgpack:"b"`
	Price      string         `msgpack:"p"`
	Size       string         `msgpack:"s"`
	ReduceOnly bool           `msgpack:"r"`
	OrderType  map[string]any `msgpack:"t"`
}

// limitOrder is a resting limit order of size 1 on asset at price.
func limitOrder(asset int, isBuy bool, price string) testWire {
	return testWire{Asset: asset, IsBuy: isBuy, Price: price, Size: "1", OrderType: map[string]any{"limit": map[string]any{"tif": "Gtc"}}}
}

// triggerOrder is a stop or take-profit order of size 1 on asset with its limit price and trigger.
func triggerOrder(asset int, isBuy, reduceOnly bool, price, trigger, kind string) testWire {
	return testWire{
		Asset: asset, IsBuy: isBuy, Price: price, Size: "1", ReduceOnly: reduceOnly,
		OrderType: map[string]any{"trigger": map[string]any{"isMarket": true, "triggerPx": trigger, "tpsl": kind}},
	}
}

// packOrders packs an order action of the given orders.
func packOrders(t *testing.T, orders ...testWire) []byte {
	t.Helper()
	b, err := rhl.PackAction(map[string]any{"type": "order", "orders": orders, "grouping": "na"})
	require.NoError(t, err)
	return b
}

// packLeverage packs an updateLeverage action on asset.
func packLeverage(t *testing.T, asset, leverage int) []byte {
	t.Helper()
	b, err := rhl.PackAction(map[string]any{"type": "updateLeverage", "asset": asset, "isCross": true, "leverage": leverage})
	require.NoError(t, err)
	return b
}

// packTrade packs a trading action of the given type near the fake mid of 100, with n telling two otherwise equal actions apart.
func packTrade(t *testing.T, typ string, n int) []byte {
	t.Helper()
	switch typ {
	case "order":
		return packOrders(t, limitOrder(0, true, strconv.Itoa(100+n)))
	case "cancel":
		b, err := rhl.PackAction(map[string]any{"type": "cancel", "cancels": []map[string]any{{"a": 0, "o": n}}})
		require.NoError(t, err)
		return b
	}
	b, err := rhl.PackAction(map[string]any{"type": typ, "n": n})
	require.NoError(t, err)
	return b
}

// fakeMarkets is a stand-in for Hyperliquid's market list, account leverage and resting orders.
type fakeMarkets struct {
	mu       sync.Mutex
	markets  []hyperliquid.PerpMarket
	leverage int
	orders   map[string]hyperliquid.RestingOrder
	err      error
}

// PerpDexs returns Hyperliquid's own exchange and the builder exchange xyz at index 1, or the canned error.
func (f *fakeMarkets) PerpDexs(context.Context) ([]hyperliquid.PerpDex, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []hyperliquid.PerpDex{{Index: 0}, {Index: 1, Name: "xyz"}}, f.err
}

// PerpMarkets returns the canned markets of one exchange or error.
func (f *fakeMarkets) PerpMarkets(_ context.Context, dex hyperliquid.PerpDex) ([]hyperliquid.PerpMarket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hyperliquid.PerpMarket
	for _, m := range f.markets {
		if hyperliquid.PerpDexIndex(m.Asset) == dex.Index {
			out = append(out, m)
		}
	}
	return out, f.err
}

// ActiveLeverage returns the canned leverage or error.
func (f *fakeMarkets) ActiveLeverage(context.Context, string, string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leverage, f.err
}

// OrderStatus returns the canned order named by oid, not open when there is none.
func (f *fakeMarkets) OrderStatus(_ context.Context, _, oid string) (hyperliquid.RestingOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orders[oid], f.err
}

// newMarkets returns fake markets: asset 0 BTC (venue cap 50, mid 100), 1 ETH (cap 25, mid 2000), 2 OLD, delisted,
// and the builder perpetual xyz:TSLA (asset 110001, cap 10, mid 400).
func newMarkets() *fakeMarkets {
	return &fakeMarkets{leverage: 3, markets: []hyperliquid.PerpMarket{
		{Asset: 0, Name: "BTC", MaxLeverage: 50, Mid: decimal.NewFromInt(100)},
		{Asset: 1, Name: "ETH", MaxLeverage: 25, Mid: decimal.NewFromInt(2000)},
		{Asset: 2, Name: "OLD", MaxLeverage: 3, Delisted: true, Mid: decimal.NewFromInt(1)},
		{Asset: 110_001, Name: "xyz:TSLA", MaxLeverage: 10, Mid: decimal.NewFromInt(400)},
	}}
}

// enablePerps approves and switches on perps for app with an optional leverage ceiling of ours.
func (f *fixture) enablePerps(app model.App, ceiling any) {
	f.enableProduct(app, "perps", ceiling)
}

// enableProduct approves and switches on product for app with an optional leverage ceiling of ours.
func (f *fixture) enableProduct(app model.App, product string, ceiling any) {
	f.t.Helper()
	ctx := context.Background()
	_, err := f.d.Admin.ExecContext(ctx, `insert into app_capability (app_id, capability, platform_status, max_leverage_ceiling, decided_at, decided_by)
		values (?, ?, 'active', ?, now(), ?)
		on conflict (app_id, capability) do update set platform_status = 'active', max_leverage_ceiling = excluded.max_leverage_ceiling`, app.AppID, product, ceiling, f.staff.ID)
	require.NoError(f.t, err)
	_, err = f.d.Admin.ExecContext(ctx, `insert into app_product (app_id, product, enabled, enabled_at) values (?, ?, true, now())
		on conflict (app_id, product) do update set enabled = true, enabled_at = now()`, app.AppID, product)
	require.NoError(f.t, err)
}

// listMarket lists symbol on Hyperliquid perps with our status and cap, and sets app's switch and cap for it.
func (f *fixture) listMarket(app model.App, symbol, status string, venueMax any, enabled bool, appMax any) {
	f.listVenueMarket(app, "hyperliquid", "perps", symbol, status, venueMax, enabled, appMax)
}

// listVenueMarket lists symbol on a venue's product with our status and cap, and sets app's switch and cap for it.
func (f *fixture) listVenueMarket(app model.App, venue, product, symbol, status string, venueMax any, enabled bool, appMax any) {
	f.t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	err := f.d.Admin.NewRaw(`insert into market (venue, product, symbol, status, venue_max_leverage) values (?, ?, ?, ?, ?)
		on conflict (venue, product, symbol) do update set status = excluded.status, venue_max_leverage = excluded.venue_max_leverage
		returning id`, venue, product, symbol, status, venueMax).Scan(ctx, &id)
	require.NoError(f.t, err)
	_, err = f.d.Admin.ExecContext(ctx, `insert into app_market (app_id, market_id, product, enabled, max_leverage) values (?, ?, ?, ?, ?)
		on conflict (app_id, market_id) do update set enabled = excluded.enabled, max_leverage = excluded.max_leverage`, app.AppID, id, product, enabled, appMax)
	require.NoError(f.t, err)
}

// tradeLimits returns the trading rules over markets with a rate store that replicas may share.
func (f *fixture) tradeLimits(markets Markets, rates middleware.RateLimitStore) *TradeLimits {
	return NewTradeLimits(f.d.App.DB, markets, rates, TradeLimitsConfig{})
}

// downRates is a signing rate store that always fails, as when the business Redis and Postgres are both down.
type downRates struct{}

// Take fails every time, the way the shared store does when neither Redis nor Postgres answers.
func (downRates) Take(context.Context, string, float64, int) (time.Duration, error) {
	return 0, errors.New("redis and postgres are down")
}

// TestTradeSigner checks the customer's wallet signs only trading actions, once per nonce, and only while the business and customer are live.
func TestTradeSigner(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hl, _ := newHyperCore(t)
	app := testdb.App(t, f.d.Admin)
	f.enablePerps(app, nil)
	f.listMarket(app, "BTC", "listed", nil, true, nil)
	rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
	signer := NewTradeSigner(f.d.App.DB, f.privy, hl, f.tradeLimits(newMarkets(), rates), nil)

	customerWith := func() (model.Customer, string) {
		customer := testdb.Customer(t, f.d.Admin, app)
		key, _ := crypto.GenerateKey()
		addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
		cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
		f.insert(&cw)
		f.privy.mu.Lock()
		f.privy.keys[cw.PrivyWalletID] = key
		f.privy.mu.Unlock()
		f.insert(&model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr})
		return customer, addr
	}
	privyCalls := func() int {
		f.privy.mu.Lock()
		defer f.privy.mu.Unlock()
		return len(f.privy.usedKeys)
	}

	t.Run("signs an order with the customer's wallet and replays it for the same nonce", func(t *testing.T) {
		customer, addr := customerWith()
		req := TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()}
		before := privyCalls()
		got, err := signer.Sign(ctx, req)
		require.NoError(t, err)
		require.Equal(t, addr, got.Account)
		require.Equal(t, "order", got.Type)
		action, err := hl.TradeAction(req.Action, req.Nonce, time.Now())
		require.NoError(t, err)
		raw := append(hexutil.MustDecode(got.Signature.R), hexutil.MustDecode(got.Signature.S)...)
		raw = append(raw, byte(got.Signature.V))
		require.NoError(t, checkTypedDataSigner(action.TypedData, raw, addr))
		again, err := signer.Sign(ctx, req)
		require.NoError(t, err)
		require.Equal(t, got, again)
		require.Equal(t, before+1, privyCalls())
		var status string
		require.NoError(t, f.d.Admin.NewSelect().Table("provider_call").Column("status").
			Where("app_id = ?", app.AppID).Where("operation = ?", opSignTrade).Where("idempotency_key like ?", "hl_trade_"+customer.ID.String()+"%").Scan(ctx, &status))
		require.Equal(t, "succeeded", status)

		req.Action = packTrade(t, "order", 2)
		_, err = signer.Sign(ctx, req)
		require.ErrorIs(t, err, providercall.ErrKeyReused)
		require.Equal(t, before+1, privyCalls())
	})

	t.Run("a failing signing rate store refuses with 503 and never signs", func(t *testing.T) {
		customer, _ := customerWith()
		down := NewTradeSigner(f.d.App.DB, f.privy, hl, f.tradeLimits(newMarkets(), downRates{}), nil)
		req := TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()}
		before := privyCalls()
		_, signErr := down.Sign(ctx, req)
		require.ErrorIs(t, signErr, ErrRateStoreUnavailable)
		require.Equal(t, before, privyCalls(), "Privy is never asked to sign")
		n, err := f.d.Admin.NewSelect().Table("provider_call").Where("idempotency_key like ?", "hl_trade_"+customer.ID.String()+"%").Count(ctx)
		require.NoError(t, err)
		require.Zero(t, n, "no signing intent is recorded")
		var he *httperror.Error
		require.ErrorAs(t, tradeError(signErr), &he)
		require.Equal(t, http.StatusServiceUnavailable, he.Status)
		require.Equal(t, "unavailable", he.Code)
	})

	t.Run("replicas signing the same nonce at once call Privy once", func(t *testing.T) {
		customer, _ := customerWith()
		req := TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, "cancel", 7), Nonce: time.Now().UnixMilli()}
		before := privyCalls()
		var wg sync.WaitGroup
		sigs := make(chan TradeSignature, 8)
		for range 8 {
			replica := NewTradeSigner(f.d.App.DB, f.privy, hl, f.tradeLimits(newMarkets(), rates), nil)
			wg.Go(func() {
				got, err := replica.Sign(ctx, req)
				assert.NoError(t, err)
				sigs <- got
			})
		}
		wg.Wait()
		close(sigs)
		first := <-sigs
		for got := range sigs {
			require.Equal(t, first, got)
		}
		require.Equal(t, before+1, privyCalls())
		require.Equal(t, 1, f.records("customer_id = ? and purpose = 'trade' and outcome = 'signed' and provider_call_id is not null", customer.ID))
		require.Equal(t, 1, f.records("customer_id = ? and outcome = 'attempted'", customer.ID))
	})

	t.Run("refuses anything that is not a trade, before asking Privy", func(t *testing.T) {
		customer, _ := customerWith()
		before := privyCalls()
		for _, typ := range []string{"withdraw3", "usdSend", "vaultTransfer", "subAccountTransfer", "approveAgent"} {
			_, err := signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, typ, 1), Nonce: time.Now().UnixMilli()})
			require.ErrorIs(t, err, hyperliquid.ErrNotTradeAction, typ)
		}
		require.Equal(t, before, privyCalls())
		require.Equal(t, 1, f.records("customer_id = ? and outcome = 'refused' and reason_code = 'not_trade_action'", customer.ID),
			"refusals are kept once per window")
	})

	t.Run("refuses an account reconciliation found out of step", func(t *testing.T) {
		customer, addr := customerWith()
		run := model.ReconciliationRun{Scope: "app", Status: "mismatch", FinishedAt: ledger.Ptr(time.Now())}
		f.insert(&run)
		f.insert(&model.ReconciliationResult{
			ReconciliationRunID: run.ID, LedgerAccountID: uuid.New(), ChainID: testdb.ChainHyperCore,
			Address: addr, AssetID: f.assets.USDCHyperCore, LedgerBalance: model.NewAmount(1), OnchainBalance: model.NewAmount(2), Status: "mismatch",
		})
		before := privyCalls()
		_, err := signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()})
		require.ErrorIs(t, err, ErrReconciliationMismatch)
		require.Equal(t, before, privyCalls())
	})

	t.Run("refuses a paused business, a blocked customer and a customer with no account", func(t *testing.T) {
		blocked, _ := customerWith()
		_, err := f.d.Admin.NewUpdate().Table("customer").Set("risk_state = 'blocked'").Where("id = ?", blocked.ID).Exec(ctx)
		require.NoError(t, err)
		_, err = signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: blocked.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()})
		require.ErrorIs(t, err, ErrCustomerNotActive)

		bare := testdb.Customer(t, f.d.Admin, app)
		_, err = signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: bare.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()})
		require.ErrorIs(t, err, ErrNoTradingAccount)

		other := testdb.App(t, f.d.Admin)
		f.enablePerps(other, nil)
		f.listMarket(other, "BTC", "listed", nil, true, nil)
		customer, _ := customerWith()
		_, err = signer.Sign(ctx, TradeRequest{AppID: other.AppID, CustomerID: customer.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()})
		require.ErrorIs(t, err, ErrNoTradingAccount)

		_, err = f.d.Admin.NewUpdate().Table("app").Set("signing_paused_at = now()").Set("signing_paused_actor_type = 'system'").
			Set("signing_paused_reason = 'test'").Where("app_id = ?", app.AppID).Exec(ctx)
		require.NoError(t, err)
		_, err = signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packTrade(t, "order", 1), Nonce: time.Now().UnixMilli()})
		require.ErrorIs(t, err, ErrSigningPaused)
	})

	t.Run("the route needs the hyperliquid:sign scope and maps refusals", func(t *testing.T) {
		routing, engine := internalEngine(t, TradeModule(signer))
		call := func(scopes ...string) int {
			token, err := routing.ServiceTokenWithScopes("wallet", scopes...)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/apps/1/customers/"+uuid.NewString()+"/hyperliquid/sign", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			return w.Code
		}
		require.Equal(t, http.StatusForbidden, call(httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite), "wallet:write alone may not have trades signed")
		require.Equal(t, http.StatusBadRequest, call(httpapi.ScopeInternalRead, httpapi.ScopeHyperliquidSign), "with the scope the request reaches the handler")

		customer, addr := customerWith()
		lookup := func(address string, scopes ...string) (int, string) {
			token, err := routing.ServiceTokenWithScopes("wallet", scopes...)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/hyperliquid/accounts/"+address, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			return w.Code, w.Body.String()
		}
		code, _ := lookup(addr, httpapi.ScopeInternalRead)
		require.Equal(t, http.StatusForbidden, code, "the account lookup needs the hyperliquid:sign scope too")
		code, body := lookup(common.HexToAddress(addr).Hex(), httpapi.ScopeInternalRead, httpapi.ScopeHyperliquidSign)
		require.Equal(t, http.StatusOK, code)
		require.JSONEq(t, fmt.Sprintf(`{"app_id":%d,"customer_id":%q}`, app.AppID, customer.ID), body, "found whatever the address's case")
		code, _ = lookup(common.BigToAddress(big.NewInt(7)).Hex(), httpapi.ScopeInternalRead, httpapi.ScopeHyperliquidSign)
		require.Equal(t, http.StatusNotFound, code)
		code, _ = lookup("not-an-address", httpapi.ScopeInternalRead, httpapi.ScopeHyperliquidSign)
		require.Equal(t, http.StatusNotFound, code)

		cases := map[error]int{
			hyperliquid.ErrNotTradeAction: http.StatusUnprocessableEntity,
			hyperliquid.ErrBadTradeNonce:  http.StatusUnprocessableEntity,
			providercall.ErrKeyReused:     http.StatusConflict,
			ErrSigningPaused:              http.StatusLocked,
			ErrCustomerNotActive:          http.StatusLocked,
			ErrReconciliationMismatch:     http.StatusLocked,
			ErrNoTradingAccount:           http.StatusNotFound,
			ErrTradeRefused:               http.StatusUnprocessableEntity,
			ErrMarketDataUnavailable:      http.StatusServiceUnavailable,
			RateLimitedError{Wait: 1}:     http.StatusTooManyRequests,
			BuilderFeeMismatchError{}:     http.StatusUnprocessableEntity,
		}
		for cause, status := range cases {
			var he *httperror.Error
			require.ErrorAs(t, tradeError(cause), &he, cause.Error())
			require.Equal(t, status, he.Status, cause.Error())
		}
		codes := map[error]string{
			ErrSigningPaused:          CodeSigningPaused,
			ErrCustomerNotActive:      CodeCustomerInactive,
			ErrReconciliationMismatch: CodeSigningRefused,
			ErrBuilderMissing:         CodeBuilderMissing,
			LimitError{Code: CodeOrderAboveCap, Detail: "the order moves 9 USDC"}: CodeOrderAboveCap,
			fmt.Errorf("%w: BTC is delisted", ErrTradeRefused):                    CodeTradeRefused,
			ErrMarketDataUnavailable:                                              CodeMarketDataUnavailable,
		}
		for cause, code := range codes {
			var coded *httperror.Error
			require.ErrorAs(t, tradeError(cause), &coded, cause.Error())
			require.Equal(t, code, coded.Code, cause.Error())
			require.NotContains(t, coded.Message, "signing: ", cause.Error())
			require.Equal(t, coded.Status >= http.StatusInternalServerError, coded.Public, cause.Error())
			require.Equal(t, coded.Status < http.StatusInternalServerError, coded.Transient, cause.Error())
		}
		for _, cause := range []error{hyperliquid.ErrNotTradeAction, hyperliquid.ErrBadTradeNonce, providercall.ErrKeyReused, ErrNoTradingAccount} {
			var final *httperror.Error
			require.ErrorAs(t, tradeError(cause), &final, cause.Error())
			require.False(t, final.Transient, cause.Error())
		}
		var he *httperror.Error
		require.ErrorAs(t, tradeError(BuilderFeeMismatchError{Want: BuilderTerms{Address: "0xb", Fee: 5}}), &he)
		require.Equal(t, CodeBuilderFee, he.Code)
	})
}

// internalEngine serves module behind the internal service-token check and returns the routing service's token signer with it.
func internalEngine(t *testing.T, module httpapi.Module) (*auth.Signer, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	routing, verifier := testdb.ServiceSigner(t, "routing")
	engine := gin.New()
	deps := httpapi.Deps{Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
	internal := engine.Group("/internal/v1", auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead))
	module(deps, httpapi.Routes{Internal: internal, Admin: engine.Group("/admin/v1")})
	return routing, engine
}

// TestTradeLimits checks customer trades against the business's market, leverage, price band and signing rate rules, and that staff changes apply once.
func TestTradeLimits(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	tier := int16(2)
	account := "0x0000000000000000000000000000000000000001"
	markets := newMarkets()
	limits := f.tradeLimits(markets, nil)
	check := func(action []byte) error {
		t.Helper()
		hl, _ := newHyperCore(t)
		a, err := hl.TradeAction(action, time.Now().UnixMilli(), time.Now())
		require.NoError(t, err)
		return limits.Check(ctx, app.AppID, tier, account, a)
	}
	order := packOrders(t, limitOrder(0, true, "101"))

	require.ErrorIs(t, check(order), ErrTradeRefused, "perps not set up")
	require.NoError(t, check(packTrade(t, "cancel", 1)), "cancels are always allowed")
	f.enablePerps(app, 20)
	require.ErrorIs(t, check(order), ErrTradeRefused, "market not listed for the app")
	f.listMarket(app, "BTC", "listed", 40, false, nil)
	require.ErrorIs(t, check(order), ErrTradeRefused, "market switched off by the app")
	f.listMarket(app, "BTC", "listed", 40, true, 10)
	require.NoError(t, check(order))

	t.Run("price band around the mid", func(t *testing.T) {
		require.NoError(t, check(packOrders(t, limitOrder(0, false, "95"))))
		require.ErrorIs(t, check(packOrders(t, limitOrder(0, true, "105.01"))), ErrTradeRefused)
		require.ErrorIs(t, check(packOrders(t, limitOrder(0, false, "50"))), ErrTradeRefused, "a deep sell into the book")
		require.ErrorIs(t, check(packOrders(t, limitOrder(0, true, "100"), limitOrder(0, true, "200"))), ErrTradeRefused, "every order in the action")
	})
	t.Run("trigger orders", func(t *testing.T) {
		require.NoError(t, check(packOrders(t, triggerOrder(0, false, true, "79", "80", "sl"))), "a far stop-loss that has not fired")
		require.ErrorIs(t, check(packOrders(t, triggerOrder(0, false, true, "50", "80", "sl"))), ErrTradeRefused, "limit far from its trigger")
		require.ErrorIs(t, check(packOrders(t, triggerOrder(0, false, true, "119", "120", "sl"))), ErrTradeRefused, "fires at once, far from the mid")
		require.NoError(t, check(packOrders(t, triggerOrder(0, false, true, "100", "101", "sl"))), "fires at once, close to the mid")
	})
	t.Run("leverage caps", func(t *testing.T) {
		require.NoError(t, check(packLeverage(t, 0, 10)))
		require.ErrorIs(t, check(packLeverage(t, 0, 11)), ErrTradeRefused, "the app's market cap of 10")
		f.listMarket(app, "BTC", "listed", 40, true, nil)
		require.NoError(t, check(packLeverage(t, 0, 20)))
		require.ErrorIs(t, check(packLeverage(t, 0, 21)), ErrTradeRefused, "our perps ceiling of 20")
		f.enablePerps(app, nil)
		require.ErrorIs(t, check(packLeverage(t, 0, 41)), ErrTradeRefused, "our market cap of 40")
		f.listMarket(app, "BTC", "listed", nil, true, nil)
		require.ErrorIs(t, check(packLeverage(t, 0, 51)), ErrTradeRefused, "the venue's cap of 50")
		staff := testdb.ConsoleUser(t, f.d.Admin)
		_, err := f.d.Admin.ExecContext(ctx, `insert into tier_limit (app_id, tier, version, name, max_leverage, changed_by) values (?, ?, 1, 'tier', 5, ?)`, app.AppID, tier, staff.ID)
		require.NoError(t, err)
		require.ErrorIs(t, check(packLeverage(t, 0, 6)), ErrTradeRefused, "the customer's tier cap of 5")
		require.NoError(t, check(packLeverage(t, 0, 5)))

		markets.mu.Lock()
		markets.leverage = 8
		markets.mu.Unlock()
		err = check(order)
		require.ErrorIs(t, err, ErrTradeRefused, "an opening order while the account's leverage is above the cap")
		var above LeverageAboveCapError
		require.ErrorAs(t, err, &above)
		require.Equal(t, 0, above.Asset)
		require.Equal(t, "5", above.Cap.String())
		var he *httperror.Error
		require.ErrorAs(t, tradeError(err), &he)
		require.Equal(t, CodeLeverageAboveCap, he.Code)
		require.NoError(t, check(packOrders(t, testWire{Asset: 0, Price: "99", Size: "1", ReduceOnly: true, OrderType: map[string]any{"limit": map[string]any{"tif": "Ioc"}}})), "closing is fine")
		markets.mu.Lock()
		markets.leverage = 3
		markets.mu.Unlock()
		require.NoError(t, check(order))
	})
	t.Run("market status", func(t *testing.T) {
		f.listMarket(app, "ETH", "reduce_only", nil, true, nil)
		require.ErrorIs(t, check(packOrders(t, limitOrder(1, true, "2000"))), ErrTradeRefused, "opening on a reduce-only market")
		require.NoError(t, check(packOrders(t, testWire{Asset: 1, Price: "2000", Size: "1", ReduceOnly: true, OrderType: map[string]any{"limit": map[string]any{"tif": "Gtc"}}})))
		f.listMarket(app, "OLD", "listed", nil, true, nil)
		require.ErrorIs(t, check(packOrders(t, testWire{Asset: 2, Price: "1", Size: "1", ReduceOnly: true, OrderType: map[string]any{"limit": map[string]any{"tif": "Gtc"}}})), ErrTradeRefused, "delisted by the venue")
		require.ErrorIs(t, check(packOrders(t, limitOrder(10_001, true, "1"))), ErrTradeRefused, "spot")
		require.ErrorIs(t, check(packOrders(t, limitOrder(99, true, "1"))), ErrTradeRefused, "unknown asset")
	})
	t.Run("builder perpetuals", func(t *testing.T) {
		tsla := packOrders(t, limitOrder(110_001, true, "400"))
		require.ErrorIs(t, check(tsla), ErrTradeRefused, "xyz:TSLA not listed for the business")
		f.listMarket(app, "xyz:TSLA", "listed", nil, false, nil)
		require.ErrorIs(t, check(tsla), ErrTradeRefused, "xyz:TSLA listed but switched off for the business")
		f.listMarket(app, "xyz:TSLA", "listed", nil, true, nil)
		require.NoError(t, check(tsla))
		require.NoError(t, check(packLeverage(t, 110_001, 5)))
		require.ErrorIs(t, check(packLeverage(t, 110_001, 11)), ErrTradeRefused, "the builder market's venue cap of 10")
		require.ErrorIs(t, check(packOrders(t, limitOrder(110_001, true, "500"))), ErrTradeRefused, "outside the band around its mid")
		require.ErrorIs(t, check(packOrders(t, limitOrder(110_002, true, "1"))), ErrTradeRefused, "unknown market on a known builder exchange")
		require.ErrorIs(t, check(packOrders(t, limitOrder(120_000, true, "1"))), ErrTradeRefused, "unknown builder exchange")
	})
	t.Run("no venue data", func(t *testing.T) {
		down := &fakeMarkets{err: errors.New("hyperliquid down")}
		blind := f.tradeLimits(down, nil)
		hl, _ := newHyperCore(t)
		a, err := hl.TradeAction(order, time.Now().UnixMilli(), time.Now())
		require.NoError(t, err)
		require.ErrorIs(t, blind.Check(ctx, app.AppID, tier, account, a), ErrMarketDataUnavailable)
		noMid := newMarkets()
		noMid.markets[0].Mid = decimal.Zero
		require.ErrorIs(t, f.tradeLimits(noMid, nil).Check(ctx, app.AppID, tier, account, a), ErrMarketDataUnavailable)
	})
	t.Run("signing rate per business shared by replicas", func(t *testing.T) {
		staff := testdb.PlatformUser(t, f.d.Admin, "admin")
		burst, rps := 3, 0.001
		require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, staff.ID, AppTradingLimits{SignRPS: &rps, SignBurst: &burst}, "tight"))
		shared := middleware.NewMemoryRateLimitStore(100, time.Minute)
		replicas := []*TradeLimits{f.tradeLimits(markets, shared), f.tradeLimits(markets, shared), f.tradeLimits(markets, shared)}
		allowed := 0
		for i := range 9 {
			err := replicas[i%3].Allow(ctx, app.AppID)
			if err == nil {
				allowed++
				continue
			}
			var limited RateLimitedError
			require.ErrorAs(t, err, &limited)
			require.Positive(t, limited.Wait)
		}
		require.Equal(t, 3, allowed)
		other := testdb.App(t, f.d.Admin)
		require.NoError(t, replicas[0].Allow(ctx, other.AppID), "another business has its own rate")
	})
	t.Run("staff set the band once per change", func(t *testing.T) {
		staff := testdb.PlatformUser(t, f.d.Admin, "admin")
		band := 50
		set := func() {
			require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, staff.ID, AppTradingLimits{PriceBandBps: &band}, "tighten"))
		}
		count := func() int {
			n, err := f.d.Admin.NewSelect().Table("audit_event").Where("action = 'trading_limits.set'").Count(ctx)
			require.NoError(t, err)
			return int(n)
		}
		before := count()
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(set)
		}
		wg.Wait()
		set()
		require.Equal(t, before+1, count(), "the same settings are recorded once however often they are sent")
		require.ErrorIs(t, check(packOrders(t, limitOrder(0, true, "101"))), ErrTradeRefused, "1%% is outside a 0.5%% band")
		require.NoError(t, check(packOrders(t, limitOrder(0, true, "100.4"))))
		var he *httperror.Error
		require.ErrorAs(t, SetAppTradingLimits(ctx, f.d.App.DB, 999999, staff.ID, AppTradingLimits{}, "x"), &he)
		require.Equal(t, http.StatusNotFound, he.Status)
	})
}

// TestPolicyLeverageCaps checks the policy's app-wide and asset-class leverage caps hold Hyperliquid and Solana opening orders, and never closing ones.
func TestPolicyLeverageCaps(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	account := "0x0000000000000000000000000000000000000001"
	markets := newMarkets()
	markets.markets = append(markets.markets, hyperliquid.PerpMarket{Asset: 3, Name: "AAPLx", MaxLeverage: 30, Mid: decimal.NewFromInt(100)})
	limits := f.tradeLimits(markets, nil)
	f.enablePerps(app, nil)
	f.listMarket(app, "BTC", "listed", nil, true, nil)
	f.listMarket(app, "AAPLx", "listed", nil, true, nil)
	f.listVenueMarket(app, "phoenix", "perps", "XAU-PERP", "listed", 20, true, nil)
	f.listVenueMarket(app, "phoenix", "perps", "SOL-PERP", "listed", 20, true, nil)
	check := func(action []byte) error {
		t.Helper()
		hl, _ := newHyperCore(t)
		a, err := hl.TradeAction(action, time.Now().UnixMilli(), time.Now())
		require.NoError(t, err)
		return limits.Check(ctx, app.AppID, 0, account, a)
	}
	phoenix := func(market, leverage string) error {
		return limits.CheckSolana(ctx, app.AppID, 0, SolanaOrder{Venue: "phoenix", Market: market, Leverage: usdc(leverage), NotionalUSDC: usdc("100")})
	}

	require.NoError(t, check(packLeverage(t, 0, 50)), "no policy: only the venue's cap of 50")
	require.NoError(t, phoenix("XAU-PERP", "20"))

	testdb.TradingPolicy(t, f.d.Admin, app.AppID, map[string]any{"max_leverage": 20})
	require.NoError(t, check(packLeverage(t, 0, 20)))
	require.ErrorIs(t, check(packLeverage(t, 0, 21)), ErrTradeRefused, "the policy's cap of 20 for every market")
	require.ErrorIs(t, check(packLeverage(t, 3, 21)), ErrTradeRefused, "the same cap on a stock market")
	require.NoError(t, phoenix("XAU-PERP", "20"))

	testdb.TradingPolicy(t, f.d.Admin, app.AppID, map[string]any{"max_leverage": 20, "max_leverage_crypto": 10, "max_leverage_stocks": 2, "max_leverage_commodities": 3})
	require.NoError(t, check(packLeverage(t, 0, 10)))
	require.ErrorIs(t, check(packLeverage(t, 0, 11)), ErrTradeRefused, "the crypto cap of 10 on BTC")
	require.NoError(t, check(packLeverage(t, 3, 2)))
	require.ErrorIs(t, check(packLeverage(t, 3, 3)), ErrTradeRefused, "the stocks cap of 2 on AAPLx")
	require.NoError(t, phoenix("XAU-PERP", "3"))
	require.ErrorIs(t, phoenix("XAU-PERP", "4"), ErrTradeRefused, "the commodities cap of 3 on a Solana gold market")
	require.NoError(t, phoenix("SOL-PERP", "10"))
	require.ErrorIs(t, phoenix("SOL-PERP", "11"), ErrTradeRefused, "the crypto cap of 10 on a Solana market")
	require.NoError(t, limits.CheckSolana(ctx, app.AppID, 0, SolanaOrder{Venue: "phoenix", Market: "XAU-PERP", ReduceOnly: true}), "closing is never held to a cap")

	f.listVenueMarket(app, "phoenix", "perps", "NVDA-PERP", "listed", 20, true, nil)
	require.NoError(t, phoenix("NVDA-PERP", "10"), "with no class from the venue the symbol reads as crypto")
	require.ErrorIs(t, phoenix("NVDA-PERP", "11"), ErrTradeRefused)
	_, err := f.d.Admin.ExecContext(ctx, "update market set asset_class = 'equities' where venue = 'phoenix' and symbol = 'NVDA-PERP'")
	require.NoError(t, err)
	require.NoError(t, phoenix("NVDA-PERP", "2"))
	require.ErrorIs(t, phoenix("NVDA-PERP", "3"), ErrTradeRefused, "the venue calls it equities, so the stocks cap of 2 applies")
	_, err = f.d.Admin.ExecContext(ctx, "update market set asset_class = 'commodities' where venue = 'hyperliquid' and symbol = 'BTC'")
	require.NoError(t, err)
	require.NoError(t, check(packLeverage(t, 0, 3)))
	require.ErrorIs(t, check(packLeverage(t, 0, 4)), ErrTradeRefused, "the venue's class decides on Hyperliquid too")
	_, err = f.d.Admin.ExecContext(ctx, "update market set asset_class = null where venue = 'hyperliquid' and symbol = 'BTC'")
	require.NoError(t, err)

	markets.mu.Lock()
	markets.leverage = 15
	markets.mu.Unlock()
	err = check(packOrders(t, limitOrder(0, true, "101")))
	var above LeverageAboveCapError
	require.ErrorAs(t, err, &above, "an opening order while the account's leverage is above the policy's cap")
	require.Equal(t, "10", above.Cap.String())
	require.Equal(t, 15, above.Current)
	require.NoError(t, check(packOrders(t, testWire{Asset: 0, Price: "99", Size: "1", ReduceOnly: true, OrderType: map[string]any{"limit": map[string]any{"tif": "Ioc"}}})), "closing is fine")

	testdb.TradingPolicy(t, f.d.Admin, app.AppID, map[string]any{"max_leverage_stocks": 2})
	require.NoError(t, check(packOrders(t, limitOrder(0, true, "101"))), "a stocks cap does not touch BTC")
	require.NoError(t, check(packLeverage(t, 0, 50)))
	require.ErrorIs(t, check(packLeverage(t, 3, 3)), ErrTradeRefused)

	shared := tradepolicy.New(f.d.App.DB, time.Minute)
	kept := f.tradeLimits(markets, nil).WithPolicies(shared)
	hl, _ := newHyperCore(t)
	raise, err := hl.TradeAction(packLeverage(t, 0, 50), time.Now().UnixMilli(), time.Now())
	require.NoError(t, err)
	require.NoError(t, kept.Check(ctx, app.AppID, 0, account, raise))
	testdb.TradingPolicy(t, f.d.Admin, app.AppID, map[string]any{"max_leverage": 5})
	require.NoError(t, kept.Check(ctx, app.AppID, 0, account, raise), "a shared reader keeps the policy for its cache time")
	require.ErrorIs(t, check(packLeverage(t, 0, 6)), ErrTradeRefused, "a reader that keeps nothing sees the new cap at once")
}

// solanaTill creates an active Solana till with a fresh key and returns it with its public key.
func (f *fixture) solanaTill() (model.PlatformWallet, sol.PublicKey) {
	key, err := sol.NewRandomPrivateKey()
	require.NoError(f.t, err)
	addr := key.PublicKey().String()
	id := "pw-" + uuid.NewString()
	w := model.PlatformWallet{Role: "till", ChainID: testdb.ChainSolana, Custody: "privy", Label: "solana-till", Address: &addr, PrivyWalletID: &id, Status: "active"}
	f.insert(&w)
	return w, key.PublicKey()
}

// solanaMove creates a queued movement of Solana USDC out of a till and its first leg, and returns both.
func (f *fixture) solanaMove(kind string, till, to model.PlatformWallet, amount int64, action string) (model.Movement, model.MovementLeg) {
	return f.move(kind, till, to, f.assets.USDCSolana, amount, action)
}

// move creates a queued movement of an asset out of a till and its first leg, and returns both.
func (f *fixture) move(kind string, till, to model.PlatformWallet, assetID int, amount int64, action string) (model.Movement, model.MovementLeg) {
	route := "same_chain"
	if kind == "till_rebalance" {
		route = "cctp_standard"
	}
	mv := model.Movement{
		Kind: kind, AssetID: assetID, Amount: model.NewAmount(amount), Route: route,
		FromPlatformWalletID: &till.ID, ToPlatformWalletID: &to.ID, IdempotencyKey: uuid.NewString(), Status: "queued",
	}
	f.insert(&mv)
	l := model.MovementLeg{MovementID: mv.ID, Seq: 1, ChainID: till.ChainID, Action: action, SignerAddress: *till.Address}
	f.insert(&l)
	return mv, l
}

// solanaBurn builds and serializes a Solana till's CCTP burn, signed by its fresh event account only.
func solanaBurn(t *testing.T, addrs cctp.Addresses, till sol.PublicKey, amount uint64, domain cctp.Domain, mint cctp.TillMint, extra ...sol.Instruction) []byte {
	t.Helper()
	ata, _, err := sol.FindAssociatedTokenAddress(till, addrs.SolanaUSDC)
	require.NoError(t, err)
	plan, err := cctp.PrepareSolanaBurn(addrs, cctp.SolanaBurn{
		Owner: till, EventRentPayer: till, BurnTokenAccount: ata, Amount: amount, DestinationDomain: domain,
		MintRecipient: mint.MintRecipient, DestinationCaller: mint.DestinationCaller, MaxFee: 1, Finality: cctp.FinalityStandard, HookData: mint.HookData,
	})
	require.NoError(t, err)
	tx, err := solana.BuildTransaction(till.String(), append([]sol.Instruction{plan.Instruction}, extra...), sol.Hash{}.String())
	require.NoError(t, err)
	_, err = tx.PartialSign(func(key sol.PublicKey) *sol.PrivateKey {
		if key.Equals(plan.EventAccount.PublicKey()) {
			return &plan.EventAccount
		}
		return nil
	})
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// TestSolanaTillCheck signs a Solana till's burn only to our live tills and within its caps, and refuses everything else before Privy.
func TestSolanaTillCheck(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	addrs, ok := cctp.AddressesFor(cctp.Testnet)
	require.True(t, ok)
	till, key := f.solanaTill()
	baseTill := f.wallet("till", testdb.ChainBase)
	f.rule(till, baseTill, f.assets.USDCSolana, 100_000_000, 100_000_000)
	toBase, err := cctp.TillMintFor(addrs, "evm", *baseTill.Address)
	require.NoError(t, err)
	on := NewAddressSigner(f.d.App.DB, f.privy).WithTills(TillRules{Addrs: addrs, AllowSolanaBurns: true}).Solana()
	off := NewAddressSigner(f.d.App.DB, f.privy).WithTills(TillRules{Addrs: addrs}).Solana()
	signed := func() int {
		f.privy.mu.Lock()
		defer f.privy.mu.Unlock()
		return f.privy.solanaSigned
	}

	mv, leg := f.solanaMove("till_rebalance", till, baseTill, 50_000_000, "cctp_burn")
	good := solanaBurn(t, addrs, key, 50_000_000, cctp.DomainBase, toBase)
	_, err = off.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, good)
	require.ErrorIs(t, err, ErrSolanaTillBurnsOff)
	_, err = on.SignTransaction(ctx, *till.Address, good)
	require.ErrorIs(t, err, ErrTillNoMovement, "money only leaves a till for a movement")
	require.Equal(t, 0, signed())

	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, solanaBurn(t, addrs, key, 50_000_000, cctp.DomainHyperEVM, toBase))
	require.ErrorIs(t, err, ErrTillBurnNotOurs, "right recipient, wrong domain")
	stranger := toBase
	stranger.MintRecipient[31]++
	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, solanaBurn(t, addrs, key, 50_000_000, cctp.DomainBase, stranger))
	require.ErrorIs(t, err, ErrTillBurnNotOurs, "someone else's address")
	openCaller := toBase
	openCaller.DestinationCaller = [32]byte{}
	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, solanaBurn(t, addrs, key, 50_000_000, cctp.DomainBase, openCaller))
	require.ErrorIs(t, err, ErrTillBurnNotOurs, "anyone could mint it")
	drain := sol.NewInstruction(sol.SystemProgramID, sol.AccountMetaSlice{sol.Meta(key).SIGNER().WRITE(), sol.Meta(key).WRITE()}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0})
	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, solanaBurn(t, addrs, key, 50_000_000, cctp.DomainBase, toBase, drain))
	require.ErrorIs(t, err, ErrSolanaTillInstruction, "an instruction we never build")
	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, solanaBurn(t, addrs, key, 40_000_000, cctp.DomainBase, toBase))
	require.ErrorIs(t, err, ErrTillAmount)
	require.Equal(t, 0, signed())

	_, err = on.SignTransaction(ForMovement(ctx, mv, leg), *till.Address, good)
	require.NoError(t, err)
	require.Equal(t, 1, signed())
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'burn' and outcome = 'signed' and movement_id = ? and leg_id = ?", *till.Address, mv.ID, leg.ID))
	for code, n := range map[string]int{"solana_till_burns_off": 1, "till_no_movement": 1, "till_burn_not_ours": 1, "solana_till_instruction": 1, "till_amount": 1} {
		require.Equal(t, n, f.records("wallet_address = ? and outcome = 'refused' and reason_code = ?", *till.Address, code), code)
	}

	large, largeLeg := f.solanaMove("till_rebalance", till, baseTill, 120_000_000, "cctp_burn")
	_, err = on.SignTransaction(ForMovement(ctx, large, largeLeg), *till.Address, solanaBurn(t, addrs, key, 120_000_000, cctp.DomainBase, toBase))
	require.ErrorIs(t, err, ErrOverTransferCap)
	require.Equal(t, 1, f.records("wallet_address = ? and outcome = 'refused' and reason_code = 'over_transfer_cap' and leg_id = ?", *till.Address, largeLeg.ID),
		"the gate records its own refusal and the till check does not record it again")

	_, err = f.d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("status = 'signing'").Where("id = ?", leg.ID).Exec(ctx)
	require.NoError(t, err)
	vault := solanaOwner(t)
	reserve := model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainSolana, Custody: "squads", Label: "reserve", Address: &vault,
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr(uuid.NewString()), Status: "active",
	}
	f.insert(&reserve)
	plain, plainLeg := f.solanaMove("till_to_reserve", till, reserve, 60_000_000, "transfer")
	ixs, err := solana.TransferInstructions(solana.Transfer{
		FeePayer: *till.Address, FromOwner: *till.Address, ToOwner: vault, Mint: addrs.SolanaUSDC.String(),
		Amount: 60_000_000, Decimals: 6,
	})
	require.NoError(t, err)
	tx, err := solana.BuildTransaction(*till.Address, ixs, sol.Hash{}.String())
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	_, err = on.SignTransaction(ForMovement(ctx, plain, plainLeg), *till.Address, raw)
	require.ErrorIs(t, err, ErrOverDailyCap, "the 50 burn already out plus a 60 transfer is over the 100 daily cap: burns and transfers count together")
	require.Equal(t, 1, signed())
	otherTill, _ := f.solanaTill()
	ixs, err = solana.TransferInstructions(solana.Transfer{
		FeePayer: *till.Address, FromOwner: *till.Address, ToOwner: *otherTill.Address, Mint: addrs.SolanaUSDC.String(),
		Amount: 60_000_000, Decimals: 6,
	})
	require.NoError(t, err)
	tx, err = solana.BuildTransaction(*till.Address, ixs, sol.Hash{}.String())
	require.NoError(t, err)
	raw, err = tx.MarshalBinary()
	require.NoError(t, err)
	_, err = on.SignTransaction(ForMovement(ctx, plain, plainLeg), *till.Address, raw)
	require.ErrorIs(t, err, ErrTillRecipient, "another of our allowlisted accounts is still not the movement's destination")
	_, err = on.SignTransaction(ctx, *till.Address, raw)
	require.ErrorIs(t, err, ErrTillNoMovement)
	require.Equal(t, 1, signed())
	testdb.LedgerBalanced(t, f.d)
}

// TestSignatureRecord checks the service's signatures are recorded with their movement, gate refusals are kept once
// per window, a nonce fill is named, and a crash after Privy signs still leaves the attempt with one signed row after retry.
func TestSignatureRecord(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	chain := &fakeEVM{}
	till, res := f.wallet("till", testdb.ChainBase), f.reserve()
	f.rule(till, res, f.assets.USDCBase, 10_000_000, 12_000_000)

	t.Run("a sent transfer has one attempted and one signed record with its movement", func(t *testing.T) {
		leg := f.platformMove(till, res, f.assets.USDCBase, 5_000_000)
		hash, err := f.svc.SendEVMTransfer(ctx, leg.ID, chain)
		require.NoError(t, err)
		require.Equal(t, 1, f.records("leg_id = ? and outcome = 'attempted'", leg.ID))
		var rec model.SignatureRecord
		require.NoError(t, f.d.Admin.NewSelect().Model(&rec).Where("leg_id = ?", leg.ID).Where("outcome = 'signed'").Scan(ctx))
		require.Equal(t, hash, *rec.Signature)
		require.Equal(t, PurposeTransfer, rec.Purpose)
		require.Equal(t, "platform", rec.WalletKind)
		require.Equal(t, leg.MovementID, *rec.MovementID)
		require.Equal(t, *till.Address, *rec.WalletAddress)
		require.Contains(t, string(rec.Summary), `"amount": "5000000"`)
	})

	t.Run("a gate refusal is recorded once in its window", func(t *testing.T) {
		for range 2 {
			_, err := f.svc.Prepare(ctx, f.platformMove(till, res, f.assets.USDCBase, 11_000_000).ID)
			require.ErrorIs(t, err, ErrOverTransferCap)
		}
		require.Equal(t, 1, f.records("wallet_address = ? and outcome = 'refused' and reason_code = 'over_transfer_cap'", *till.Address))
	})

	t.Run("a zero-value send to itself is recorded as a nonce fill", func(t *testing.T) {
		gas := f.wallet("gas", testdb.ChainBase)
		from := common.HexToAddress(*gas.Address)
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(84532), Nonce: 4, Gas: 21_000, To: &from, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2), Value: big.NewInt(0)})
		_, err := NewAddressSigner(f.d.App.DB, f.privy).SignTransaction(ctx, from, tx)
		require.NoError(t, err)
		require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'nonce_fill' and outcome = 'signed'", *gas.Address))
	})

	t.Run("a crash after Privy signs leaves the attempt, and the retry records one signature", func(t *testing.T) {
		gas := f.wallet("gas", testdb.ChainBase)
		from := common.HexToAddress(*gas.Address)
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(84532), Nonce: 9, Gas: 21_000, To: &from, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2), Value: big.NewInt(0)})
		signer := NewAddressSigner(f.d.App.DB, f.privy)
		f.privy.mu.Lock()
		f.privy.crash = true
		f.privy.mu.Unlock()
		require.Panics(t, func() { _, _ = signer.SignTransaction(ctx, from, tx) })
		require.Equal(t, 1, f.records("wallet_address = ? and outcome = 'attempted'", *gas.Address))
		require.Zero(t, f.records("wallet_address = ? and outcome = 'signed'", *gas.Address))
		for range 2 {
			_, err := signer.SignTransaction(ctx, from, tx)
			require.NoError(t, err)
		}
		require.Equal(t, 3, f.records("wallet_address = ? and outcome = 'attempted'", *gas.Address))
		require.Equal(t, 1, f.records("wallet_address = ? and outcome = 'signed'", *gas.Address))
	})

	t.Run("a Privy failure is recorded against its attempt", func(t *testing.T) {
		gas := f.wallet("gas", testdb.ChainBase)
		from := common.HexToAddress(*gas.Address)
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(84532), Nonce: 1, Gas: 21_000, To: &from, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2), Value: big.NewInt(0)})
		f.privy.mu.Lock()
		f.privy.refuse = true
		f.privy.mu.Unlock()
		_, err := NewAddressSigner(f.d.App.DB, f.privy).SignTransaction(ctx, from, tx)
		require.Error(t, err)
		var attempted, failed model.SignatureRecord
		require.NoError(t, f.d.Admin.NewSelect().Model(&attempted).Where("wallet_address = ?", *gas.Address).Where("outcome = 'attempted'").Scan(ctx))
		require.NoError(t, f.d.Admin.NewSelect().Model(&failed).Where("wallet_address = ?", *gas.Address).Where("outcome = 'failed'").Scan(ctx))
		require.Equal(t, attempted.AttemptID, failed.AttemptID)
		require.Contains(t, *failed.Reason, "policy denied")
	})
}

// solanaOwner returns a fresh Solana address to pay.
func solanaOwner(t *testing.T) string {
	t.Helper()
	key, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	return key.PublicKey().String()
}

// TestHyperCoreTillCheck signs the HyperCore till's usdSend and CCTP withdrawals only to its movement's destination,
// on its recorded destination chain, for its exact amount within its caps, and never a Withdraw.
func TestHyperCoreTillCheck(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	signer := NewAddressSigner(f.d.App.DB, f.privy)
	hl, _ := newHyperCore(t)
	till := f.wallet("till", testdb.ChainHyperCore)
	baseTill := f.wallet("till", testdb.ChainBase)
	f.rule(till, baseTill, f.assets.USDCHyperCore, 100_000_000, 100_000_000)
	baseChain := testdb.ChainBase
	move := func(amount int64) (model.Movement, model.MovementLeg) {
		mv := model.Movement{
			Kind: "till_rebalance", AssetID: f.assets.USDCHyperCore, Amount: model.NewAmount(amount), Route: "cctp_standard",
			FromPlatformWalletID: &till.ID, ToPlatformWalletID: &baseTill.ID, DestinationChainID: &baseChain, IdempotencyKey: uuid.NewString(), Status: "queued",
		}
		f.insert(&mv)
		return mv, f.leg(mv, till)
	}
	send := func(ctx context.Context, amount string) error {
		a, err := hl.UsdSend(*till.Address, *baseTill.Address, amount, time.Now().UnixMilli())
		require.NoError(t, err)
		td, err := a.TypedData()
		require.NoError(t, err)
		_, err = signer.SignTypedData(ctx, *till.Address, td)
		return err
	}

	mv, leg := move(50_000_000)
	require.ErrorIs(t, send(ctx, "50"), ErrTillNoMovement)
	require.ErrorIs(t, send(ForMovement(ctx, mv, leg), "60"), ErrTillAmount)
	w, err := hl.Withdraw(*till.Address, *baseTill.Address, "50", time.Now().UnixMilli())
	require.NoError(t, err)
	td, err := w.TypedData()
	require.NoError(t, err)
	_, err = signer.SignTypedData(ForMovement(ctx, mv, leg), *till.Address, td)
	require.ErrorIs(t, err, ErrHyperCoreTillAction)
	other := f.wallet("till", testdb.ChainHyperCore)
	stray, err := hl.UsdSend(*till.Address, *other.Address, "50", time.Now().UnixMilli())
	require.NoError(t, err)
	td, err = stray.TypedData()
	require.NoError(t, err)
	_, err = signer.SignTypedData(ForMovement(ctx, mv, leg), *till.Address, td)
	require.ErrorIs(t, err, ErrTillRecipient, "another of our allowlisted accounts is still not the movement's destination")
	withdrawTo := func(mv model.Movement, leg model.MovementLeg, recipient, encoding, amount string, domain cctp.Domain) error {
		a, err := hl.SendToEvmWithData(hyperliquid.SendToEvmRequest{
			From: *till.Address, Amount: amount, SourceDex: hyperliquid.SourceDexPerp, Recipient: recipient, Encoding: encoding,
			DestinationDomain: uint32(domain), GasLimit: 200_000, Nonce: time.Now().UnixMilli(),
		})
		require.NoError(t, err)
		td, err := a.TypedData()
		require.NoError(t, err)
		_, err = signer.SignTypedData(ForMovement(ctx, mv, leg), *till.Address, td)
		return err
	}
	withdraw := func(recipient, encoding, amount string) error {
		return withdrawTo(mv, leg, recipient, encoding, amount, cctp.DomainBase)
	}
	require.ErrorIs(t, withdraw(*other.Address, hyperliquid.EncodingHex, "50"), ErrTillRecipient, "a CCTP withdrawal to someone other than the movement's till")
	require.ErrorIs(t, withdraw(solanaOwner(t), hyperliquid.EncodingBase58, "50"), ErrTillRecipient)
	require.ErrorIs(t, withdraw(*baseTill.Address, hyperliquid.EncodingHex, "60"), ErrTillAmount, "the right recipient on the right chain gets as far as the amount check")
	require.ErrorIs(t, withdrawTo(mv, leg, *baseTill.Address, hyperliquid.EncodingHex, "50", cctp.DomainHyperEVM), ErrTillDestinationChain,
		"the till's address on another EVM chain is the right recipient on the wrong chain")
	legacy, legacyLeg := move(50_000_000)
	legacy.DestinationChainID = nil
	_, err = f.d.Admin.NewUpdate().Model(&legacy).Column("destination_chain_id").WherePK().Exec(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, withdrawTo(legacy, legacyLeg, *baseTill.Address, hyperliquid.EncodingHex, "50", cctp.DomainBase), ErrTillDestinationChain,
		"a movement made before the destination chain was recorded is refused and must be made again")
	_, err = f.d.Admin.NewUpdate().Model((*model.Movement)(nil)).Set("status = 'failed'").Where("id = ?", legacy.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = f.d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("status = 'failed'").Where("id = ?", legacyLeg.ID).Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, withdraw(*baseTill.Address, hyperliquid.EncodingHex, "50"), "the right recipient, chain and amount is signed")
	require.NoError(t, send(ForMovement(ctx, mv, leg), "50"))

	large, largeLeg := move(120_000_000)
	require.ErrorIs(t, send(ForMovement(ctx, large, largeLeg), "120"), ErrOverTransferCap)
	_, err = f.d.Admin.NewUpdate().Model((*model.MovementLeg)(nil)).Set("status = 'broadcast'").Where("id = ?", leg.ID).Exec(ctx)
	require.NoError(t, err)
	next, nextLeg := move(60_000_000)
	require.ErrorIs(t, send(ForMovement(ctx, next, nextLeg), "60"), ErrOverDailyCap)
	testdb.LedgerBalanced(t, f.d)
}

// TestEVMTillCheck signs an EVM till's transaction only when it is a call we build for that till, and refuses everything else before Privy.
func TestEVMTillCheck(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	addrs, ok := cctp.AddressesFor(cctp.Testnet)
	require.True(t, ok)
	till, reserve := f.wallet("till", testdb.ChainBase), f.reserve()
	solTill, _ := f.solanaTill()
	f.rule(till, reserve, f.assets.USDCBase, 100_000_000, 100_000_000)
	var chain model.Chain
	require.NoError(t, f.d.Admin.NewSelect().Model(&chain).Where("id = ?", testdb.ChainBase).Scan(ctx))
	var usdc model.Asset
	require.NoError(t, f.d.Admin.NewSelect().Model(&usdc).Where("id = ?", f.assets.USDCBase).Scan(ctx))
	chainID, self, token := big.NewInt(*chain.EVMChainID), common.HexToAddress(*till.Address), common.HexToAddress(*usdc.ContractAddress)
	signer := NewAddressSigner(f.d.App.DB, f.privy).WithTills(TillRules{Addrs: addrs})
	signed := func() int {
		f.privy.mu.Lock()
		defer f.privy.mu.Unlock()
		return len(f.privy.usedKeys)
	}
	sign := func(ctx context.Context, to common.Address, value *big.Int, data []byte) error {
		tx, err := evm.NewTx(evm.TxRequest{ChainID: chainID, To: to, Value: value, Data: data, Gas: 100_000, Fees: evm.FeeQuote{TipCap: big.NewInt(1), FeeCap: big.NewInt(2)}})
		require.NoError(t, err)
		_, err = signer.SignTransaction(ctx, self, tx)
		return err
	}
	transfer := func(to common.Address, amount int64) []byte {
		data, err := evm.ERC20TransferData(to, big.NewInt(amount))
		require.NoError(t, err)
		return data
	}
	burn := func(amount int64, mint cctp.TillMint) []byte {
		data, err := cctp.DepositForBurnCalldata(cctp.BurnRequest{
			Amount: big.NewInt(amount), DestinationDomain: cctp.DomainSolana, MintRecipient: mint.MintRecipient,
			BurnToken: token, DestinationCaller: mint.DestinationCaller, MaxFee: big.NewInt(1), Finality: cctp.FinalityStandard,
		})
		require.NoError(t, err)
		return data
	}
	toSolana, err := cctp.TillMintFor(addrs, "solana", *solTill.Address)
	require.NoError(t, err)
	stranger := common.HexToAddress("0x9999999999999999999999999999999999999999")
	sweep, sweepLeg := f.move("till_to_reserve", till, reserve, f.assets.USDCBase, 10_000_000, "transfer")
	inSweep := ForMovement(ctx, sweep, sweepLeg)
	rebalance, rebalanceLeg := f.move("till_rebalance", till, solTill, f.assets.USDCBase, 10_000_000, "cctp_burn")
	inRebalance := ForMovement(ctx, rebalance, rebalanceLeg)

	require.ErrorIs(t, sign(ctx, self, nil, []byte{1}), ErrEVMTillCall, "a send to itself carries no data")
	require.ErrorIs(t, sign(ctx, self, big.NewInt(1), nil), ErrEVMTillCall, "a till never sends ETH")
	require.ErrorIs(t, sign(ctx, stranger, nil, nil), ErrEVMTillCall, "a plain send to anyone else")
	require.ErrorIs(t, sign(ctx, token, nil, transfer(common.HexToAddress(*reserve.Address), 10_000_000)), ErrTillNoMovement)
	require.ErrorIs(t, sign(inSweep, token, nil, transfer(stranger, 10_000_000)), ErrTillRecipient)
	require.ErrorIs(t, sign(inSweep, token, nil, transfer(common.HexToAddress(*reserve.Address), 9_000_000)), ErrTillAmount)
	approveStranger, err := cctp.ApproveCalldata(stranger, privy.MaxUint256)
	require.NoError(t, err)
	require.ErrorIs(t, sign(ctx, token, nil, approveStranger), ErrEVMTillCall, "approves only Circle's TokenMessenger")
	require.ErrorIs(t, sign(inRebalance, addrs.TokenMessengerV2, nil, burn(10_000_000, cctp.TillMint{MintRecipient: toSolana.MintRecipient})), ErrTillBurnNotOurs, "anyone could mint it")
	require.ErrorIs(t, sign(inSweep, addrs.TokenMessengerV2, nil, burn(10_000_000, toSolana)), ErrTillBurnNotOurs, "our till, but not this movement's destination")
	require.ErrorIs(t, sign(inRebalance, addrs.TokenMessengerV2, nil, burn(20_000_000, toSolana)), ErrTillAmount)
	d, err := safe.DeploymentFor(chainID)
	require.NoError(t, err)
	pullTo := func(to common.Address) []byte {
		data, err := safe.ExecuteAllowanceTransferData(safe.AllowanceTransfer{Safe: common.HexToAddress(*reserve.Address), Token: token, To: to, Amount: big.NewInt(5)}, self, nil)
		require.NoError(t, err)
		return data
	}
	require.ErrorIs(t, sign(ctx, d.AllowanceModule, nil, pullTo(stranger)), ErrEVMTillCall, "pulls from the reserve only to itself")
	require.ErrorIs(t, sign(ctx, stranger, nil, transfer(stranger, 1)), ErrEVMTillCall, "calls only contracts we build for")
	require.Equal(t, 0, signed())

	require.NoError(t, sign(ctx, self, nil, nil), "the 0 ETH nonce filler")
	require.NoError(t, sign(ctx, d.AllowanceModule, nil, pullTo(self)))
	approve, err := cctp.ApproveCalldata(addrs.TokenMessengerV2, privy.MaxUint256)
	require.NoError(t, err)
	require.NoError(t, sign(ctx, token, nil, approve))
	mint, err := cctp.ReceiveMessageCalldata([]byte{1}, []byte{2})
	require.NoError(t, err)
	require.NoError(t, sign(ctx, addrs.MessageTransmitterV2, nil, mint))
	require.NoError(t, sign(inSweep, token, nil, transfer(common.HexToAddress(*reserve.Address), 10_000_000)))
	require.NoError(t, sign(inRebalance, addrs.TokenMessengerV2, nil, burn(10_000_000, toSolana)))
	require.Equal(t, 6, signed())
	testdb.LedgerBalanced(t, f.d)
}

// setFee saves version of app's trading fee: perp and spot in tenths of a basis point, in force from now.
func (f *fixture) setFee(app model.App, version, perp, spot int) {
	f.t.Helper()
	user := testdb.ConsoleUser(f.t, f.d.Admin)
	_, err := f.d.Admin.ExecContext(context.Background(), `insert into app_trading_fee (app_id, version, changed_by, perp_fee_tenth_bps, spot_fee_tenth_bps)
		values (?, ?, ?, ?, ?)`, app.AppID, version, user.ID, perp, spot)
	require.NoError(f.t, err)
}

// refer links referee to a new referrer under settings with a discount of pct for days, through a code with its own discount when override is set.
func (f *fixture) refer(app model.App, referee model.Customer, pct string, days int, override any) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	user := testdb.ConsoleUser(f.t, f.d.Admin)
	referrer := testdb.Customer(f.t, f.d.Admin, app)
	var version int
	require.NoError(f.t, f.d.Admin.NewRaw(`insert into referral_settings (app_id, version, changed_by, enabled, payout_mode, referee_discount_pct, referee_discount_days)
		values (?, (select coalesce(max(version), 0) + 1 from referral_settings where app_id = ?), ?, true, 'business', ?, ?) returning version`,
		app.AppID, app.AppID, user.ID, pct, days).Scan(ctx, &version))
	kind := "auto"
	if override != nil {
		kind = "custom"
	}
	var code uuid.UUID
	require.NoError(f.t, f.d.Admin.NewRaw(`insert into referral_code (app_id, code, customer_id, kind, referee_discount_pct) values (?, ?, ?, ?, ?) returning id`,
		app.AppID, "C"+strings.ReplaceAll(uuid.NewString()[:8], "-", ""), referrer.ID, kind, override).Scan(ctx, &code))
	var id uuid.UUID
	require.NoError(f.t, f.d.Admin.NewRaw(`insert into referral (app_id, referrer_customer_id, referee_customer_id, code_id, settings_version) values (?, ?, ?, ?, ?) returning id`,
		app.AppID, referrer.ID, referee.ID, code, version).Scan(ctx, &id))
	return id
}

// sized returns w with its size set to size.
func sized(w testWire, size string) testWire {
	w.Size = size
	return w
}

// packModify packs a modify of order oid into a resting BTC limit order of size at price on the given side.
func packModify(t *testing.T, oid int, size string, isBuy bool, price string) []byte {
	t.Helper()
	b, err := rhl.PackAction(map[string]any{"type": "modify", "oid": oid, "order": sized(limitOrder(0, isBuy, price), size)})
	require.NoError(t, err)
	return b
}

// packBuilderOrder packs an order action near the fake mid naming builder and fee.
func packBuilderOrder(t *testing.T, n int, builder string, fee int) []byte {
	t.Helper()
	b, err := rhl.PackAction(map[string]any{
		"type": "order", "orders": []testWire{limitOrder(0, true, strconv.Itoa(100+n%5))}, "grouping": "na",
		"builder": map[string]any{"b": builder, "f": fee},
	})
	require.NoError(t, err)
	return b
}

// TestBuilderFee checks an order carries exactly the customer's builder and fee: the business's fee less a live referee discount, once approved.
func TestBuilderFee(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hl, _ := newHyperCore(t)
	app := testdb.App(t, f.d.Admin)
	f.enablePerps(app, nil)
	f.listMarket(app, "BTC", "listed", nil, true, nil)
	markets := newMarkets()
	markets.orders = map[string]hyperliquid.RestingOrder{"7": {Coin: "BTC", IsBuy: true, Size: decimal.NewFromInt(2), Open: true}}
	signer := NewTradeSigner(f.d.App.DB, f.privy, hl, f.tradeLimits(markets, middleware.NewMemoryRateLimitStore(100, time.Minute)), nil)
	customer := testdb.Customer(t, f.d.Admin, app)
	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	f.privy.keys[cw.PrivyWalletID] = key
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr}
	f.insert(&va)
	n := 0
	sign := func(action []byte) error {
		n++
		_, err := signer.Sign(ctx, TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: action, Nonce: time.Now().UnixMilli() + int64(n)})
		return err
	}
	someBuilder := strings.ToLower(common.BigToAddress(big.NewInt(77)).Hex())

	require.NoError(t, sign(packTrade(t, "order", 1)), "no fee and no builder wallet: orders carry no builder")
	var mismatch BuilderFeeMismatchError
	require.ErrorAs(t, sign(packBuilderOrder(t, 2, someBuilder, 10)), &mismatch)
	require.Zero(t, mismatch.Want.Fee)
	require.NoError(t, CheckBuilderReady(ctx, f.d.App.DB, time.Now()))

	f.setFee(app, 1, 50, 0)
	require.ErrorIs(t, CheckBuilderReady(ctx, f.d.App.DB, time.Now()), ErrBuilderMissing, "a fee with no builder wallet must not go unnoticed")
	err := sign(packTrade(t, "order", 3))
	require.ErrorIs(t, err, ErrBuilderMissing, "a fee with no builder wallet refuses this business's orders instead of dropping the fee")
	var he *httperror.Error
	require.ErrorAs(t, tradeError(err), &he)
	require.Equal(t, http.StatusUnprocessableEntity, he.Status)
	require.Equal(t, CodeBuilderMissing, he.Code)
	require.Equal(t, 1, f.records("customer_id = ? and outcome = 'refused' and reason_code = 'builder_missing'", customer.ID))
	closing := limitOrder(0, false, "103")
	closing.ReduceOnly = true
	require.NoError(t, sign(packOrders(t, closing)), "a closing order still goes through, carrying no builder")
	acc, err := signer.TradingCustomer(ctx, addr)
	require.NoError(t, err)
	require.Zero(t, acc.Builder, "the account lookup names no builder, so routing can still build closing orders")
	builder := f.wallet(RoleBuilder, testdb.ChainHyperCore)
	require.NoError(t, CheckBuilderReady(ctx, f.d.App.DB, time.Now()))
	require.NoError(t, sign(packTrade(t, "order", 3)), "until the account approves the builder, orders carry no builder")

	_, err = f.d.Admin.ExecContext(ctx, `insert into builder_approval (app_id, venue_account_id, customer_id, account_address, builder_address, max_fee_tenth_bps, status, nonce, approved_at)
		values (?, ?, ?, ?, ?, 100, 'approved', 1, now())`, app.AppID, va.ID, customer.ID, addr, *builder.Address)
	require.NoError(t, err)
	require.ErrorAs(t, sign(packTrade(t, "order", 4)), &mismatch, "once approved, an order without the fee is refused")
	require.Equal(t, BuilderTerms{Address: *builder.Address, Fee: 50}, mismatch.Want)
	require.Equal(t, 1, f.records("customer_id = ? and outcome = 'refused' and reason_code = 'builder_fee_mismatch'", customer.ID))
	require.NoError(t, sign(packBuilderOrder(t, 5, *builder.Address, 50)))
	require.ErrorIs(t, sign(packBuilderOrder(t, 6, *builder.Address, 49)), ErrBuilderFee)
	require.ErrorIs(t, sign(packBuilderOrder(t, 7, someBuilder, 50)), ErrBuilderFee)
	require.ErrorIs(t, sign(packBuilderOrder(t, 8, strings.ToUpper(*builder.Address), 50)), hyperliquid.ErrNotTradeAction)
	require.NoError(t, sign(packTrade(t, "cancel", 9)), "a cancel carries no builder")
	acc, err = signer.TradingCustomer(ctx, addr)
	require.NoError(t, err)
	require.Equal(t, BuilderTerms{Address: *builder.Address, Fee: 50}, acc.Builder)

	require.ErrorIs(t, sign(packModify(t, 7, "3", true, "100")), ErrBuilderFee, "a modify carries no builder, so it may not grow the order")
	require.NoError(t, sign(packModify(t, 7, "1", true, "100")), "a modify that shrinks the order")
	require.NoError(t, sign(packModify(t, 7, "2", true, "101")), "a modify that only moves the price")
	require.ErrorIs(t, sign(packModify(t, 7, "1", false, "100")), ErrBuilderFee, "a modify may not turn the order to the other side")
	require.ErrorIs(t, sign(packModify(t, 8, "1", true, "100")), ErrBuilderFee, "an order that is not open")
	batch, err := rhl.PackAction(map[string]any{"type": "batchModify", "modifies": []map[string]any{
		{"oid": 7, "order": sized(limitOrder(0, true, "100"), "1")},
		{"oid": 7, "order": sized(limitOrder(0, true, "100"), "5")},
	}})
	require.NoError(t, err)
	require.ErrorIs(t, sign(batch), ErrBuilderFee, "every order in a batch modify")

	f.setFee(app, 2, 0, 0)
	require.NoError(t, sign(packTrade(t, "order", 1)), "a fee of zero means no builder again")
	require.NoError(t, sign(packModify(t, 7, "3", true, "100")), "with no fee due a modify may grow the order")

	f.setFee(app, 3, 50, 0)
	referee := testdb.Customer(t, f.d.Admin, app)
	ref := f.refer(app, referee, "25", 30, nil)
	fee, err := EffectiveFee(ctx, f.d.App.DB, app.AppID, referee.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 37, fee, "50 less 25%, rounded down")
	_, err = f.d.Admin.ExecContext(ctx, `update referral set linked_at = now() - interval '31 days' where id = ?`, ref)
	require.NoError(t, err)
	fee, err = EffectiveFee(ctx, f.d.App.DB, app.AppID, referee.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 50, fee, "the discount ends after its days")

	vip := testdb.Customer(t, f.d.Admin, app)
	ref = f.refer(app, vip, "25", 30, "10")
	fee, err = EffectiveFee(ctx, f.d.App.DB, app.AppID, vip.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 45, fee, "a custom code's own discount wins")
	_, err = f.d.Admin.ExecContext(ctx, `update referral set status = 'review', review_reason = 'shared_ip' where id = ?`, ref)
	require.NoError(t, err)
	fee, err = EffectiveFee(ctx, f.d.App.DB, app.AppID, vip.ID, time.Now())
	require.NoError(t, err)
	require.Equal(t, 50, fee, "a link under review earns no discount")
}

// TestBuilderSignatures checks a customer's wallet approves only our builder at the cap, and the builder wallet signs only the claim it was told to and a staff sweep's exact send to the active HyperCore till.
func TestBuilderSignatures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hl, _ := newHyperCore(t)
	signer := NewAddressSigner(f.d.App.DB, f.privy).WithBuilderCap(100)
	app := testdb.App(t, f.d.Admin)
	customer := testdb.Customer(t, f.d.Admin, app)
	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	f.privy.keys[cw.PrivyWalletID] = key
	approve := func(builder string, rate int) error {
		a, err := hl.ApproveBuilderFee(addr, builder, rate, time.Now().UnixMilli())
		require.NoError(t, err)
		td, err := a.TypedData()
		require.NoError(t, err)
		_, err = signer.SignTypedData(ctx, addr, td)
		return err
	}
	other := strings.ToLower(common.BigToAddress(big.NewInt(99)).Hex())
	require.ErrorIs(t, approve(other, 100), ErrCustomerSignature, "no builder wallet yet")
	builder := f.wallet(RoleBuilder, testdb.ChainHyperCore)
	require.NoError(t, approve(*builder.Address, 100))
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'builder_approval' and outcome = 'signed'", addr))
	require.ErrorIs(t, approve(*builder.Address, 50), ErrCustomerSignature, "only at the cap")
	require.ErrorIs(t, approve(other, 100), ErrCustomerSignature, "only our builder")
	a, err := hl.ApproveBuilderFee(addr, *builder.Address, 100, time.Now().UnixMilli())
	require.NoError(t, err)
	td, err := a.TypedData()
	require.NoError(t, err)
	_, err = NewAddressSigner(f.d.App.DB, f.privy).SignTypedData(ctx, addr, td)
	require.ErrorIs(t, err, ErrCustomerSignature, "with no cap set, no approval is signed")

	claim, err := hl.ClaimRewards(*builder.Address, time.Now().UnixMilli())
	require.NoError(t, err)
	_, err = signer.SignTypedData(ctx, *builder.Address, claim.TypedData)
	require.ErrorIs(t, err, ErrBuilderAction, "the builder wallet signs nothing it was not told to")
	trade, err := hl.TradeAction(packTrade(t, "order", 1), time.Now().UnixMilli(), time.Now())
	require.NoError(t, err)
	_, err = signer.SignTypedData(ExpectAction(ctx, claim.ConnectionID), *builder.Address, trade.TypedData)
	require.ErrorIs(t, err, ErrBuilderAction, "not even another L1 action while a claim is expected")
	usd, err := hl.UsdSend(*builder.Address, addr, "1", time.Now().UnixMilli())
	require.NoError(t, err)
	td, err = usd.TypedData()
	require.NoError(t, err)
	_, err = signer.SignTypedData(ctx, *builder.Address, td)
	require.ErrorIs(t, err, ErrBuilderAction)
	sctx := ExpectAction(WithMeta(ctx, Meta{Purpose: PurposeBuilderClaim}), claim.ConnectionID)
	sig, err := signer.SignTypedData(sctx, *builder.Address, claim.TypedData)
	require.NoError(t, err)
	require.NoError(t, checkTypedDataSigner(claim.TypedData, sig, *builder.Address))
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'builder_claim' and outcome = 'signed'", *builder.Address))

	till := f.wallet("till", testdb.ChainHyperCore)
	sweep := model.Movement{
		Kind: "builder_sweep", AssetID: f.assets.USDCHyperCore, Amount: model.NewAmount(250_000_000), Route: "hypercore_action",
		FromPlatformWalletID: &builder.ID, ToPlatformWalletID: &till.ID, IdempotencyKey: uuid.NewString(), Status: "queued",
	}
	f.insert(&sweep)
	sweepLeg := f.leg(sweep, builder)
	sendFrom := func(ctx context.Context, to, amount string) error {
		a, err := hl.UsdSend(*builder.Address, to, amount, time.Now().UnixMilli())
		require.NoError(t, err)
		td, err := a.TypedData()
		require.NoError(t, err)
		_, err = signer.SignTypedData(ctx, *builder.Address, td)
		return err
	}
	swept := ForMovement(ctx, sweep, sweepLeg)
	require.ErrorIs(t, sendFrom(ctx, *till.Address, "250"), ErrBuilderAction, "no sweep is under way")
	require.ErrorIs(t, sendFrom(swept, addr, "250"), ErrBuilderAction, "a sweep goes only to the till it names")
	require.ErrorIs(t, sendFrom(swept, *till.Address, "251"), ErrBuilderAction, "only for the sweep's amount")
	rebalance := sweep
	rebalance.Kind = "till_rebalance"
	require.ErrorIs(t, sendFrom(ForMovement(ctx, rebalance, sweepLeg), *till.Address, "250"), ErrBuilderAction, "only a builder sweep")
	require.NoError(t, sendFrom(swept, *till.Address, "250"))
	require.Equal(t, 1, f.records("wallet_address = ? and purpose = 'usd_send' and outcome = 'signed'", *builder.Address))
	_, err = f.d.Admin.NewUpdate().Model((*model.PlatformWallet)(nil)).Set("status = 'paused'").Set("paused_reason = 'test'").Where("id = ?", till.ID).Exec(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, sendFrom(swept, *till.Address, "250"), ErrBuilderAction, "not to a till that is not active")
}

// These are the venue programs the Solana signer tests allow.
var (
	testJupiter = sol.MustPublicKeyFromBase58("JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4")
	testPhoenix = sol.MustPublicKeyFromBase58("EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih")
	testWorld   = sol.MustPublicKeyFromBase58("prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM")
)

// solanaCustomer is a customer with a Privy Solana wallet and Jupiter, Phoenix and World accounts at its address.
type solanaCustomer struct {
	customer model.Customer
	key      sol.PrivateKey
}

// solanaCustomer creates a customer of app whose Solana wallet holds an account on every Solana venue.
func (f *fixture) solanaCustomer(app model.App) solanaCustomer {
	f.t.Helper()
	customer := testdb.Customer(f.t, f.d.Admin, app)
	key, err := sol.NewRandomPrivateKey()
	require.NoError(f.t, err)
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "sw-" + uuid.NewString(), ChainFamily: "solana", Address: key.PublicKey().String()}
	f.insert(&cw)
	f.privy.mu.Lock()
	f.privy.solKeys[cw.PrivyWalletID] = key
	f.privy.mu.Unlock()
	for _, venue := range []string{"world", "jupiter", "phoenix", "jupiter_pm"} {
		f.insert(&model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: venue, AccountAddress: cw.Address})
	}
	return solanaCustomer{customer: customer, key: key}
}

// venueTx builds an unsigned transaction paid by payer with the given instructions, as the venue's API would return it.
func venueTx(t *testing.T, payer sol.PublicKey, ixs ...sol.Instruction) []byte {
	t.Helper()
	tx, err := sol.NewTransaction(ixs, sol.Hash{9}, sol.TransactionPayer(payer))
	require.NoError(t, err)
	tx.Signatures = make([]sol.Signature, tx.Message.Header.NumRequiredSignatures)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// venueIx is an instruction to program that the customer signs, with a nonce in its data so each message differs.
func venueIx(program, customer sol.PublicKey, nonce byte) sol.Instruction {
	return sol.NewInstruction(program, sol.AccountMetaSlice{sol.Meta(customer).WRITE().SIGNER(), sol.Meta(sol.SysVarClockPubkey)}, []byte{1, nonce})
}

// usdc returns a decimal amount of USDC for an order.
func usdc(s string) *decimal.Decimal {
	d := decimal.RequireFromString(s)
	return &d
}

// TestSolanaTradeSigner checks a customer's Solana wallet signs only venue transactions it pays for alone, with allowed
// programs and no token leaving outside a venue program, within the business's rules, once per message.
func TestSolanaTradeSigner(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	f.enableProduct(app, "spot", nil)
	f.enableProduct(app, "perps", nil)
	f.enableProduct(app, "predictions", nil)
	f.listVenueMarket(app, "jupiter", "spot", "SOL", "listed", 1, true, nil)
	f.listVenueMarket(app, "jupiter", "spot", "OLD", "reduce_only", 1, true, nil)
	f.listVenueMarket(app, "jupiter", "spot", "OFF", "listed", 1, false, nil)
	f.listVenueMarket(app, "phoenix", "perps", "SOL-PERP", "listed", 20, true, 5)
	f.listVenueMarket(app, "world", "predictions", "WIN-YES", "listed", nil, true, nil)
	venues := SolanaVenues{Programs: map[string][]sol.PublicKey{"jupiter": {testJupiter}, "phoenix": {testPhoenix}, "world": {testWorld}}, MaxComputeUnitPrice: 1000}
	rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
	limits := NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000}).WithPredictionVenues(switchedOn("world", "jupiter_pm"))
	signer := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, venues, nil)
	privyCalls := func() int {
		f.privy.mu.Lock()
		defer f.privy.mu.Unlock()
		return f.privy.solanaSigned
	}
	swap := func(c solanaCustomer, requestID string, raw []byte) SolanaSignRequest {
		return SolanaSignRequest{
			AppID: app.AppID, CustomerID: c.customer.ID, Account: c.key.PublicKey().String(), Transaction: raw, RequestID: requestID,
			Order: SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("50")},
		}
	}

	t.Run("a reduce-only swap and a perp order both count toward the daily turnover", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		daily := decimal.NewFromInt(100)
		require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{MaxDailyTurnoverUSDC: &daily}, "test"))
		defer func() {
			require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{}, "test"))
		}()
		order := func(n byte, o SolanaOrder) error {
			program := map[string]sol.PublicKey{"jupiter": testJupiter, "phoenix": testPhoenix}[o.Venue]
			_, err := signer.Sign(ctx, SolanaSignRequest{
				AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(),
				Transaction: venueTx(t, me, venueIx(program, me, n)), RequestID: fmt.Sprintf("turn-%d", n), Order: o,
			})
			return err
		}
		require.NoError(t, order(1, SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("60"), ReduceOnly: true}))
		require.ErrorIs(t, order(2, SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("60")}), ErrTradeRefused, "reduce-only means nothing for a swap")
		require.ErrorIs(t, order(3, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("5"), NotionalUSDC: usdc("60")}), ErrTradeRefused, "a perp order counts too")
		require.NoError(t, order(4, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("5"), NotionalUSDC: usdc("40")}))
		require.NoError(t, order(5, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", ReduceOnly: true}), "a closing perp order is never held to the daily cap")
	})

	t.Run("signs a Jupiter swap with the customer's wallet and replays the same message", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		raw := venueTx(t, me,
			sol.NewInstruction(sol.ComputeBudget, nil, append([]byte{3}, binary.LittleEndian.AppendUint64(nil, 500)...)),
			sol.NewInstruction(sol.SPLAssociatedTokenAccountProgramID, sol.AccountMetaSlice{sol.Meta(me).WRITE().SIGNER()}, []byte{1}),
			venueIx(testJupiter, me, 1))
		before := privyCalls()
		got, err := signer.Sign(ctx, swap(c, "r-1", raw))
		require.NoError(t, err)
		signedTx, err := sol.TransactionFromBytes(got.Transaction)
		require.NoError(t, err)
		msg, err := signedTx.Message.MarshalBinary()
		require.NoError(t, err)
		require.True(t, signedTx.Signatures[0].Verify(me, msg))
		require.Equal(t, signedTx.Signatures[0].String(), got.Signature)

		again, err := signer.Sign(ctx, swap(c, "r-1", raw))
		require.NoError(t, err)
		require.Equal(t, got, again)
		other, err := signer.Sign(ctx, swap(c, "r-2", raw))
		require.NoError(t, err)
		require.Equal(t, got, other, "the same message under a new request id replays the stored signature")
		require.Equal(t, before+1, privyCalls())
		require.Equal(t, 1, f.records("customer_id = ? and purpose = 'trade' and outcome = 'signed' and provider_call_id is not null", c.customer.ID))

		_, err = signer.Sign(ctx, swap(c, "r-1", venueTx(t, me, venueIx(testJupiter, me, 2))))
		require.ErrorIs(t, err, ErrRequestReused)
		require.Equal(t, before+1, privyCalls())
	})

	t.Run("replicas signing the same message at once call Privy once", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		raw := venueTx(t, me, venueIx(testJupiter, me, 3))
		before := privyCalls()
		var wg sync.WaitGroup
		sigs := make(chan string, 8)
		for range 8 {
			replica := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, venues, nil)
			wg.Go(func() {
				got, err := replica.Sign(ctx, swap(c, "same", raw))
				assert.NoError(t, err)
				sigs <- got.Signature
			})
		}
		wg.Wait()
		close(sigs)
		first := <-sigs
		for got := range sigs {
			require.Equal(t, first, got)
		}
		require.Equal(t, before+1, privyCalls())
	})

	t.Run("refuses a transaction the customer does not pay for alone, or that calls other programs or moves tokens", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		stranger := solanaOwnerKey(t)
		transfer := system.NewTransferInstruction(1_000_000, me, stranger).Build()
		splOut := sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{sol.Meta(stranger).WRITE(), sol.Meta(stranger).WRITE(), sol.Meta(me).SIGNER()}, []byte{3, 1, 0, 0, 0, 0, 0, 0, 0})
		splOut2022 := sol.NewInstruction(sol.Token2022ProgramID, sol.AccountMetaSlice{sol.Meta(stranger).WRITE(), sol.Meta(stranger), sol.Meta(stranger).WRITE(), sol.Meta(me).SIGNER()}, []byte{12, 1, 0, 0, 0, 0, 0, 0, 0, 6})
		pricey := sol.NewInstruction(sol.ComputeBudget, nil, append([]byte{3}, binary.LittleEndian.AppendUint64(nil, 1001)...))
		cases := map[string]struct {
			raw  []byte
			says string
		}{
			"foreign fee payer":   {venueTx(t, stranger, venueIx(testJupiter, me, 1)), "fee payer must be the customer"},
			"extra signer":        {venueTx(t, me, venueIx(testJupiter, me, 1), venueIx(testJupiter, stranger, 2)), "only signer"},
			"disallowed program":  {venueTx(t, me, venueIx(testPhoenix, me, 1)), "this venue may not use"},
			"plain SOL transfer":  {venueTx(t, me, transfer), "program 11111111111111111111111111111111"},
			"SPL transfer out":    {venueTx(t, me, venueIx(testJupiter, me, 1), splOut), "token instruction signed by the customer"},
			"Token-2022 transfer": {venueTx(t, me, splOut2022), "token instruction signed by the customer"},
			"compute price":       {venueTx(t, me, pricey, venueIx(testJupiter, me, 1)), "above 1000"},
			"not a transaction":   {[]byte("nope"), "venue's signing rules"},
		}
		before := privyCalls()
		for name, tc := range cases {
			_, err := signer.Sign(ctx, swap(c, "bad-"+name, tc.raw))
			require.ErrorIs(t, err, ErrSolanaTxRefused, name)
			require.ErrorContains(t, err, tc.says, name)
		}
		require.Equal(t, before, privyCalls())
		require.Equal(t, 1, f.records("customer_id = ? and outcome = 'refused' and reason_code = 'solana_tx_refused'", c.customer.ID), "refusals are kept once per window")

		_, err := signer.Sign(ctx, SolanaSignRequest{
			AppID: app.AppID, CustomerID: c.customer.ID, Account: stranger.String(),
			Transaction: venueTx(t, stranger, venueIx(testJupiter, stranger, 1)), RequestID: "x", Order: SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("1")},
		})
		require.ErrorIs(t, err, ErrNoTradingAccount, "an account that is not the customer's")
	})

	t.Run("holds orders to the business's market, order cap and leverage rules", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		order := func(n byte, o SolanaOrder) error {
			program := map[string]sol.PublicKey{"jupiter": testJupiter, "phoenix": testPhoenix, "world": testWorld}[o.Venue]
			_, err := signer.Sign(ctx, SolanaSignRequest{
				AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(),
				Transaction: venueTx(t, me, venueIx(program, me, n)), RequestID: fmt.Sprintf("o-%d", n), Order: o,
			})
			return err
		}
		require.NoError(t, order(1, SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("100000")}))
		require.ErrorIs(t, order(2, SolanaOrder{Venue: "jupiter", Market: "SOL", NotionalUSDC: usdc("100000.01")}), ErrTradeRefused, "over the default cap")
		require.ErrorIs(t, order(3, SolanaOrder{Venue: "jupiter", Market: "SOL"}), ErrTradeRefused, "a swap must say what it spends")
		require.ErrorIs(t, order(4, SolanaOrder{Venue: "jupiter", NotionalUSDC: usdc("1")}), ErrTradeRefused, "a swap must name its market")
		require.ErrorIs(t, order(5, SolanaOrder{Venue: "jupiter", Market: "OFF", NotionalUSDC: usdc("1")}), ErrTradeRefused, "not enabled")
		require.ErrorIs(t, order(6, SolanaOrder{Venue: "jupiter", Market: "OLD", NotionalUSDC: usdc("1")}), ErrTradeRefused, "buying on a reduce-only market")
		require.NoError(t, order(7, SolanaOrder{Venue: "jupiter", Market: "OLD", NotionalUSDC: usdc("0")}), "selling on a reduce-only market")
		require.NoError(t, order(8, SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc("25")}))
		require.NoError(t, order(9, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("5"), NotionalUSDC: usdc("100")}))
		require.ErrorIs(t, order(10, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("6"), NotionalUSDC: usdc("100")}), ErrTradeRefused, "above the app's 5x")
		require.ErrorIs(t, order(11, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP"}), ErrTradeRefused, "an opening perp order names its leverage")
		require.NoError(t, order(12, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", ReduceOnly: true}))
		require.NoError(t, order(13, SolanaOrder{Venue: "phoenix"}), "a cancel or collateral move is not an order")
		require.ErrorIs(t, order(17, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("5")}), ErrTradeRefused, "an opening perp order says what it moves, so the caps apply")
		require.ErrorIs(t, order(18, SolanaOrder{Venue: "phoenix", Market: "SOL-PERP", Leverage: usdc("5"), NotionalUSDC: usdc("100000.01")}), ErrTradeRefused, "a perp order over the default cap")

		capped := decimal.NewFromInt(10)
		require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{MaxOrderUSDC: &capped}, "test"))
		require.ErrorIs(t, order(14, SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc("10.01")}), ErrTradeRefused, "over the app's own cap")
		require.NoError(t, order(15, SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc("10")}))
		require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{}, "test"))

		_, err := f.d.Admin.NewUpdate().Table("app_product").Set("enabled = false").Where("app_id = ?", app.AppID).Where("product = 'predictions'").Exec(ctx)
		require.NoError(t, err)
		require.ErrorIs(t, order(16, SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc("1")}), ErrTradeRefused, "predictions switched off")
		_, err = f.d.Admin.NewUpdate().Table("app_product").Set("enabled = true").Where("app_id = ?", app.AppID).Where("product = 'predictions'").Exec(ctx)
		require.NoError(t, err)
	})

	t.Run("the routes need the solana:sign scope, reply with the signed transaction and map refusals", func(t *testing.T) {
		routing, engine := internalEngine(t, SolanaModule(signer))
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		f.setFee(app, 1, 0, 200)
		f.refer(app, c.customer, "25", 30, nil)
		do := func(method, path, body string, scopes ...string) *httptest.ResponseRecorder {
			token, err := routing.ServiceTokenWithScopes("wallet", scopes...)
			require.NoError(t, err)
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			return w
		}
		path := fmt.Sprintf("/internal/v1/apps/%d/customers/%s/solana/sign", app.AppID, c.customer.ID)
		body := func(raw []byte, requestID string) string {
			return fmt.Sprintf(`{"venue":"jupiter","account":%q,"transaction":%q,"request_id":%q,"market":"SOL","notional_usdc":"12.5"}`,
				me.String(), base64.StdEncoding.EncodeToString(raw), requestID)
		}
		raw := venueTx(t, me, venueIx(testJupiter, me, 1))
		require.Equal(t, http.StatusForbidden, do(http.MethodPost, path, body(raw, "h-1"), httpapi.ScopeInternalRead, httpapi.ScopeHyperliquidSign).Code)
		w := do(http.MethodPost, path, body(raw, "h-1"), httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var view SolanaSignView
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &view))
		signedRaw, err := base64.StdEncoding.DecodeString(view.Transaction)
		require.NoError(t, err)
		signedTx, err := sol.TransactionFromBytes(signedRaw)
		require.NoError(t, err)
		require.Equal(t, signedTx.Signatures[0].String(), view.Signature)

		w = do(http.MethodPost, path, body(venueTx(t, me, venueIx(testJupiter, me, 2)), "h-1"), httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
		require.Equal(t, http.StatusConflict, w.Code)
		require.Contains(t, w.Body.String(), CodeRequestIDReused)
		w = do(http.MethodPost, path, body(venueTx(t, me, venueIx(testPhoenix, me, 3)), "h-2"), httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code)
		require.Contains(t, w.Body.String(), CodeSolanaTxRefused)
		w = do(http.MethodPost, path, `{"venue":"jupiter","account":"nope","transaction":"AA==","request_id":"x"}`, httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
		require.Equal(t, http.StatusBadRequest, w.Code)

		lookup := func(address string, scopes ...string) *httptest.ResponseRecorder {
			return do(http.MethodGet, "/internal/v1/solana/accounts/"+address, "", scopes...)
		}
		require.Equal(t, http.StatusForbidden, lookup(me.String(), httpapi.ScopeInternalRead).Code)
		w = lookup(me.String(), httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
		require.Equal(t, http.StatusOK, w.Code)
		require.JSONEq(t, fmt.Sprintf(`{"app_id":%d,"customer_id":%q,"venues":["jupiter","jupiter_pm","phoenix","world"],"spot_fee_tenth_bps":150}`, app.AppID, c.customer.ID), w.Body.String(),
			"the spot fee less the referee's 25 percent discount")
		require.Equal(t, http.StatusNotFound, lookup(solanaOwner(t), httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign).Code)
		require.Equal(t, http.StatusNotFound, lookup("not-an-address", httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign).Code)

		cases := map[error]int{
			ErrSolanaTxRefused:             http.StatusUnprocessableEntity,
			ErrRequestReused:               http.StatusConflict,
			providercall.ErrKeyReused:      http.StatusConflict,
			ErrTradeRefused:                http.StatusUnprocessableEntity,
			ErrNoTradingAccount:            http.StatusNotFound,
			ErrCustomerNotActive:           http.StatusLocked,
			RateLimitedError{Wait: 1}:      http.StatusTooManyRequests,
			ErrPredictionVenuesUnavailable: http.StatusServiceUnavailable,
		}
		for cause, status := range cases {
			var he *httperror.Error
			require.ErrorAs(t, solanaError(cause), &he, cause.Error())
			require.Equal(t, status, he.Status, cause.Error())
		}
	})
	testdb.LedgerBalanced(t, f.d)
}

// venueSwitches stands in for vendoring's prediction venue switches, or for vendoring being unreachable when err is set.
type venueSwitches struct {
	mu  sync.Mutex
	on  map[string]bool
	err error
}

// switchedOn returns switches with the named prediction venues on for every business.
func switchedOn(venues ...string) *venueSwitches {
	s := &venueSwitches{on: map[string]bool{}}
	for _, v := range venues {
		s.on[v] = true
	}
	return s
}

// set switches a venue on or off and sets the error every read answers with.
func (s *venueSwitches) set(venue string, on bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on[venue], s.err = on, err
}

// Enabled answers from the switches, or fails when err is set.
func (s *venueSwitches) Enabled(_ context.Context, _ int, venue string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[venue], s.err
}

// TestCoSignedPredictionVenues checks pinned co-signers, refused unpinned ones, and that only buys need the venue switched on.
func TestCoSignedPredictionVenues(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	f.enableProduct(app, "predictions", nil)
	f.listVenueMarket(app, "jupiter_pm", "predictions", "PM-YES", "listed", nil, true, nil)
	f.listVenueMarket(app, "world", "predictions", "WIN-YES", "listed", nil, true, nil)
	authority, err := sol.NewRandomPrivateKey()
	require.NoError(t, err)
	testJupiterPM := sol.MustPublicKeyFromBase58("3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp")
	venues := SolanaVenues{
		Programs:            map[string][]sol.PublicKey{"jupiter": {testJupiter}, "world": {testWorld}, "jupiter_pm": {testJupiterPM}},
		MaxComputeUnitPrice: 1000,
		CoSigners:           map[string][]sol.PublicKey{"world": {}, "jupiter_pm": {authority.PublicKey()}},
	}
	switches := switchedOn("world", "jupiter_pm")
	rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
	limits := NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000}).WithPredictionVenues(switches)
	signer := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, venues, nil)
	c := f.solanaCustomer(app)
	me := c.key.PublicKey()
	n := byte(0)
	coSignedTx := func(program sol.PublicKey, coSigners ...sol.PublicKey) *sol.Transaction {
		t.Helper()
		n++
		metas := sol.AccountMetaSlice{sol.Meta(me).WRITE().SIGNER()}
		for _, k := range coSigners {
			metas = append(metas, sol.Meta(k).SIGNER())
		}
		tx, err := sol.NewTransaction([]sol.Instruction{sol.NewInstruction(program, metas, []byte{1, n})}, sol.Hash{9}, sol.TransactionPayer(me))
		require.NoError(t, err)
		tx.Signatures = make([]sol.Signature, tx.Message.Header.NumRequiredSignatures)
		return tx
	}
	coSign := func(tx *sol.Transaction, slot int, key sol.PrivateKey) {
		t.Helper()
		msg, err := tx.Message.MarshalBinary()
		require.NoError(t, err)
		tx.Signatures[slot], err = key.Sign(msg)
		require.NoError(t, err)
	}
	raw := func(tx *sol.Transaction) []byte {
		t.Helper()
		out, err := tx.MarshalBinary()
		require.NoError(t, err)
		return out
	}
	signWith := func(s *SolanaTradeSigner, venue, market, notional string, tx []byte, requestID string) (*sol.Transaction, error) {
		got, err := s.Sign(ctx, SolanaSignRequest{
			AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(), Transaction: tx, RequestID: requestID,
			Order: SolanaOrder{Venue: venue, Market: market, NotionalUSDC: usdc(notional)},
		})
		if err != nil {
			return nil, err
		}
		signed, err := sol.TransactionFromBytes(got.Transaction)
		require.NoError(t, err)
		require.Equal(t, signed.Signatures[0].String(), got.Signature)
		return signed, nil
	}
	sign := func(venue, market string, tx []byte, requestID string) (*sol.Transaction, error) {
		return signWith(signer, venue, market, "5", tx, requestID)
	}
	verified := func(tx *sol.Transaction, slot int) bool {
		msg, err := tx.Message.MarshalBinary()
		require.NoError(t, err)
		return tx.Signatures[slot].Verify(tx.Message.AccountKeys[slot], msg)
	}

	t.Run("keeps Jupiter's co-signature on a jupiter_pm order, live and on replay, even when Privy drops it", func(t *testing.T) {
		tx := coSignedTx(testJupiterPM, authority.PublicKey())
		coSign(tx, 1, authority)
		f.privy.mu.Lock()
		f.privy.dropOthers = true
		f.privy.mu.Unlock()
		defer func() {
			f.privy.mu.Lock()
			f.privy.dropOthers = false
			f.privy.mu.Unlock()
		}()
		signed, err := sign("jupiter_pm", "PM-YES", raw(tx), "pm-1")
		require.NoError(t, err)
		require.True(t, verified(signed, 0), "the customer signed its own slot")
		require.Equal(t, tx.Signatures[1], signed.Signatures[1], "Jupiter's signature is kept")
		again, err := sign("jupiter_pm", "PM-YES", raw(tx), "pm-1")
		require.NoError(t, err)
		require.Equal(t, signed.Signatures, again.Signatures)
	})

	t.Run("refuses World's Lander until it is pinned, then leaves its slot empty for the Lander to fill", func(t *testing.T) {
		lander := solanaOwnerKey(t)
		_, err := sign("world", "WIN-YES", raw(coSignedTx(testWorld, lander)), "w-unpinned")
		require.ErrorIs(t, err, ErrSolanaTxRefused)
		require.ErrorContains(t, err, "while no co-signer is pinned")
		pinned := venues
		pinned.CoSigners = map[string][]sol.PublicKey{"world": {lander}, "jupiter_pm": {authority.PublicKey()}}
		landerSigner := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, pinned, nil)
		signed, err := signWith(landerSigner, "world", "WIN-YES", "5", raw(coSignedTx(testWorld, lander)), "w-1")
		require.NoError(t, err)
		require.True(t, verified(signed, 0))
		require.Len(t, signed.Signatures, 2)
		require.True(t, signed.Signatures[1].IsZero(), "the Lander's slot stays empty")
	})

	t.Run("refuses a signer the venue does not add, a filled customer slot and a co-signature that does not verify", func(t *testing.T) {
		stranger, err := sol.NewRandomPrivateKey()
		require.NoError(t, err)
		ownFilled := coSignedTx(testJupiterPM, authority.PublicKey())
		coSign(ownFilled, 0, c.key)
		forged := coSignedTx(testJupiterPM, authority.PublicKey())
		coSign(forged, 1, stranger)
		cases := map[string]struct {
			venue, market string
			tx            *sol.Transaction
			says          string
		}{
			"unpinned co-signer":       {"jupiter_pm", "PM-YES", coSignedTx(testJupiterPM, stranger.PublicKey()), "is not one of jupiter_pm's co-signers"},
			"unpinned World co-signer": {"world", "WIN-YES", coSignedTx(testWorld, solanaOwnerKey(t)), "only signer of a world transaction"},
			"co-signer on a swap":      {"jupiter", "SOL", coSignedTx(testJupiter, authority.PublicKey()), "only signer"},
			"customer slot filled":     {"jupiter_pm", "PM-YES", ownFilled, "must come empty"},
			"forged co-signature":      {"jupiter_pm", "PM-YES", forged, "does not verify"},
		}
		for name, tc := range cases {
			_, err := sign(tc.venue, tc.market, raw(tc.tx), "bad-"+name)
			require.ErrorIs(t, err, ErrSolanaTxRefused, name)
			require.ErrorContains(t, err, tc.says, name)
		}
	})

	t.Run("signs buys only while vendoring has the venue on and fails closed, while sells always go through", func(t *testing.T) {
		order := func(s *SolanaTradeSigner, notional, id string) error {
			tx := coSignedTx(testJupiterPM, authority.PublicKey())
			coSign(tx, 1, authority)
			_, err := signWith(s, "jupiter_pm", "PM-YES", notional, raw(tx), id)
			return err
		}
		switches.set("jupiter_pm", false, nil)
		require.ErrorIs(t, order(signer, "5", "buy-off"), ErrTradeRefused, "a buy on a venue switched off")
		require.NoError(t, order(signer, "0", "sell-off"), "a sell on a venue switched off")
		switches.set("jupiter_pm", true, errors.New("vendoring is down"))
		require.ErrorIs(t, order(signer, "5", "buy-down"), ErrPredictionVenuesUnavailable, "a buy fails closed")
		require.NoError(t, order(signer, "0", "sell-down"), "a sell never reads the switches")
		switches.set("jupiter_pm", true, nil)
		require.NoError(t, order(signer, "5", "buy-on"))

		unwired := NewSolanaTradeSigner(f.d.App.DB, f.privy, NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000}), venues, nil)
		require.ErrorIs(t, order(unwired, "5", "buy-unwired"), ErrPredictionVenuesUnavailable, "no vendoring configured")
		require.NoError(t, order(unwired, "0", "sell-unwired"), "a sell needs no vendoring")
	})
}

// solanaOwnerKey returns a fresh Solana public key.
func solanaOwnerKey(t *testing.T) sol.PublicKey {
	t.Helper()
	return sol.MustPublicKeyFromBase58(solanaOwner(t))
}

// TestTradeCaps checks each opening order's USDC is held to the order cap and a customer's signed orders over 24
// hours to the daily turnover cap, on Hyperliquid and Solana venues alike, with per-business overrides, and that a
// retry of a signed order or a closing order is never refused.
func TestTradeCaps(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hl, _ := newHyperCore(t)
	app := testdb.App(t, f.d.Admin)
	f.enablePerps(app, nil)
	f.enableProduct(app, "predictions", nil)
	f.listMarket(app, "BTC", "listed", nil, true, nil)
	f.listVenueMarket(app, "world", "predictions", "WIN-YES", "listed", nil, true, nil)
	rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
	limits := NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000, MaxDailyTurnoverUSDC: decimal.NewFromInt(150_000)}).WithPredictionVenues(switchedOn("world"))
	signer := NewTradeSigner(f.d.App.DB, f.privy, hl, limits, nil)
	customer := testdb.Customer(t, f.d.Admin, app)
	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	f.privy.mu.Lock()
	f.privy.keys[cw.PrivyWalletID] = key
	f.privy.mu.Unlock()
	f.insert(&model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr})
	nonce := time.Now().UnixMilli()
	sign := func(w testWire) (TradeRequest, error) {
		nonce++
		req := TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packOrders(t, w), Nonce: nonce}
		_, err := signer.Sign(ctx, req)
		return req, err
	}
	buy := func(size string) testWire { return sized(limitOrder(0, true, "100"), size) }
	closing := func(size string) testWire {
		return testWire{Asset: 0, Price: "100", Size: size, ReduceOnly: true, OrderType: map[string]any{"limit": map[string]any{"tif": "Gtc"}}}
	}

	t.Run("an order over the default order cap is refused", func(t *testing.T) {
		_, err := sign(buy("1000.01"))
		require.ErrorIs(t, err, ErrTradeRefused, "100,001 USDC is over the 100,000 default")
		_, err = sign(closing("2000"))
		require.NoError(t, err, "a closing order is never held to the order cap")
	})
	t.Run("orders crossing the default daily turnover are refused, and a retry of a signed one is not", func(t *testing.T) {
		first, err := sign(buy("1000"))
		require.NoError(t, err, "exactly the order cap; the closing order before it does not count")
		_, err = sign(buy("500.01"))
		require.ErrorIs(t, err, ErrTradeRefused, "100,000 signed today and 50,001 more is over the 150,000 cap")
		_, err = sign(buy("500"))
		require.NoError(t, err, "exactly the daily cap")
		_, err = signer.Sign(ctx, first)
		require.NoError(t, err, "a retry of a signed order is not counted twice")
		_, err = sign(closing("1"))
		require.NoError(t, err, "a closing order is never held to the daily cap")
	})
	t.Run("a business's own caps apply to Hyperliquid and Solana orders together", func(t *testing.T) {
		orderCap, dailyCap := decimal.NewFromInt(500), decimal.NewFromInt(1000)
		require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{MaxOrderUSDC: &orderCap, MaxDailyTurnoverUSDC: &dailyCap}, "tight"))
		view, err := limits.limitsFor(ctx, app.AppID)
		require.NoError(t, err)
		require.True(t, view.MaxDailyTurnoverUSDC.Equal(dailyCap))

		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		solSigner := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, SolanaVenues{Programs: map[string][]sol.PublicKey{"world": {testWorld}}, MaxComputeUnitPrice: 1000}, nil)
		predict := func(n byte, amount string) (SolanaSignRequest, error) {
			req := SolanaSignRequest{
				AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(), Transaction: venueTx(t, me, venueIx(testWorld, me, n)),
				RequestID: fmt.Sprintf("p-%d", n), Order: SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc(amount)},
			}
			_, err := solSigner.Sign(ctx, req)
			return req, err
		}
		_, err = predict(1, "500.01")
		require.ErrorIs(t, err, ErrTradeRefused, "over the business's order cap")
		first, err := predict(2, "500")
		require.NoError(t, err)
		_, err = predict(3, "500")
		require.NoError(t, err, "exactly the business's daily cap")
		_, err = predict(4, "0.01")
		require.ErrorIs(t, err, ErrTradeRefused, "crossing the business's daily cap")
		_, err = solSigner.Sign(ctx, first)
		require.NoError(t, err, "a replay of a signed transaction is not counted twice")
		require.Equal(t, 2, f.records("customer_id = ? and outcome = 'signed' and summary->>'notional_usdc' = '500'", c.customer.ID), "each signed order keeps its USDC with its signature")
		require.NoError(t, limits.Check(ctx, app.AppID, 0, addr, mustTrade(t, hl, packOrders(t, buy("5")))), "500 USDC is within the business's order cap")
		require.ErrorIs(t, limits.Check(ctx, app.AppID, 0, addr, mustTrade(t, hl, packOrders(t, buy("5.01")))), ErrTradeRefused, "501 USDC is over the business's 500 order cap")
	})
}

// mustTrade decodes a packed trading action with a fresh nonce.
func mustTrade(t *testing.T, hl TradeBuilder, packed []byte) hyperliquid.TradeAction {
	t.Helper()
	a, err := hl.TradeAction(packed, time.Now().UnixMilli(), time.Now())
	require.NoError(t, err)
	return a
}

// TestTurnoverCapUnderLoad checks orders sent at the same moment that together pass a customer's daily turnover cap are
// signed only as far as the cap allows, on Hyperliquid and Solana alike, that an order which cannot get the customer's
// turnover lock in time is refused with 429, and that a replay of a signed order never waits for that lock.
func TestTurnoverCapUnderLoad(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hl, _ := newHyperCore(t)
	app := testdb.App(t, f.d.Admin)
	f.enablePerps(app, nil)
	f.enableProduct(app, "predictions", nil)
	f.listMarket(app, "BTC", "listed", nil, true, nil)
	f.listVenueMarket(app, "world", "predictions", "WIN-YES", "listed", nil, true, nil)
	orderCap, dailyCap := decimal.NewFromInt(500), decimal.NewFromInt(1000)
	require.NoError(t, SetAppTradingLimits(ctx, f.d.App.DB, app.AppID, f.staff.ID, AppTradingLimits{MaxOrderUSDC: &orderCap, MaxDailyTurnoverUSDC: &dailyCap}, "load"))
	newLimits := func(wait time.Duration) *TradeLimits {
		rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
		return NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000, TurnoverWait: wait}).WithPredictionVenues(switchedOn("world"))
	}
	limits := newLimits(30 * time.Second)
	f.privy.mu.Lock()
	f.privy.slow = 100 * time.Millisecond
	f.privy.mu.Unlock()
	const orders, fit = 6, 3
	burst := func(t *testing.T, sign func(i int) error) {
		t.Helper()
		errs := make([]error, orders)
		var wg sync.WaitGroup
		for i := range orders {
			wg.Go(func() { errs[i] = sign(i) })
		}
		wg.Wait()
		signedN := 0
		for _, err := range errs {
			if err == nil {
				signedN++
				continue
			}
			require.ErrorIs(t, err, ErrTradeRefused)
		}
		require.Equal(t, fit, signedN, "300 USDC orders under a 1,000 USDC daily cap: exactly three fit")
	}

	customer := testdb.Customer(t, f.d.Admin, app)
	key, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	cw := model.CustomerWallet{AppID: app.AppID, CustomerID: customer.ID, PrivyWalletID: "cw-" + uuid.NewString(), ChainFamily: "evm", Address: addr}
	f.insert(&cw)
	f.privy.mu.Lock()
	f.privy.keys[cw.PrivyWalletID] = key
	f.privy.mu.Unlock()
	f.insert(&model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: addr})
	base := time.Now().UnixMilli()
	order := func(nonce int64, size string) TradeRequest {
		return TradeRequest{AppID: app.AppID, CustomerID: customer.ID, Action: packOrders(t, sized(limitOrder(0, true, "100"), size)), Nonce: nonce}
	}
	signer := NewTradeSigner(f.d.App.DB, f.privy, hl, limits, nil)
	var mu sync.Mutex
	var signedReqs []TradeRequest

	t.Run("Hyperliquid orders sent at once stop at the daily cap", func(t *testing.T) {
		burst(t, func(i int) error {
			req := order(base+int64(i), "3")
			_, err := signer.Sign(ctx, req)
			if err == nil {
				mu.Lock()
				signedReqs = append(signedReqs, req)
				mu.Unlock()
			}
			return err
		})
		require.Equal(t, fit, f.records("customer_id = ? and outcome = 'signed'", customer.ID))
	})
	t.Run("Solana orders sent at once stop at the daily cap", func(t *testing.T) {
		c := f.solanaCustomer(app)
		me := c.key.PublicKey()
		solSigner := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, SolanaVenues{Programs: map[string][]sol.PublicKey{"world": {testWorld}}, MaxComputeUnitPrice: 1000}, nil)
		burst(t, func(i int) error {
			_, err := solSigner.Sign(ctx, SolanaSignRequest{
				AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(), Transaction: venueTx(t, me, venueIx(testWorld, me, byte(i))),
				RequestID: fmt.Sprintf("load-%d", i), Order: SolanaOrder{Venue: "world", Market: "WIN-YES", NotionalUSDC: usdc("300")},
			})
			return err
		})
		require.Equal(t, fit, f.records("customer_id = ? and outcome = 'signed'", c.customer.ID), "this customer has a turnover of its own")
	})
	t.Run("a busy turnover lock refuses a new order with 429 but not a replay", func(t *testing.T) {
		f.privy.mu.Lock()
		f.privy.slow = 0
		f.privy.mu.Unlock()
		quick := NewTradeSigner(f.d.App.DB, f.privy, hl, newLimits(50*time.Millisecond), nil)
		tx, err := f.d.App.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, lock.AdvisoryXact(ctx, tx, turnoverLockName(app.AppID, customer.ID)))
		_, err = quick.Sign(ctx, order(base+100, "1"))
		require.ErrorIs(t, err, ErrTurnoverBusy)
		var he *httperror.Error
		require.ErrorAs(t, tradeError(err), &he)
		require.Equal(t, http.StatusTooManyRequests, he.Status)
		_, err = quick.Sign(ctx, signedReqs[0])
		require.NoError(t, err, "a replay of a signed order skips the turnover lock")
		require.NoError(t, tx.Rollback())
		_, err = quick.Sign(ctx, order(base+100, "1"))
		require.NoError(t, err, "once the lock is free the order fits exactly under the cap")
		require.Equal(t, fit+1, f.records("customer_id = ? and outcome = 'signed'", customer.ID))
	})
}

// phoenixWithdrawTx builds a Phoenix withdrawal the way routing does: token accounts, the approval, the withdrawal and the Ember conversion.
func phoenixWithdrawTx(t *testing.T, me, mint, source, delegate sol.PublicKey, approved uint64) []byte {
	t.Helper()
	return phoenixWithdrawTxTo(t, me, mint, source, delegate, approved, approved, me)
}

// phoenixWithdrawTxTo builds a Phoenix withdrawal whose Ember conversion turns converted into USDC paid to payee's USDC account.
func phoenixWithdrawTxTo(t *testing.T, me, mint, source, delegate sol.PublicKey, approved, converted uint64, payee sol.PublicKey) []byte {
	t.Helper()
	usdcMint := sol.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v")
	canonical, _, err := sol.FindAssociatedTokenAddress(me, mint)
	require.NoError(t, err)
	usdcATA, _, err := sol.FindAssociatedTokenAddress(payee, usdcMint)
	require.NoError(t, err)
	approve := sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{sol.Meta(source).WRITE(), sol.Meta(delegate), sol.Meta(me).SIGNER()},
		binary.LittleEndian.AppendUint64([]byte{4}, approved))
	ember := sol.NewInstruction(solana.EmberProgram, sol.AccountMetaSlice{
		sol.Meta(me).SIGNER(), sol.Meta(solana.EmberState(solana.PhoenixProgram)), sol.Meta(usdcMint), sol.Meta(mint).WRITE(),
		sol.Meta(usdcATA).WRITE(), sol.Meta(canonical).WRITE(), sol.Meta(solanaOwnerKey(t)).WRITE(), sol.Meta(sol.TokenProgramID),
	}, binary.LittleEndian.AppendUint64(append(solana.TagEmberWithdraw[:], 1), converted))
	return venueTx(t, me, approve, venueIx(testPhoenix, me, 7), ember)
}

// phoenixRegistrationTx builds a registration Phoenix's onboarder co-signs: register_trader for trader, paid by me, and the capability grant.
func phoenixRegistrationTx(t *testing.T, me, onboarder, trader sol.PublicKey, extra ...sol.Instruction) []byte {
	t.Helper()
	data := binary.LittleEndian.AppendUint32(slices.Clone(solana.TagRegisterTrader[:]), 128)
	data = append(binary.LittleEndian.AppendUint32(data, 0), 0, 0)
	stranger := solanaOwnerKey(t)
	register := sol.NewInstruction(solana.PhoenixProgram, sol.AccountMetaSlice{
		sol.Meta(solana.PhoenixProgram), sol.Meta(stranger), sol.Meta(stranger), sol.Meta(me).WRITE().SIGNER(), sol.Meta(me),
		sol.Meta(trader).WRITE(), sol.Meta(sol.SystemProgramID),
	}, data)
	grant := sol.NewInstruction(solana.PhoenixProgram, sol.AccountMetaSlice{
		sol.Meta(solana.PhoenixProgram), sol.Meta(stranger), sol.Meta(stranger), sol.Meta(onboarder).SIGNER(), sol.Meta(solanaOwnerKey(t)).WRITE(),
		sol.Meta(trader).WRITE(), sol.Meta(solanaOwnerKey(t)).WRITE(), sol.Meta(solanaOwnerKey(t)).WRITE(),
	}, append(slices.Clone(solana.TagSetCapabilitiesDelegated[:]), 6, 0, 0, 0, 0, 1, 1, 1, 3, 1, 2, 1, 4, 1, 5, 1))
	return venueTx(t, me, append([]sol.Instruction{register, grant}, extra...)...)
}

// TestPhoenixSolanaSigning checks a Phoenix withdrawal may approve only the Ember state for exactly its amount from the
// customer's own canonical-token account, and only Phoenix's onboarder may co-sign, only a registration of the customer's own account.
func TestPhoenixSolanaSigning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := testdb.App(t, f.d.Admin)
	f.enableProduct(app, "perps", nil)
	onboarder := solanaOwnerKey(t)
	venues := SolanaVenues{Programs: map[string][]sol.PublicKey{"jupiter": {testJupiter}, "phoenix": {testPhoenix, solana.EmberProgram}, "world": {testWorld}}, MaxComputeUnitPrice: 1000, Onboarder: onboarder}
	rates := middleware.NewMemoryRateLimitStore(100, time.Minute)
	limits := NewTradeLimits(f.d.App.DB, newMarkets(), rates, TradeLimitsConfig{SignRPS: 1000, SignBurst: 1000}).WithPredictionVenues(switchedOn("world", "jupiter_pm"))
	signer := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, venues, nil)
	c := f.solanaCustomer(app)
	me := c.key.PublicKey()
	mint := solanaOwnerKey(t)
	canonical, _, err := sol.FindAssociatedTokenAddress(me, mint)
	require.NoError(t, err)
	ember := solana.EmberState(solana.PhoenixProgram)
	n := 0
	sign := func(venue string, raw []byte, move *SolanaCollateral) (SolanaSignature, error) {
		n++
		return signer.Sign(ctx, SolanaSignRequest{
			AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(), Transaction: raw,
			RequestID: fmt.Sprintf("px-%d", n), Order: SolanaOrder{Venue: venue}, Collateral: move,
		})
	}
	withdraw := &SolanaCollateral{Kind: collateralWithdraw, Amount: 5_000_000}

	t.Run("an honest withdrawal is signed", func(t *testing.T) {
		got, err := sign("phoenix", phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_000), withdraw)
		require.NoError(t, err)
		tx, err := sol.TransactionFromBytes(got.Transaction)
		require.NoError(t, err)
		require.NoError(t, tx.VerifySignatures())
	})

	t.Run("any other approval is refused", func(t *testing.T) {
		otherATA, _, err := sol.FindAssociatedTokenAddress(solanaOwnerKey(t), mint)
		require.NoError(t, err)
		cases := map[string]struct {
			raw   []byte
			venue string
			move  *SolanaCollateral
		}{
			"wrong delegate":       {phoenixWithdrawTx(t, me, mint, canonical, solanaOwnerKey(t), 5_000_000), "phoenix", withdraw},
			"wrong source":         {phoenixWithdrawTx(t, me, mint, otherATA, ember, 5_000_000), "phoenix", withdraw},
			"larger amount":        {phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_001), "phoenix", withdraw},
			"USDC paid elsewhere":  {phoenixWithdrawTxTo(t, me, mint, canonical, ember, 5_000_000, 5_000_000, solanaOwnerKey(t)), "phoenix", withdraw},
			"converts less":        {phoenixWithdrawTxTo(t, me, mint, canonical, ember, 5_000_000, 1, me), "phoenix", withdraw},
			"no collateral move":   {phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_000), "phoenix", nil},
			"a deposit":            {phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_000), "phoenix", &SolanaCollateral{Kind: collateralDeposit, Amount: 5_000_000}},
			"another venue":        {phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_000), "jupiter", withdraw},
			"another venue no ask": {venueTx(t, me, sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{sol.Meta(canonical).WRITE(), sol.Meta(ember), sol.Meta(me).SIGNER()}, binary.LittleEndian.AppendUint64([]byte{4}, 5_000_000)), venueIx(testJupiter, me, 1)), "jupiter", nil},
		}
		for name, tc := range cases {
			_, err := sign(tc.venue, tc.raw, tc.move)
			require.ErrorIs(t, err, ErrSolanaTxRefused, name)
		}
	})

	t.Run("a registration Phoenix's onboarder co-signs is signed by the customer only", func(t *testing.T) {
		trader := solana.PhoenixTrader(solana.PhoenixProgram, me, 0, 0)
		got, err := sign("phoenix", phoenixRegistrationTx(t, me, onboarder, trader), nil)
		require.NoError(t, err)
		tx, err := sol.TransactionFromBytes(got.Transaction)
		require.NoError(t, err)
		require.Len(t, tx.Signatures, 2)
		msg, err := tx.Message.MarshalBinary()
		require.NoError(t, err)
		require.True(t, tx.Signatures[0].Verify(me, msg))
		require.True(t, tx.Signatures[1].IsZero())
	})

	t.Run("any other co-signed transaction is refused", func(t *testing.T) {
		trader := solana.PhoenixTrader(solana.PhoenixProgram, me, 0, 0)
		stranger := solanaOwnerKey(t)
		unconfigured := NewSolanaTradeSigner(f.d.App.DB, f.privy, limits, SolanaVenues{Programs: venues.Programs, MaxComputeUnitPrice: 1000}, nil)
		_, err := unconfigured.Sign(ctx, SolanaSignRequest{
			AppID: app.AppID, CustomerID: c.customer.ID, Account: me.String(), Transaction: phoenixRegistrationTx(t, me, onboarder, trader),
			RequestID: "px-unconfigured", Order: SolanaOrder{Venue: "phoenix"},
		})
		require.ErrorIs(t, err, ErrSolanaTxRefused, "no onboarder configured")
		cases := map[string]struct {
			raw   []byte
			venue string
		}{
			"another co-signer":       {phoenixRegistrationTx(t, me, stranger, trader), "phoenix"},
			"another trader account":  {phoenixRegistrationTx(t, me, onboarder, solana.PhoenixTrader(solana.PhoenixProgram, stranger, 0, 0)), "phoenix"},
			"a token instruction too": {phoenixRegistrationTx(t, me, onboarder, trader, sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{sol.Meta(stranger).WRITE()}, []byte{9})), "phoenix"},
			"a trade too":             {phoenixRegistrationTx(t, me, onboarder, trader, venueIx(testPhoenix, me, 9)), "phoenix"},
			"another venue":           {phoenixRegistrationTx(t, me, onboarder, trader), "jupiter"},
		}
		for name, tc := range cases {
			_, err := sign(tc.venue, tc.raw, nil)
			require.ErrorIs(t, err, ErrSolanaTxRefused, name)
		}
	})

	t.Run("the route reads the collateral move and refuses a malformed one", func(t *testing.T) {
		routing, engine := internalEngine(t, SolanaModule(signer))
		path := fmt.Sprintf("/internal/v1/apps/%d/customers/%s/solana/sign", app.AppID, c.customer.ID)
		post := func(requestID, collateral string) *httptest.ResponseRecorder {
			token, err := routing.ServiceTokenWithScopes("wallet", httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
			require.NoError(t, err)
			raw := phoenixWithdrawTx(t, me, mint, canonical, ember, 5_000_000)
			body := fmt.Sprintf(`{"venue":"phoenix","account":%q,"transaction":%q,"request_id":%q,"collateral":%s}`, me.String(), base64.StdEncoding.EncodeToString(raw), requestID, collateral)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			return w
		}
		w := post("route-1", `{"kind":"withdraw","amount":"5000000"}`)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, http.StatusUnprocessableEntity, post("route-2", `{"kind":"withdraw","amount":"5000001"}`).Code)
		require.Equal(t, http.StatusBadRequest, post("route-3", `{"kind":"withdraw","amount":"5.5"}`).Code)
		require.Equal(t, http.StatusBadRequest, post("route-4", `{"kind":"borrow","amount":"5000000"}`).Code)
	})
}
