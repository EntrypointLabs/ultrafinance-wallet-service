// Tests for the safe package. The address prediction, SafeTx hash and allowance transfer hash vectors were
// checked on 2026-12-04 against the live contracts on Base Sepolia with eth_call (factory createProxyWithNonce,
// SafeL2 singleton getTransactionHash, AllowanceModule generateTransferHash). Signatures use throwaway local keys.

package safe

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// testOwners is an unsorted owner set used by the live vectors.
var testOwners = []common.Address{
	common.HexToAddress("0x3333333333333333333333333333333333333333"),
	common.HexToAddress("0x1111111111111111111111111111111111111111"),
	common.HexToAddress("0x2222222222222222222222222222222222222222"),
}

// baseSepoliaUSDC is Circle's USDC on Base Sepolia, used only as a token address in vectors.
var baseSepoliaUSDC = common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e")

// TestPlanDeploymentMatchesFactory checks the predicted address equals what the live factory returns for the same call.
func TestPlanDeploymentMatchesFactory(t *testing.T) {
	p, err := PlanDeployment(BaseSepolia, testOwners, 2, "uf-reserve-base-test")
	require.NoError(t, err)
	require.Equal(t, common.HexToAddress("0x2233025351A89453e678956c55DEb43bD8eBa90f"), p.Address)
	require.Equal(t, BaseSepolia.ProxyFactory, p.Factory)
	require.Equal(t, "0x1688f0b9", hexutil.Encode(p.Calldata[:4]))

	reordered := []common.Address{testOwners[1], testOwners[2], testOwners[0]}
	again, err := PlanDeployment(BaseSepolia, reordered, 2, "uf-reserve-base-test")
	require.NoError(t, err)
	require.Equal(t, p.Address, again.Address)

	other, err := PlanDeployment(BaseSepolia, testOwners, 2, "another-salt")
	require.NoError(t, err)
	require.NotEqual(t, p.Address, other.Address)
}

// TestSortedOwnersRejectsBadSets checks owner and threshold validation.
func TestSortedOwnersRejectsBadSets(t *testing.T) {
	_, err := SortedOwners(nil, 1)
	require.ErrorIs(t, err, ErrNoOwners)
	_, err = SortedOwners(testOwners, 4)
	require.ErrorIs(t, err, ErrBadThreshold)
	_, err = SortedOwners(testOwners, 0)
	require.ErrorIs(t, err, ErrBadThreshold)
	_, err = SortedOwners([]common.Address{testOwners[0], testOwners[0]}, 1)
	require.ErrorIs(t, err, ErrDuplicateOwner)
	_, err = SortedOwners([]common.Address{{}}, 1)
	require.ErrorIs(t, err, ErrZeroOwner)
	_, err = SaltNonce("")
	require.ErrorIs(t, err, ErrEmptySalt)
}

// TestSafeTxHashMatchesContract checks Hash equals getTransactionHash on the live singleton.
func TestSafeTxHashMatchesContract(t *testing.T) {
	tx := Transaction{
		To: baseSepoliaUSDC, Value: big.NewInt(5), Data: common.FromHex("0xa9059cbb"), Operation: Call,
		SafeTxGas: big.NewInt(1), BaseGas: big.NewInt(2), GasPrice: big.NewInt(3), Nonce: big.NewInt(7),
	}
	got := tx.Hash(big.NewInt(84532), BaseSepolia.Singleton)
	require.Equal(t, common.HexToHash("0xcb9ae2a6af2a52254e1134595ad561eb3022384d8ac5564d7b6d8ea12ac4c9ac"), got)
}

// TestAllowanceTransferHashMatchesContract checks Hash equals generateTransferHash on the live module.
func TestAllowanceTransferHashMatchesContract(t *testing.T) {
	at := AllowanceTransfer{Safe: testOwners[1], Token: baseSepoliaUSDC, To: testOwners[2], Amount: big.NewInt(1_000_000), Payment: big.NewInt(0), Nonce: 3}
	got := at.Hash(big.NewInt(84532), BaseSepolia.AllowanceModule)
	require.Equal(t, common.HexToHash("0xef12fa59ca3ed38ea14d9cddbb1c937e50d2c7a826c3b0b7c723f8127c90bb69"), got)
}

