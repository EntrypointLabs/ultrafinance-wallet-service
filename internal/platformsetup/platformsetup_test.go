// Checks platform setup against a real database as the uf_platform role, with fakes for Privy and the Base
// chain: a Safe reserve is stored once with its predicted address and activates only when the chain holds its
// exact signers; a till is made in Privy once however often it is retried, and its policy always locks reserve
// pulls to itself; a spending limit is proposed once and turns active or drifts with what the chain holds; float
// rules upsert; pausing and resuming change nothing when repeated. The ledger still nets to zero at the end.

package platformsetup

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/float"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// chainABI holds the read-only Safe and Allowance Module calls the fake chain answers.
const chainABI = `[
{"type":"function","name":"getOwners","inputs":[],"outputs":[{"name":"","type":"address[]"}]},
{"type":"function","name":"getThreshold","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"nonce","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"isModuleEnabled","inputs":[{"name":"m","type":"address"}],"outputs":[{"name":"","type":"bool"}]},
{"type":"function","name":"getTokenAllowance","inputs":[{"name":"s","type":"address"},{"name":"d","type":"address"},{"name":"t","type":"address"}],"outputs":[{"name":"","type":"uint256[5]"}]}
]`

// fakeChain answers Safe reads from fields the test sets.
type fakeChain struct {
	abi       abi.ABI
	owners    []common.Address
	threshold int64
	allowance [5]*big.Int
}

// newFakeChain builds a fake chain with no Safe on it yet.
func newFakeChain(t *testing.T) *fakeChain {
	parsed, err := abi.JSON(strings.NewReader(chainABI))
	require.NoError(t, err)
	zero := big.NewInt(0)
	return &fakeChain{abi: parsed, allowance: [5]*big.Int{zero, zero, zero, zero, zero}}
}

// Call answers one contract read by its function selector.
func (f *fakeChain) Call(_ context.Context, _ common.Address, data []byte, _ *big.Int) ([]byte, error) {
	m, err := f.abi.MethodById(data[:4])
	if err != nil {
		return nil, err
	}
	switch m.Name {
	case "getOwners":
		return m.Outputs.Pack(f.owners)
	case "getThreshold":
		return m.Outputs.Pack(big.NewInt(f.threshold))
	case "nonce":
		return m.Outputs.Pack(big.NewInt(7))
	case "isModuleEnabled":
		return m.Outputs.Pack(false)
	}
	return m.Outputs.Pack(f.allowance)
}

// fakeSolana holds Solana accounts in memory, keyed by address, and hands out one fixed block hash.
type fakeSolana struct {
	mu       sync.Mutex
	accounts map[string][]byte
}

// AccountData returns an account's data, or nil when it does not exist.
func (f *fakeSolana) AccountData(_ context.Context, address string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[address], nil
}

// LatestBlockhash returns a fixed block hash.
func (f *fakeSolana) LatestBlockhash(context.Context) (solana.Blockhash, error) {
	return solana.Blockhash{Hash: sol.Hash{1}.String(), LastValidBlockHeight: 100}, nil
}

// set stores an account's data, or deletes the account when data is nil.
func (f *fakeSolana) set(key sol.PublicKey, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data == nil {
		delete(f.accounts, key.String())
		return
	}
	f.accounts[key.String()] = data
}

// solKey derives a stable test key from a name.
func solKey(name string) sol.PrivateKey {
	sum := sha256.Sum256([]byte(name))
	return sol.PrivateKey(ed25519.NewKeyFromSeed(sum[:]))
}

// anchorAccount starts an account's data with the Anchor prefix of its type.
func anchorAccount(name string) []byte {
	sum := sha256.Sum256([]byte("account:" + name))
	return slices.Clone(sum[:8])
}

// appendKeys appends a Borsh vec of public keys.
func appendKeys(b []byte, keys []sol.PublicKey) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(keys)))
	for _, k := range keys {
		b = append(b, k[:]...)
	}
	return b
}

// programConfigAccount encodes the Squads program config account that names the creation fee treasury.
func programConfigAccount(treasury sol.PublicKey) []byte {
	b := append(anchorAccount("ProgramConfig"), make([]byte, 32)...)
	b = binary.LittleEndian.AppendUint64(b, 0)
	return append(b, treasury[:]...)
}

// multisigAccount encodes a Squads multisig with no config authority or time lock and every member fully permitted.
func multisigAccount(createKey sol.PublicKey, threshold uint16, index uint64, members []sol.PublicKey) []byte {
	b := append(anchorAccount("Multisig"), createKey[:]...)
	b = append(b, make([]byte, 32)...)
	b = binary.LittleEndian.AppendUint16(b, threshold)
	b = binary.LittleEndian.AppendUint32(b, 0)
	b = binary.LittleEndian.AppendUint64(b, index)
	b = binary.LittleEndian.AppendUint64(b, 0)
	b = append(b, 0, 255)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(members)))
	for _, m := range members {
		b = append(append(b, m[:]...), squads.PermAll)
	}
	return b
}

// spendingLimitAccount encodes a Squads spending limit as the program stores it.
func spendingLimitAccount(multisig sol.PublicKey, l squads.SpendingLimit, remaining uint64, lastReset int64) []byte {
	b := append(anchorAccount("SpendingLimit"), multisig[:]...)
	b = append(b, l.CreateKey[:]...)
	b = append(b, l.VaultIndex)
	b = append(b, l.Mint[:]...)
	b = binary.LittleEndian.AppendUint64(b, l.Amount)
	b = append(b, uint8(l.Period))
	b = binary.LittleEndian.AppendUint64(b, remaining)
	b = binary.LittleEndian.AppendUint64(b, uint64(lastReset))
	b = append(b, 255)
	b = appendKeys(b, l.Members)
	return appendKeys(b, l.Destinations)
}

// fakePrivy stores wallets and policies in memory and counts creates.
type fakePrivy struct {
	mu       sync.Mutex
	wallets  map[string]*privy.Wallet
	policies []privy.PolicyInput
	creates  int
	attached map[string][]string
}

