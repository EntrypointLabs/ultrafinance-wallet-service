// A Safe multisig transaction (SafeTx): its EIP-712 hash, signature checks and the execTransaction call.
// Signers sign the hash on their own devices; signatures are verified here, sorted by signer address as the
// Safe requires, and packed. MultiSend batches several calls into one SafeTx via a delegatecall.

package safe

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	ErrBadSignature     = errors.New("safe: signature must be 65 bytes with v of 27, 28, 31 or 32")
	ErrSignerMismatch   = errors.New("safe: signature was not made by the named signer")
	ErrDuplicateSigner  = errors.New("safe: signer listed twice")
	ErrNotEnoughSigners = errors.New("safe: fewer signatures than the threshold")
	ErrNoCalls          = errors.New("safe: no calls to batch")
)

// Operation says whether a SafeTx calls or delegatecalls its target.
type Operation uint8

const (
	// Call is an ordinary call.
	Call Operation = 0
	// DelegateCall runs the target's code in the Safe's context; used only for MultiSendCallOnly.
	DelegateCall Operation = 1
)

// domainTypeHash is keccak256("EIP712Domain(uint256 chainId,address verifyingContract)") as used by Safe v1.3+.
var domainTypeHash = crypto.Keccak256Hash([]byte("EIP712Domain(uint256 chainId,address verifyingContract)"))

// safeTxTypeHash is the EIP-712 type hash of SafeTx.
var safeTxTypeHash = crypto.Keccak256Hash([]byte("SafeTx(address to,uint256 value,bytes data,uint8 operation,uint256 safeTxGas,uint256 baseGas,uint256 gasPrice,address gasToken,address refundReceiver,uint256 nonce)"))

// Transaction is one SafeTx. Gas fields left nil are zero, meaning no refund and all gas forwarded.
type Transaction struct {
	To             common.Address
	Value          *big.Int
	Data           []byte
	Operation      Operation
	SafeTxGas      *big.Int
	BaseGas        *big.Int
	GasPrice       *big.Int
	GasToken       common.Address
	RefundReceiver common.Address
	Nonce          *big.Int
}

// Signature is one owner's signature over a SafeTx hash, 65 bytes r||s||v.
type Signature struct {
	Signer common.Address
	Bytes  []byte
}

// SubCall is one call inside a MultiSend batch.
type SubCall struct {
	To    common.Address
	Value *big.Int
	Data  []byte
}

// orZero returns n, or zero when n is nil.
func orZero(n *big.Int) *big.Int {
	if n == nil {
		return new(big.Int)
	}
	return n
}

// word left-pads a number to a 32-byte ABI word.
func word(n *big.Int) []byte {
	return common.LeftPadBytes(orZero(n).Bytes(), 32)
}

// DomainSeparator returns the EIP-712 domain separator of a Safe on a chain.
func DomainSeparator(chainID *big.Int, safe common.Address) common.Hash {
	return crypto.Keccak256Hash(domainTypeHash.Bytes(), word(chainID), common.LeftPadBytes(safe.Bytes(), 32))
}

// StructHash returns the EIP-712 struct hash of the SafeTx.
func (t Transaction) StructHash() common.Hash {
	return crypto.Keccak256Hash(
		safeTxTypeHash.Bytes(),
		common.LeftPadBytes(t.To.Bytes(), 32),
		word(t.Value),
		crypto.Keccak256(t.Data),
		word(big.NewInt(int64(t.Operation))),
		word(t.SafeTxGas),
		word(t.BaseGas),
		word(t.GasPrice),
		common.LeftPadBytes(t.GasToken.Bytes(), 32),
		common.LeftPadBytes(t.RefundReceiver.Bytes(), 32),
		word(t.Nonce),
	)
}

// Hash returns the EIP-712 digest the owners sign, the same value as the Safe's getTransactionHash.
func (t Transaction) Hash(chainID *big.Int, safe common.Address) common.Hash {
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, DomainSeparator(chainID, safe).Bytes(), t.StructHash().Bytes())
}

// VerifySignature checks that sig was made by sig.Signer over hash, accepting plain EIP-712 (v 27/28) and eth_sign (v 31/32) signatures.
func VerifySignature(hash common.Hash, sig Signature) error {
	if len(sig.Bytes) != 65 {
		return ErrBadSignature
	}
	v := sig.Bytes[64]
	digest := hash.Bytes()
	switch v {
	case 27, 28:
	case 31, 32:
		digest = crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), hash.Bytes())
		v -= 4
	default:
		return ErrBadSignature
	}
	rsv := append(slices.Clone(sig.Bytes[:64]), v-27)
	pub, err := crypto.SigToPub(digest, rsv)
	if err != nil {
		return fmt.Errorf("safe: recover signer: %w", err)
	}
	if crypto.PubkeyToAddress(*pub) != sig.Signer {
		return ErrSignerMismatch
	}
	return nil
}

// PackSignatures verifies each signature against hash and concatenates them in ascending signer order, as execTransaction requires.
func PackSignatures(hash common.Hash, threshold uint64, sigs []Signature) ([]byte, error) {
	if uint64(len(sigs)) < threshold {
		return nil, ErrNotEnoughSigners
	}
	sorted := slices.Clone(sigs)
	slices.SortFunc(sorted, func(a, b Signature) int { return bytes.Compare(a.Signer.Bytes(), b.Signer.Bytes()) })
	out := make([]byte, 0, 65*len(sorted))
	for i, s := range sorted {
		if i > 0 && sorted[i-1].Signer == s.Signer {
			return nil, ErrDuplicateSigner
		}
		if err := VerifySignature(hash, s); err != nil {
			return nil, err
		}
		out = append(out, s.Bytes...)
	}
	return out, nil
}

// ExecTransactionData encodes execTransaction for the SafeTx with packed signatures; send it to the Safe.
func ExecTransactionData(t Transaction, signatures []byte) ([]byte, error) {
	data, err := safeABI.Pack("execTransaction", t.To, orZero(t.Value), t.Data, uint8(t.Operation),
		orZero(t.SafeTxGas), orZero(t.BaseGas), orZero(t.GasPrice), t.GasToken, t.RefundReceiver, signatures)
	if err != nil {
		return nil, fmt.Errorf("safe: pack execTransaction: %w", err)
	}
	return data, nil
}

// EnableModuleData encodes enableModule(module); it must be sent by the Safe to itself inside a SafeTx.
func EnableModuleData(module common.Address) ([]byte, error) {
	data, err := safeABI.Pack("enableModule", module)
	if err != nil {
		return nil, fmt.Errorf("safe: pack enableModule: %w", err)
	}
	return data, nil
}

// MultiSend builds a SafeTx that runs the calls in order, all or nothing, by delegatecalling MultiSendCallOnly.
func MultiSend(d Deployment, nonce *big.Int, calls []SubCall) (Transaction, error) {
	if len(calls) == 0 {
		return Transaction{}, ErrNoCalls
	}
	var packed []byte
	for _, c := range calls {
		packed = append(packed, byte(Call))
		packed = append(packed, c.To.Bytes()...)
		packed = append(packed, word(c.Value)...)
		packed = append(packed, word(big.NewInt(int64(len(c.Data))))...)
		packed = append(packed, c.Data...)
	}
	data, err := multiSendABI.Pack("multiSend", packed)
	if err != nil {
		return Transaction{}, fmt.Errorf("safe: pack multiSend: %w", err)
	}
	return Transaction{To: d.MultiSendCallOnly, Data: data, Operation: DelegateCall, Nonce: nonce}, nil
}