// sign signs hash with key and returns a Safe signature, as eth_sign when ethSign is set.
func sign(t *testing.T, key *ecdsa.PrivateKey, hash common.Hash, ethSign bool) Signature {
	t.Helper()
	digest := hash.Bytes()
	if ethSign {
		digest = crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), hash.Bytes())
	}
	sig, err := crypto.Sign(digest, key)
	require.NoError(t, err)
	sig[64] += 27
	if ethSign {
		sig[64] += 4
	}
	return Signature{Signer: crypto.PubkeyToAddress(key.PublicKey), Bytes: sig}
}

// TestPackSignaturesSortsAndVerifies checks signatures are verified, ordered by signer and encoded into execTransaction.
func TestPackSignaturesSortsAndVerifies(t *testing.T) {
	k1, _ := crypto.GenerateKey()
	k2, _ := crypto.GenerateKey()
	tx := Transaction{To: baseSepoliaUSDC, Data: []byte{1}, Nonce: big.NewInt(0)}
	hash := tx.Hash(big.NewInt(8453), common.Address{0xaa})
	s1, s2 := sign(t, k1, hash, false), sign(t, k2, hash, true)

	packed, err := PackSignatures(hash, 2, []Signature{s1, s2})
	require.NoError(t, err)
	require.Len(t, packed, 130)
	first := s1
	if s2.Signer.Big().Cmp(s1.Signer.Big()) < 0 {
		first = s2
	}
	require.Equal(t, first.Bytes, packed[:65])

	_, err = PackSignatures(hash, 2, []Signature{s1})
	require.ErrorIs(t, err, ErrNotEnoughSigners)
	_, err = PackSignatures(hash, 2, []Signature{s1, s1})
	require.ErrorIs(t, err, ErrDuplicateSigner)
	wrong := Signature{Signer: s2.Signer, Bytes: s1.Bytes}
	_, err = PackSignatures(hash, 2, []Signature{s1, wrong})
	require.ErrorIs(t, err, ErrSignerMismatch)
	require.ErrorIs(t, VerifySignature(hash, Signature{Signer: s1.Signer, Bytes: []byte{1}}), ErrBadSignature)

	data, err := ExecTransactionData(tx, packed)
	require.NoError(t, err)
	require.Equal(t, crypto.Keccak256([]byte("execTransaction(address,uint256,bytes,uint8,uint256,uint256,uint256,address,address,bytes)"))[:4], data[:4])
}

// TestSetupAllowanceTxBatchesCalls checks the batched setup delegatecalls MultiSendCallOnly with three packed calls.
func TestSetupAllowanceTxBatchesCalls(t *testing.T) {
	safeAddr := common.Address{0xaa}
	till := common.Address{0xbb}
	tx, err := SetupAllowanceTx(Base, safeAddr, big.NewInt(3), true, till, baseSepoliaUSDC, big.NewInt(50_000_000_000), 1440)
	require.NoError(t, err)
	require.Equal(t, Base.MultiSendCallOnly, tx.To)
	require.Equal(t, DelegateCall, tx.Operation)
	vals, err := multiSendABI.Methods["multiSend"].Inputs.Unpack(tx.Data[4:])
	require.NoError(t, err)
	packed := vals[0].([]byte)
	require.Equal(t, byte(0), packed[0])
	require.Equal(t, safeAddr.Bytes(), packed[1:21])

	noEnable, err := SetupAllowanceTx(Base, safeAddr, big.NewInt(3), false, till, baseSepoliaUSDC, big.NewInt(1), 1440)
	require.NoError(t, err)
	require.Less(t, len(noEnable.Data), len(tx.Data))

	tooBig := new(big.Int).Lsh(big.NewInt(1), 96)
	_, err = SetupAllowanceTx(Base, safeAddr, big.NewInt(3), true, till, baseSepoliaUSDC, tooBig, 1440)
	require.ErrorIs(t, err, ErrAmountTooLarge)
	_, err = MultiSend(Base, big.NewInt(0), nil)
	require.ErrorIs(t, err, ErrNoCalls)
}

// TestExecuteAllowanceTransferData checks the pull is encoded with an empty signature and refuses a zero amount.
func TestExecuteAllowanceTransferData(t *testing.T) {
	till := common.Address{0xbb}
	at := AllowanceTransfer{Safe: common.Address{0xaa}, Token: baseSepoliaUSDC, To: till, Amount: big.NewInt(10)}
	data, err := ExecuteAllowanceTransferData(at, till, nil)
	require.NoError(t, err)
	vals, err := allowanceABI.Methods["executeAllowanceTransfer"].Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, till, vals[2])
	require.Empty(t, vals[7])
	at.Amount = big.NewInt(0)
	_, err = ExecuteAllowanceTransferData(at, till, nil)
	require.ErrorIs(t, err, ErrBadAmount)
}