// CreateWallet makes a wallet with a fixed address for its external id.
func (f *fakePrivy) CreateWallet(_ context.Context, _ string, req privy.CreateWalletRequest) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	addr := "0xAbCd00000000000000000000000000000000" + "0001"
	if req.ChainType == privy.ChainSolana {
		addr = solKey("privy:" + req.ExternalID).PublicKey().String()
	}
	w := &privy.Wallet{ID: "pw_" + req.ExternalID, Address: addr, ChainType: req.ChainType, ExternalID: req.ExternalID, PolicyIDs: req.PolicyIDs}
	f.wallets[req.ExternalID] = w
	return w, nil
}

// FindWalletByExternalID returns a stored wallet or Privy's not found error.
func (f *fakePrivy) FindWalletByExternalID(_ context.Context, _ privy.ChainType, externalID string) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w, ok := f.wallets[externalID]; ok {
		return w, nil
	}
	return nil, privy.ErrNotFound
}

// CreatePolicy stores the policy input and returns it with an id.
func (f *fakePrivy) CreatePolicy(_ context.Context, key string, in privy.PolicyInput) (*privy.Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies = append(f.policies, in)
	return &privy.Policy{ID: "pol_" + key, Rules: in.Rules}, nil
}

// CreateAggregation returns an aggregation with an id.
func (f *fakePrivy) CreateAggregation(_ context.Context, key string, in privy.AggregationInput) (*privy.Aggregation, error) {
	return &privy.Aggregation{ID: "agg_" + key, AggregationInput: in}, nil
}

// UpdateWallet records which policies are attached to a wallet.
func (f *fakePrivy) UpdateWallet(_ context.Context, walletID string, req privy.UpdateWalletRequest) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached[walletID] = *req.PolicyIDs
	return &privy.Wallet{ID: walletID}, nil
}

// GetWallet returns a wallet with the policies attached to it.
func (f *fakePrivy) GetWallet(_ context.Context, walletID string) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &privy.Wallet{ID: walletID, PolicyIDs: f.attached[walletID]}, nil
}

// fakeIntents records intent calls in memory.
type fakeIntents struct {
	mu        sync.Mutex
	begun     []string
	succeeded map[string]string
}

// Begin records an intent.
func (f *fakeIntents) Begin(_ context.Context, in Intent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begun = append(f.begun, in.IdempotencyKey)
	return nil
}

// MarkSucceeded records an intent's outcome.
func (f *fakeIntents) MarkSucceeded(_ context.Context, key, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.succeeded[key] = ref
	return nil
}

// MarkFailed accepts a failed intent.
func (f *fakeIntents) MarkFailed(context.Context, string, string) error {
	return nil
}

// fakeApprover records each till it was asked to approve and can be told to fail.
type fakeApprover struct {
	mu    sync.Mutex
	tills []uuid.UUID
	usdc  []string
	fail  error
}

// ApproveCCTP records the till and USDC address, or fails.
func (a *fakeApprover) ApproveCCTP(_ context.Context, _ bun.Tx, _ model.Chain, till model.PlatformWallet, usdc string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail != nil {
		return a.fail
	}
	a.tills, a.usdc = append(a.tills, till.ID), append(a.usdc, usdc)
	return nil
}

// fixture holds one test's database, fakes, service and staff caller.
type fixture struct {
	d        testdb.DB
	assets   testdb.Assets
	chain    *fakeChain
	solana   *fakeSolana
	privy    *fakePrivy
	intents  *fakeIntents
	approver *fakeApprover
	svc      *Service
	caller   Caller
}

// newFixture builds a seeded database, the fakes and the service running as uf_platform.
func newFixture(t *testing.T) fixture {
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	staff := testdb.PlatformUser(t, d.Admin, httpapi.StaffEngineer)
	f := fixture{
		d: d, assets: assets, chain: newFakeChain(t), solana: &fakeSolana{accounts: map[string][]byte{}},
		privy:    &fakePrivy{wallets: map[string]*privy.Wallet{}, attached: map[string][]string{}},
		intents:  &fakeIntents{succeeded: map[string]string{}},
		approver: &fakeApprover{},
		caller:   Caller{User: staff},
	}
	f.svc = New(d.Platform.DB, Config{Network: "testnet", SquadsSecret: []byte(strings.Repeat("s", 32)), Approver: f.approver},
		f.privy, f.intents, map[string]EVMChain{testdb.ChainBase: f.chain}, f.solana)
	t.Cleanup(func() { testdb.LedgerBalanced(t, d) })
	return f
}

// signerInputs returns three Base signers.
func signerInputs() []SignerInput {
	return []SignerInput{
		{Label: "a", Address: "0x1111111111111111111111111111111111111111", Device: "hardware_wallet"},
		{Label: "b", Address: "0x2222222222222222222222222222222222222222", Device: "hardware_wallet"},
		{Label: "c", Address: "0x3333333333333333333333333333333333333333", Device: "mobile_wallet"},
	}
}

// activeBaseReserve creates the Base reserve and activates it against a chain holding its exact signers.
func (f fixture) activeBaseReserve(t *testing.T) ReserveView {
	ctx := context.Background()
	view, _, err := f.svc.CreateReserve(ctx, f.caller, CreateReserveRequest{
		ChainID: testdb.ChainBase, Label: "Base reserve", DeploySalt: "reserve-base-1", Threshold: 2, Signers: signerInputs(),
	})
	require.NoError(t, err)
	for _, s := range signerInputs() {
		f.chain.owners = append(f.chain.owners, common.HexToAddress(s.Address))
	}
	f.chain.threshold = 2
	view, err = f.svc.ActivateReserve(ctx, f.caller, view.Wallet.ID)
	require.NoError(t, err)
	return view
}

// TestSafeReserve checks the predicted address, idempotent create, a refused second salt and on-chain activation.
func TestSafeReserve(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	req := CreateReserveRequest{ChainID: testdb.ChainBase, Label: "Base reserve", DeploySalt: "reserve-base-1", Threshold: 2, Signers: signerInputs()}

	first, created, err := f.svc.CreateReserve(ctx, f.caller, req)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, first.SafeDeploy)
	require.Equal(t, statusProvisioning, first.Wallet.Status)
	require.Len(t, first.Signers, 3)
	owners := []common.Address{common.HexToAddress(req.Signers[0].Address), common.HexToAddress(req.Signers[1].Address), common.HexToAddress(req.Signers[2].Address)}
	plan, err := safe.PlanDeployment(safe.BaseSepolia, owners, 2, req.DeploySalt)
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(plan.Address.Hex()), *first.Wallet.Address)

	again, created, err := f.svc.CreateReserve(ctx, f.caller, req)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.Wallet.ID, again.Wallet.ID)
	require.Len(t, again.Signers, 3)

	other := req
	other.DeploySalt = "reserve-base-2"
	_, _, err = f.svc.CreateReserve(ctx, f.caller, other)
	require.ErrorIs(t, err, errReserveTaken)

	f.chain.owners, f.chain.threshold = owners[:2], 2
	_, err = f.svc.ActivateReserve(ctx, f.caller, first.Wallet.ID)
	require.ErrorIs(t, err, errReserveMismatch)

	f.chain.owners = owners
	active, err := f.svc.ActivateReserve(ctx, f.caller, first.Wallet.ID)
	require.NoError(t, err)
	require.Equal(t, statusActive, active.Wallet.Status)
	for _, s := range active.Signers {
		require.Equal(t, statusActive, s.Status)
	}
	repeat, err := f.svc.ActivateReserve(ctx, f.caller, first.Wallet.ID)
	require.NoError(t, err)
	require.Equal(t, active.Wallet.ActivatedAt, repeat.Wallet.ActivatedAt)
}

// TestTillWalletAndPolicy checks a till is made in Privy once and its policy always locks reserve pulls to itself.
func TestTillWalletAndPolicy(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	req := CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"}

	till, created, err := f.svc.CreateWallet(ctx, f.caller, "till:base:1", req)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, statusProvisioning, till.Status)
	require.Equal(t, strings.ToLower(*till.Address), *till.Address)
	require.Empty(t, f.privy.policies[0].Rules)

	again, created, err := f.svc.CreateWallet(ctx, f.caller, "till:base:1", req)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, till.ID, again.ID)
	require.Equal(t, 1, f.privy.creates)

	max := "5000000000"
	policy := PolicyRequest{Recipients: []string{"0x5555555555555555555555555555555555555555"}, MaxPerTransfer: &max}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:1", policy)
	require.ErrorIs(t, err, errNeedsReserve)

	reserve := f.activeBaseReserve(t)
	daily := "20000000000"
	policy.DailyCap = &daily
	applied, err := f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:1", policy)
	require.NoError(t, err)
	require.Equal(t, statusActive, applied.Wallet.Status)
	require.NotEmpty(t, applied.AggregationID)
	require.Equal(t, []string{applied.PolicyID}, f.privy.attached[*till.PrivyWalletID])

	last := f.privy.policies[len(f.privy.policies)-1]
	var pull *privy.Rule
	for i := range last.Rules {
		if strings.HasPrefix(last.Rules[i].Name, "Pull from the reserve") {
			pull = &last.Rules[i]
		}
	}
	require.NotNil(t, pull)
	values := map[string]any{}
	for _, c := range pull.Conditions {
		values[c.Field] = c.Value
	}
	require.Equal(t, *till.Address, values["executeAllowanceTransfer.to"])
	require.Equal(t, *till.Address, values["executeAllowanceTransfer.delegate"])
	require.Equal(t, *reserve.Wallet.Address, values["executeAllowanceTransfer.safe"])
	require.Equal(t, strings.ToLower(safe.BaseSepolia.AllowanceModule.Hex()), values["to"])
	require.Len(t, f.intents.succeeded, 2)
}

// TestBuilderWalletAndPolicy checks the builder wallet lives only on HyperCore and its policy lets it sign only L1 actions and usdSend to our HyperCore tills.
func TestBuilderWalletAndPolicy(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_, _, err := f.svc.CreateWallet(ctx, f.caller, "builder:base", CreateWalletRequest{Role: roleBuilder, ChainID: testdb.ChainBase, Label: "builder"})
	require.ErrorIs(t, err, errBuilderChain)

	builder, created, err := f.svc.CreateWallet(ctx, f.caller, "builder:core", CreateWalletRequest{Role: roleBuilder, ChainID: testdb.ChainHyperCore, Label: "builder"})
	require.NoError(t, err)
	require.True(t, created)
	applied, err := f.svc.ApplyPolicy(ctx, f.caller, builder.ID, "builder:policy", PolicyRequest{})
	require.NoError(t, err)
	require.Equal(t, statusActive, applied.Wallet.Status)
	last := f.privy.policies[len(f.privy.policies)-1]
	require.Equal(t, "Hyperliquid L1 actions (fee claim)", last.Rules[0].Name)
	for _, r := range last.Rules[1:] {
		require.Equal(t, privy.ActionDeny, r.Action, r.Name, "with no HyperCore till yet the builder sends nothing")
	}

	_, err = f.svc.ApplyPolicy(ctx, f.caller, builder.ID, "builder:policy:mine", PolicyRequest{Recipients: []string{"0x5555555555555555555555555555555555555555"}})
	require.ErrorIs(t, err, errBuilderRecipients, "staff cannot point the builder anywhere")
	tillAddr := "0x00000000000000000000000000000000000000c1"
	till := model.PlatformWallet{Role: roleTill, ChainID: testdb.ChainHyperCore, Custody: custodyPrivy, Label: "core till", Address: &tillAddr, PrivyWalletID: &tillAddr}
	_, err = f.d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	_, err = f.svc.ApplyPolicy(ctx, f.caller, builder.ID, "builder:policy:2", PolicyRequest{})
	require.NoError(t, err)
	last = f.privy.policies[len(f.privy.policies)-1]
	require.Equal(t, "usdSend to our HyperCore till", last.Rules[1].Name)
	require.Equal(t, privy.ActionAllow, last.Rules[1].Action)
	var dest any
	for _, c := range last.Rules[1].Conditions {
		if c.Field == "destination" {
			dest = c.Value
		}
	}
	require.Equal(t, []string{*till.Address}, dest, "the builder may send only to our HyperCore till")

	_, _, err = f.svc.CreateWallet(ctx, f.caller, "builder:core:2", CreateWalletRequest{Role: roleBuilder, ChainID: testdb.ChainHyperCore, Label: "second builder"})
	require.Error(t, err, "there is one builder wallet")
}