// TestAllowanceRemaining checks spent amounts count until a reset is due.
func TestAllowanceRemaining(t *testing.T) {
	a := Allowance{Amount: big.NewInt(100), Spent: big.NewInt(70), ResetTimeMin: 1440, LastResetMin: 10_000}
	require.Equal(t, int64(30), a.Remaining(10_500).Int64())
	require.Equal(t, int64(100), a.Remaining(11_440).Int64())
	noReset := Allowance{Amount: big.NewInt(100), Spent: big.NewInt(120)}
	require.Equal(t, int64(0), noReset.Remaining(99_999).Int64())
}

// fakeCaller answers getTokenAllowance with fixed values and nonce with 9.
type fakeCaller struct{}

// Call returns canned contract responses keyed by the target.
func (fakeCaller) Call(_ context.Context, to common.Address, data []byte, _ *big.Int) ([]byte, error) {
	if to == Base.AllowanceModule {
		return allowanceABI.Methods["getTokenAllowance"].Outputs.Pack([5]*big.Int{big.NewInt(100), big.NewInt(40), big.NewInt(1440), big.NewInt(5), big.NewInt(2)})
	}
	return safeABI.Methods["nonce"].Outputs.Pack(big.NewInt(9))
}

// TestReader checks reads decode the Safe nonce and the stored allowance.
func TestReader(t *testing.T) {
	r := NewReader(fakeCaller{}, Base)
	n, err := r.Nonce(context.Background(), common.Address{0xaa})
	require.NoError(t, err)
	require.Equal(t, int64(9), n.Int64())
	a, err := r.Allowance(context.Background(), common.Address{0xaa}, common.Address{0xbb}, baseSepoliaUSDC)
	require.NoError(t, err)
	require.Equal(t, int64(40), a.Spent.Int64())
	require.Equal(t, uint16(2), a.Nonce)
}

// TestDeploymentFor checks chain lookup.
func TestDeploymentFor(t *testing.T) {
	d, err := DeploymentFor(big.NewInt(8453))
	require.NoError(t, err)
	require.Equal(t, Base, d)
	_, err = DeploymentFor(big.NewInt(1))
	require.ErrorIs(t, err, ErrUnknownChain)
}

// TestOwnerChangesNameThePreviousOwner checks add, remove and swap encode the right call, with the sentinel before the first owner.
func TestOwnerChangesNameThePreviousOwner(t *testing.T) {
	safeAddr := common.HexToAddress("0x9999999999999999999999999999999999999999")
	newOwner := common.HexToAddress("0x4444444444444444444444444444444444444444")
	nonce := big.NewInt(3)

	add, err := AddOwnerTx(safeAddr, nonce, testOwners, newOwner, 2)
	require.NoError(t, err)
	require.Equal(t, safeAddr, add.To)
	args, err := ownerABI.Methods["addOwnerWithThreshold"].Inputs.Unpack(add.Data[4:])
	require.NoError(t, err)
	require.Equal(t, newOwner, args[0])
	_, err = AddOwnerTx(safeAddr, nonce, testOwners, testOwners[0], 2)
	require.ErrorIs(t, err, ErrAlreadyOwner)

	first, err := RemoveOwnerTx(safeAddr, nonce, testOwners, testOwners[0], 2)
	require.NoError(t, err)
	args, err = ownerABI.Methods["removeOwner"].Inputs.Unpack(first.Data[4:])
	require.NoError(t, err)
	require.Equal(t, sentinelOwners, args[0])
	_, err = RemoveOwnerTx(safeAddr, nonce, testOwners, testOwners[0], 3)
	require.ErrorIs(t, err, ErrBadThreshold)
	_, err = RemoveOwnerTx(safeAddr, nonce, testOwners, newOwner, 2)
	require.ErrorIs(t, err, ErrNotOwner)

	swap, err := SwapOwnerTx(safeAddr, nonce, testOwners, testOwners[2], newOwner)
	require.NoError(t, err)
	args, err = ownerABI.Methods["swapOwner"].Inputs.Unpack(swap.Data[4:])
	require.NoError(t, err)
	require.Equal(t, []any{testOwners[1], testOwners[2], newOwner}, args)
}