// TestCCTPTillIsApprovedOnActivation checks a till that may burn through CCTP is activated only after its one-time approval.
func TestCCTPTillIsApprovedOnActivation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.activeBaseReserve(t)
	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:cctp", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)
	core, _, err := f.svc.CreateWallet(ctx, f.caller, "till:hypercore:cctp", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainHyperCore, Label: "HyperCore till"})
	require.NoError(t, err)
	max, daily := "5000000000", "20000000000"
	policy := PolicyRequest{
		Recipients: []string{"0x5555555555555555555555555555555555555555"}, MaxPerTransfer: &max, DailyCap: &daily,
		CCTPDestinations: []CCTPDestination{{ChainID: testdb.ChainHyperCore, Address: *core.Address}},
	}

	f.approver.fail = errors.New("node down")
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:cctp", policy)
	require.Error(t, err)
	still, err := f.svc.Wallet(ctx, till.ID)
	require.NoError(t, err)
	require.Equal(t, statusProvisioning, still.Status)

	f.approver.fail = nil
	applied, err := f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:cctp", policy)
	require.NoError(t, err)
	require.Equal(t, statusActive, applied.Wallet.Status)
	again, err := f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:cctp", policy)
	require.NoError(t, err)
	require.Equal(t, statusActive, again.Wallet.Status)
	require.Equal(t, []uuid.UUID{till.ID}, f.approver.tills)
	var usdc model.Asset
	require.NoError(t, f.d.Admin.NewSelect().Model(&usdc).Where("id = ?", f.assets.USDCBase).Scan(ctx))
	require.Equal(t, []string{*usdc.ContractAddress}, f.approver.usdc)
}

// TestCCTPBurnRoutesArePinned checks a till's CCTP burns are allowed only to our own live tills on other chains, each
// rule pinning the Circle domain, the mint recipient, the caller and the hook, and counted in its own daily aggregation.
func TestCCTPBurnRoutesArePinned(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.activeBaseReserve(t)
	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:routes", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)
	core, _, err := f.svc.CreateWallet(ctx, f.caller, "till:hypercore:routes", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainHyperCore, Label: "HyperCore till"})
	require.NoError(t, err)
	solTill, _, err := f.svc.CreateWallet(ctx, f.caller, "till:solana:routes", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainSolana, Label: "Solana till"})
	require.NoError(t, err)
	max, daily := "5000000000", "20000000000"
	base := PolicyRequest{Recipients: []string{"0x5555555555555555555555555555555555555555"}, MaxPerTransfer: &max, DailyCap: &daily}

	stranger := base
	stranger.CCTPDestinations = []CCTPDestination{{ChainID: testdb.ChainHyperCore, Address: "0x6666666666666666666666666666666666666666"}}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:stranger", stranger)
	require.ErrorIs(t, err, errCCTPNotTill, "a burn may only reach one of our own tills")
	same := base
	same.CCTPDestinations = []CCTPDestination{{ChainID: testdb.ChainBase, Address: *till.Address}}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:same", same)
	require.ErrorIs(t, err, errCCTPSameChain)
	noCap := base
	noCap.DailyCap = nil
	noCap.CCTPDestinations = []CCTPDestination{{ChainID: testdb.ChainHyperCore, Address: *core.Address}}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:nocap", noCap)
	require.ErrorIs(t, err, errCCTPDailyCap)

	good := base
	good.CCTPDestinations = []CCTPDestination{{ChainID: testdb.ChainHyperCore, Address: *core.Address}, {ChainID: testdb.ChainSolana, Address: *solTill.Address}}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:routes", good)
	require.NoError(t, err)
	last := f.privy.policies[len(f.privy.policies)-1]
	burns := map[string]map[string]any{}
	for _, r := range last.Rules {
		if strings.HasPrefix(r.Name, "CCTP deposit") {
			values := map[string]any{}
			for _, c := range r.Conditions {
				values[c.Field] = c.Value
			}
			burns[r.Name] = values
		}
	}
	require.Len(t, burns, 2)
	addrs, _ := cctp.AddressesFor(cctp.Testnet)
	forwarder := hexutil.Encode(common.LeftPadBytes(addrs.CctpForwarder.Bytes(), 32))
	hook := burns["CCTP depositForBurnWithHook route 1"]
	require.Equal(t, "19", hook["depositForBurnWithHook.destinationDomain"])
	require.Equal(t, forwarder, hook["depositForBurnWithHook.mintRecipient"])
	require.Equal(t, forwarder, hook["depositForBurnWithHook.destinationCaller"])
	require.Equal(t, hexutil.Encode(cctp.ForwardHookData(common.HexToAddress(*core.Address), cctp.HyperCoreDexPerp)), hook["depositForBurnWithHook.hookData"])
	require.Contains(t, hook, "aggregation.agg_depositForBurnWithHook_"+till.ID.String()+"_policy-routes")
	plain := burns["CCTP depositForBurn route 2"]
	require.Equal(t, "5", plain["depositForBurn.destinationDomain"])
	owner := sol.MustPublicKeyFromBase58(*solTill.Address)
	require.Equal(t, hexutil.Encode(owner[:]), plain["depositForBurn.destinationCaller"])
	require.NotEqual(t, plain["depositForBurn.destinationCaller"], plain["depositForBurn.mintRecipient"], "on Solana the mint lands in the owner's USDC account")
	require.Contains(t, plain, "aggregation.agg_depositForBurn_"+till.ID.String()+"_policy-routes")
}

// TestHyperCoreTillWithdrawalsArePinned checks the HyperCore till may withdraw through Circle only to our own tills, with the exact recipient and hook.
func TestHyperCoreTillWithdrawalsArePinned(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.activeBaseReserve(t)
	core, _, err := f.svc.CreateWallet(ctx, f.caller, "till:hypercore:out", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainHyperCore, Label: "HyperCore till"})
	require.NoError(t, err)
	baseTill, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:in", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)
	req := PolicyRequest{
		Recipients:      []string{"0x5555555555555555555555555555555555555555"},
		CCTPWithdrawals: []CCTPDestination{{ChainID: testdb.ChainBase, Address: "0x7777777777777777777777777777777777777777"}},
	}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, core.ID, "policy:out:stranger", req)
	require.ErrorIs(t, err, errCCTPNotTill)

	req.CCTPWithdrawals = []CCTPDestination{{ChainID: testdb.ChainBase, Address: *baseTill.Address}}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, core.ID, "policy:out", req)
	require.NoError(t, err)
	last := f.privy.policies[len(f.privy.policies)-1]
	var found bool
	for _, r := range last.Rules {
		if !strings.HasPrefix(r.Name, "CCTP withdrawal") {
			continue
		}
		found = true
		values := map[string]any{}
		for _, c := range r.Conditions {
			values[c.Field] = c.Value
		}
		require.Equal(t, "6", values["destinationChainId"])
		require.Equal(t, strings.ToLower(*baseTill.Address), values["destinationRecipient"])
		require.Equal(t, "0x", values["data"])
	}
	require.True(t, found)
}

// TestSpendingLimit checks a limit is proposed once, refuses a different amount, and syncs or drifts with the chain.
func TestSpendingLimit(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.activeBaseReserve(t)
	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:2", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)
	req := SpendingLimitRequest{TillWalletID: till.ID, AssetID: f.assets.USDCBase, Amount: "100000000000", PeriodSeconds: 86400}

	first, created, err := f.svc.ProposeSpendingLimit(ctx, f.caller, req)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, statusProposed, first.Status)
	require.NotNil(t, first.SafeProposal)
	require.Equal(t, "7", first.SafeProposal.Nonce)

	again, created, err := f.svc.ProposeSpendingLimit(ctx, f.caller, req)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, first.SafeProposal.SafeTxHash, again.SafeProposal.SafeTxHash, "asking again hands out the same transaction")
	var tracked []model.ReserveProposal
	require.NoError(t, f.d.Admin.NewSelect().Model(&tracked).Where("purpose = 'spending_limit'").Where("reference_id = ?", first.ID).Scan(ctx))
	require.Len(t, tracked, 1, "the reserve transaction is tracked once for the worker")
	require.Equal(t, "7", tracked[0].SafeNonce.String())
	require.Equal(t, strings.ToLower(first.SafeProposal.SafeTxHash), *tracked[0].SafeTxHash)

	bigger := req
	bigger.Amount = "200000000000"
	_, _, err = f.svc.ProposeSpendingLimit(ctx, f.caller, bigger)
	require.ErrorIs(t, err, errLimitDiffers)

	synced, err := f.svc.SyncSpendingLimit(ctx, f.caller, first.ID)
	require.NoError(t, err)
	require.Equal(t, statusProposed, synced.Status)

	f.chain.allowance[0], f.chain.allowance[2] = big.NewInt(100_000_000_000), big.NewInt(1440)
	synced, err = f.svc.SyncSpendingLimit(ctx, f.caller, first.ID)
	require.NoError(t, err)
	require.Equal(t, statusActive, synced.Status)
	require.NotNil(t, synced.OnchainRef)
	require.Nil(t, synced.DriftDetectedAt)

	f.chain.allowance[0] = big.NewInt(1)
	drifted, err := f.svc.SyncSpendingLimit(ctx, f.caller, first.ID)
	require.NoError(t, err)
	require.NotNil(t, drifted.DriftDetectedAt)
}

// TestFloatRulesAndPause checks float rules upsert and refuse bad levels, and pausing and resuming repeat safely.
func TestFloatRulesAndPause(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	reserve := f.activeBaseReserve(t)
	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:3", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)

	rule := FloatRuleRequest{SourceWalletID: reserve.Wallet.ID, LowWater: "1000", Target: "5000"}
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.NoError(t, err)
	cap := "2000"
	rule.Target, rule.MaxPerTransfer = "9000", &cap
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.NoError(t, err)
	rules, err := f.svc.FloatRules(ctx, till.ID)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, model.NewAmount(9000), rules[0].Target)
	require.Equal(t, "2000", rules[0].MaxPerTransfer.String())
	require.Nil(t, rules[0].HighWater)
	high := "9000"
	rule.HighWater = &high
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.ErrorIs(t, err, errHighBelowTarget, "a ceiling at target would sweep the till below it")
	high = "20000"
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.NoError(t, err)
	rules, err = f.svc.FloatRules(ctx, till.ID)
	require.NoError(t, err)
	require.Equal(t, "20000", rules[0].HighWater.String())

	rule.LowWater = "9000"
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.ErrorIs(t, err, errLowAboveTarget)
	rule.LowWater, rule.SourceWalletID = "1", till.ID
	_, err = f.svc.SetFloatRule(ctx, f.caller, till.ID, f.assets.USDCBase, rule)
	require.ErrorIs(t, err, errSourceIsTill)

	_, err = f.svc.Pause(ctx, f.caller, till.ID, "test")
	require.ErrorIs(t, err, errStatusMove)
	for range 2 {
		paused, err := f.svc.Pause(ctx, f.caller, reserve.Wallet.ID, "incident")
		require.NoError(t, err)
		require.Equal(t, statusPaused, paused.Status)
	}
	for range 2 {
		resumed, err := f.svc.Resume(ctx, f.caller, reserve.Wallet.ID)
		require.NoError(t, err)
		require.Equal(t, statusActive, resumed.Status)
	}
	_, err = f.svc.Wallet(ctx, uuid.New())
	require.True(t, errors.Is(err, store.ErrNotFound))
}

// TestPeriodsAndExternalIDs checks which spending limit periods each multisig accepts and how external ids are made.
func TestPeriodsAndExternalIDs(t *testing.T) {
	require.NoError(t, checkPeriod(custodySafe, 86400))
	require.ErrorIs(t, checkPeriod(custodySafe, 90), errBadSafePeriod)
	require.ErrorIs(t, checkPeriod(custodySafe, 65536*60), errBadSafePeriod)
	require.NoError(t, checkPeriod(custodySquads, 7*86400))
	require.ErrorIs(t, checkPeriod(custodySquads, 3600), errBadSquadPeriod)

	id, err := externalID(roleTill, "till:base 1")
	require.NoError(t, err)
	require.Equal(t, "uf_till_till-base-1", id)
	_, err = externalID(roleTill, strings.Repeat("x", 130))
	require.ErrorIs(t, err, errBadExternalID)
}

// replicas runs fn on n goroutines at once, each with its own service sharing the database, like n copies of the service.
func (f fixture) replicas(t *testing.T, n int, fn func(svc *Service) error) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		svc := New(f.d.Platform.DB, f.svc.cfg, f.privy, f.intents, f.svc.evm, f.solana)
		wg.Go(func() { errs <- fn(svc) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

// auditCount returns how many platform audit events have the given action.
func (f fixture) auditCount(t *testing.T, action string) int {
	t.Helper()
	n, err := f.d.Admin.NewSelect().Table("audit_event").Where("scope_type = 'platform'").Where("action = ?", action).Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// TestReplicasActExactlyOnce runs every write as five replicas at once and checks each takes effect exactly once.
func TestReplicasActExactlyOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	const n = 5
	req := CreateReserveRequest{ChainID: testdb.ChainBase, Label: "Base reserve", DeploySalt: "reserve-base-1", Threshold: 2, Signers: signerInputs()}
	f.replicas(t, n, func(svc *Service) error {
		_, _, err := svc.CreateReserve(ctx, f.caller, req)
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.reserve_created"))
	reserve, err := f.svc.repo.liveReserve(ctx, f.d.Admin, testdb.ChainBase)
	require.NoError(t, err)
	signers, err := f.svc.repo.liveSigners(ctx, f.d.Admin, reserve.ID)
	require.NoError(t, err)
	require.Len(t, signers, 3)

	for _, s := range signerInputs() {
		f.chain.owners = append(f.chain.owners, common.HexToAddress(s.Address))
	}
	f.chain.threshold = 2
	f.replicas(t, n, func(svc *Service) error {
		_, err := svc.ActivateReserve(ctx, f.caller, reserve.ID)
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.reserve_activated"))

	var tillID uuid.UUID
	var mu sync.Mutex
	f.replicas(t, n, func(svc *Service) error {
		w, _, err := svc.CreateWallet(ctx, f.caller, "till:base:replicas", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
		mu.Lock()
		tillID = w.ID
		mu.Unlock()
		return err
	})
	require.Equal(t, 1, f.privy.creates)
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.created"))

	max := "5000000000"
	f.replicas(t, n, func(svc *Service) error {
		_, err := svc.ApplyPolicy(ctx, f.caller, tillID, "policy:replicas", PolicyRequest{Recipients: []string{"0x5555555555555555555555555555555555555555"}, MaxPerTransfer: &max})
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.policy_applied"))

	limitReq := SpendingLimitRequest{TillWalletID: tillID, AssetID: f.assets.USDCBase, Amount: "100000000000", PeriodSeconds: 86400}
	f.replicas(t, n, func(svc *Service) error {
		_, _, err := svc.ProposeSpendingLimit(ctx, f.caller, limitReq)
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "spending_limit.proposed"))
	limits, err := f.svc.SpendingLimits(ctx)
	require.NoError(t, err)
	require.Len(t, limits, 1)

	f.chain.allowance[0], f.chain.allowance[2] = big.NewInt(100_000_000_000), big.NewInt(1440)
	f.replicas(t, n, func(svc *Service) error {
		_, err := svc.SyncSpendingLimit(ctx, f.caller, limits[0].ID)
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "spending_limit.synced"))

	f.replicas(t, n, func(svc *Service) error {
		_, err := svc.Pause(ctx, f.caller, reserve.ID, "incident")
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.paused"))
}

// signerByAddress returns the status of the live or removed signer with an address in a reserve view.
func signerByAddress(view ReserveView, address string) string {
	for _, s := range view.Signers {
		if s.SignerAddress == address {
			return s.Status
		}
	}
	return statusRemoved
}

// TestSafeSignerChangesAfterActivation checks add, remove and swap on a live Safe return owner changes and take
// effect only once the chain shows them, and that an unknown owner or a removal below the threshold is refused.
func TestSafeSignerChangesAfterActivation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	reserve := f.activeBaseReserve(t)
	id := reserve.Wallet.ID
	a, b, c := signerInputs()[0], signerInputs()[1], signerInputs()[2]
	d := SignerInput{Label: "d", Address: "0x4444444444444444444444444444444444444444", Device: "other"}
	e := SignerInput{Label: "e", Address: "0x5555555555555555555555555555555555555555", Device: "other"}

	for range 2 {
		view, err := f.svc.AddSigner(ctx, f.caller, id, AddSignerRequest{SignerInput: d})
		require.NoError(t, err)
		require.NotNil(t, view.SafeProposal)
		require.Equal(t, *reserve.Wallet.Address, view.SafeProposal.To)
		require.Equal(t, statusProposed, signerByAddress(view, d.Address))
	}
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.signer_added"))

	view, err := f.svc.SyncSigners(ctx, f.caller, id)
	require.NoError(t, err)
	require.Equal(t, statusProposed, signerByAddress(view, d.Address))
	f.chain.owners = append(f.chain.owners, common.HexToAddress(d.Address))
	f.replicas(t, 5, func(svc *Service) error {
		_, err := svc.SyncSigners(ctx, f.caller, id)
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "platform_wallet.signers_synced"))
	view, err = f.svc.Reserve(ctx, id)
	require.NoError(t, err)
	require.Equal(t, statusActive, signerByAddress(view, d.Address))

	aID := view.Signers[0].ID
	view, err = f.svc.RemoveSigner(ctx, f.caller, id, aID, "")
	require.NoError(t, err)
	require.NotNil(t, view.SafeProposal)
	require.Equal(t, statusActive, signerByAddress(view, a.Address))
	f.chain.owners = f.chain.owners[1:]
	view, err = f.svc.SyncSigners(ctx, f.caller, id)
	require.NoError(t, err)
	require.Equal(t, statusRemoved, signerByAddress(view, a.Address))

	bID := view.Signers[0].ID
	view, err = f.svc.SwapSigner(ctx, f.caller, id, bID, AddSignerRequest{SignerInput: e})
	require.NoError(t, err)
	require.NotNil(t, view.SafeProposal)
	f.chain.owners[0] = common.HexToAddress(e.Address)
	view, err = f.svc.SyncSigners(ctx, f.caller, id)
	require.NoError(t, err)
	require.Equal(t, statusRemoved, signerByAddress(view, b.Address))
	require.Equal(t, statusActive, signerByAddress(view, e.Address))

	f.chain.owners = append(f.chain.owners, common.HexToAddress("0x6666666666666666666666666666666666666666"))
	_, err = f.svc.SyncSigners(ctx, f.caller, id)
	require.ErrorIs(t, err, errReserveMismatch)
	f.chain.owners = f.chain.owners[:len(f.chain.owners)-1]

	var cID uuid.UUID
	for _, s := range view.Signers {
		if s.SignerAddress == c.Address {
			cID = s.ID
		}
	}
	_, err = f.svc.RemoveSigner(ctx, f.caller, id, cID, "")
	require.NoError(t, err)
	f.chain.owners = []common.Address{common.HexToAddress(d.Address), common.HexToAddress(e.Address)}
	view, err = f.svc.SyncSigners(ctx, f.caller, id)
	require.NoError(t, err)
	require.Len(t, view.Signers, 2)
	_, err = f.svc.RemoveSigner(ctx, f.caller, id, view.Signers[0].ID, "")
	require.ErrorIs(t, err, errBelowThreshold)
}

// TestRevokeSafeSpendingLimit checks revoking returns the allowance deletion until the chain drops it, then marks
// the limit revoked once, and a new limit for the same till can be proposed afterwards.
func TestRevokeSafeSpendingLimit(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.activeBaseReserve(t)
	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:base:revoke", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainBase, Label: "Base till"})
	require.NoError(t, err)
	req := SpendingLimitRequest{TillWalletID: till.ID, AssetID: f.assets.USDCBase, Amount: "100000000000", PeriodSeconds: 86400}
	limit, _, err := f.svc.ProposeSpendingLimit(ctx, f.caller, req)
	require.NoError(t, err)
	f.chain.allowance[0], f.chain.allowance[2] = big.NewInt(100_000_000_000), big.NewInt(1440)
	_, err = f.svc.SyncSpendingLimit(ctx, f.caller, limit.ID)
	require.NoError(t, err)

	pending, err := f.svc.RevokeSpendingLimit(ctx, f.caller, limit.ID, "")
	require.NoError(t, err)
	require.Equal(t, statusActive, pending.Status)
	require.NotNil(t, pending.SafeProposal)
	chain, err := f.svc.repo.chain(ctx, f.d.Admin, testdb.ChainBase)
	require.NoError(t, err)
	d, err := safeDeployment(chain)
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(d.AllowanceModule.Hex()), pending.SafeProposal.To)

	f.chain.allowance[0] = big.NewInt(0)
	f.replicas(t, 5, func(svc *Service) error {
		v, err := svc.RevokeSpendingLimit(ctx, f.caller, limit.ID, "")
		if err == nil && v.Status != statusRevoked {
			err = errors.New("limit not revoked")
		}
		return err
	})
	require.Equal(t, 1, f.auditCount(t, "spending_limit.revoked"))
	limits, err := f.svc.SpendingLimits(ctx)
	require.NoError(t, err)
	require.Empty(t, limits)

	again, created, err := f.svc.ProposeSpendingLimit(ctx, f.caller, req)
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, limit.ID, again.ID)
}

// TestGasWallets checks a HyperCore gas wallet is refused with its own error and the Solana gas wallet may only pay
// fees for our programs, never the system program.
func TestGasWallets(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_, _, err := f.svc.CreateWallet(ctx, f.caller, "gas:core", CreateWalletRequest{Role: roleGas, ChainID: testdb.ChainHyperCore, Label: "core gas"})
	require.ErrorIs(t, err, errHyperCoreGas)

	gas, _, err := f.svc.CreateWallet(ctx, f.caller, "gas:sol", CreateWalletRequest{Role: roleGas, ChainID: testdb.ChainSolana, Label: "sol gas"})
	require.NoError(t, err)
	_, err = f.svc.ApplyPolicy(ctx, f.caller, gas.ID, "gas-sol-1", PolicyRequest{})
	require.NoError(t, err)
	in := f.privy.policies[len(f.privy.policies)-1]
	require.Equal(t, privy.ChainSolana, in.ChainType)
	for _, r := range in.Rules {
		for _, c := range r.Conditions {
			if c.Field == "programId" {
				require.Contains(t, c.Value, squads.ProgramID.String())
				require.NotContains(t, c.Value, sol.SystemProgramID.String())
				require.NotContains(t, c.Value, sol.TokenProgramID.String())
			}
		}
	}
}

// TestSquadsReserveEndToEnd walks a Squads reserve through a fake program config and multisig: create, activate,
// propose and sync a till's spending limit, read what is left after a due reset, change a signer, and revoke.
func TestSquadsReserveEndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	treasury := solKey("treasury").PublicKey()
	f.solana.set(squads.ProgramConfigPDA(), programConfigAccount(treasury))
	keys := []sol.PublicKey{solKey("s1").PublicKey(), solKey("s2").PublicKey(), solKey("s3").PublicKey()}
	var inputs []SignerInput
	for i, k := range keys {
		inputs = append(inputs, SignerInput{Label: "s" + strconv.Itoa(i), Address: k.String(), Device: "hardware_wallet"})
	}

	reserve, created, err := f.svc.CreateReserve(ctx, f.caller, CreateReserveRequest{
		ChainID: testdb.ChainSolana, Label: "Solana reserve", DeploySalt: "reserve-sol-1", Threshold: 2, Signers: inputs,
	})
	require.NoError(t, err)
	require.True(t, created)
	createKey, multisig, err := f.svc.squadsKeys("reserve-sol-1")
	require.NoError(t, err)
	require.Equal(t, squads.VaultPDA(multisig, 0).String(), *reserve.Wallet.Address)
	tx, err := sol.TransactionFromBase64(reserve.SquadsCreate.Transaction)
	require.NoError(t, err)
	require.Contains(t, tx.Message.AccountKeys, treasury)
	require.Contains(t, tx.Message.AccountKeys, createKey.PublicKey())

	_, err = f.svc.ActivateReserve(ctx, f.caller, reserve.Wallet.ID)
	require.ErrorIs(t, err, errReserveMismatch)
	f.solana.set(multisig, multisigAccount(createKey.PublicKey(), 2, 4, keys))
	active, err := f.svc.ActivateReserve(ctx, f.caller, reserve.Wallet.ID)
	require.NoError(t, err)
	require.Equal(t, statusActive, active.Wallet.Status)

	till, _, err := f.svc.CreateWallet(ctx, f.caller, "till:sol:1", CreateWalletRequest{Role: roleTill, ChainID: testdb.ChainSolana, Label: "Solana till"})
	require.NoError(t, err)
	addrs, _ := cctp.AddressesFor(cctp.Testnet)
	maxSol := "500000000"
	burner := PolicyRequest{
		Recipients: []string{solKey("payee").PublicKey().String()}, MaxPerTransfer: &maxSol,
		ExtraPrograms: []string{addrs.SolanaTokenMessenger.String()},
	}
	_, err = f.svc.ApplyPolicy(ctx, f.caller, till.ID, "policy:sol:burn", burner)
	require.ErrorContains(t, err, privy.ErrCCTPProgramListed.Error(), "the Solana till may not burn through Circle unless that is switched on")
	f.svc.cfg.SolanaCustomerFloat = 10_000_000
	solChain, err := f.svc.repo.chain(ctx, f.d.Admin, testdb.ChainSolana)
	require.NoError(t, err)
	tillRow, err := f.svc.repo.wallet(ctx, f.d.Admin, till.ID, false)
	require.NoError(t, err)
	rendered, err := f.svc.solanaTillPolicy(ctx, tillRow, solChain, "sol till", PolicyRequest{Recipients: burner.Recipients, MaxPerTransfer: &maxSol})
	require.NoError(t, err)
	renderedJSON, err := json.Marshal(rendered)
	require.NoError(t, err)
	require.Contains(t, string(renderedJSON), `"field":"Transfer.lamports","operator":"lte","value":"10000000"`, "the till may top a customer up with SOL, at most the float")
	require.Contains(t, string(renderedJSON), sol.SPLAssociatedTokenAccountProgramID.String(), "and create the customer's USDC account")
	req := SpendingLimitRequest{TillWalletID: till.ID, AssetID: f.assets.USDCSolana, Amount: "500000000", PeriodSeconds: 86400, Proposer: keys[1].String()}
	bad := req
	bad.Proposer = solKey("stranger").PublicKey().String()
	_, _, err = f.svc.ProposeSpendingLimit(ctx, f.caller, bad)
	require.ErrorIs(t, err, errBadProposer)
	limit, _, err := f.svc.ProposeSpendingLimit(ctx, f.caller, req)
	require.NoError(t, err)
	require.NotNil(t, limit.SquadsProposal)
	require.Equal(t, uint64(5), limit.SquadsProposal.TransactionIndex)
	ptx, err := sol.TransactionFromBase64(limit.SquadsProposal.Transaction)
	require.NoError(t, err)
	require.Len(t, ptx.Message.Instructions, 2)
	require.Equal(t, keys[1], ptx.Message.AccountKeys[0])

	synced, err := f.svc.SyncSpendingLimit(ctx, f.caller, limit.ID)
	require.NoError(t, err)
	require.Equal(t, statusProposed, synced.Status)
	row, err := f.svc.repo.limit(ctx, f.d.Admin, limit.ID, false)
	require.NoError(t, err)
	var asset model.Asset
	require.NoError(t, f.d.Admin.NewSelect().Model(&asset).Where("id = ?", f.assets.USDCSolana).Scan(ctx))
	tillWallet, err := f.svc.repo.wallet(ctx, f.d.Admin, till.ID, false)
	require.NoError(t, err)
	onchain, err := f.svc.squadsLimit(multisig, tillWallet, asset, row)
	require.NoError(t, err)
	pda := squads.SpendingLimitPDA(multisig, onchain.CreateKey)
	f.solana.set(pda, spendingLimitAccount(multisig, onchain, 10, time.Now().Add(-48*time.Hour).Unix()))
	synced, err = f.svc.SyncSpendingLimit(ctx, f.caller, limit.ID)
	require.NoError(t, err)
	require.Equal(t, statusActive, synced.Status)
	require.Equal(t, pda.String(), *synced.OnchainRef)

	row, err = f.svc.repo.limit(ctx, f.d.Admin, limit.ID, false)
	require.NoError(t, err)
	limits := float.NewChainLimits(f.d.Platform.DB, nil, f.solana)
	left, err := limits.Remaining(ctx, row)
	require.NoError(t, err)
	require.Equal(t, "500000000", left.String())
	f.solana.set(pda, spendingLimitAccount(multisig, onchain, 10, time.Now().Unix()))
	left, err = limits.Remaining(ctx, row)
	require.NoError(t, err)
	require.Equal(t, "10", left.String())

	newcomer := solKey("s4").PublicKey()
	view, err := f.svc.AddSigner(ctx, f.caller, reserve.Wallet.ID, AddSignerRequest{
		SignerInput: SignerInput{Label: "s4", Address: newcomer.String(), Device: "other"}, Proposer: keys[0].String(),
	})
	require.NoError(t, err)
	require.NotNil(t, view.SquadsProposal)
	require.Equal(t, statusProposed, signerByAddress(view, newcomer.String()))
	f.solana.set(multisig, multisigAccount(createKey.PublicKey(), 2, 6, append(slices.Clone(keys), newcomer)))
	view, err = f.svc.SyncSigners(ctx, f.caller, reserve.Wallet.ID)
	require.NoError(t, err)
	require.Equal(t, statusActive, signerByAddress(view, newcomer.String()))

	pending, err := f.svc.RevokeSpendingLimit(ctx, f.caller, limit.ID, keys[0].String())
	require.NoError(t, err)
	require.NotNil(t, pending.SquadsProposal)
	require.Equal(t, uint64(7), pending.SquadsProposal.TransactionIndex)
	f.solana.set(pda, nil)
	revoked, err := f.svc.RevokeSpendingLimit(ctx, f.caller, limit.ID, "")
	require.NoError(t, err)
	require.Equal(t, statusRevoked, revoked.Status)
}
