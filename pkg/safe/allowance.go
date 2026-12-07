// The Allowance Module spending limit that lets the Base till pull from the reserve without signers.
// Staff sign one batched SafeTx that enables the module, adds the till as delegate and sets its allowance;
// the till then sends executeAllowanceTransfer itself. Allowance reads the module's stored state and works
// out what is still spendable now, including the periodic reset.

package safe

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	ErrAmountTooLarge       = errors.New("safe: amount does not fit in uint96")
	ErrBadAmount            = errors.New("safe: amount must be positive")
	ErrBadAllowance         = errors.New("safe: allowance response is malformed")
	ErrNotAllowanceTransfer = errors.New("safe: calldata is not an executeAllowanceTransfer call")
)

// maxUint96 is the largest amount the Allowance Module can hold.
var maxUint96 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 96), big.NewInt(1))

// allowanceTransferTypeHash is the module's ALLOWANCE_TRANSFER_TYPEHASH.
var allowanceTransferTypeHash = crypto.Keccak256Hash([]byte("AllowanceTransfer(address safe,address token,address to,uint96 amount,address paymentToken,uint96 payment,uint16 nonce)"))

// Allowance is one delegate's allowance for one token, as the module stores it.
type Allowance struct {
	Amount       *big.Int
	Spent        *big.Int
	ResetTimeMin uint64
	LastResetMin uint64
	Nonce        uint16
}

// AllowanceTransfer is one pull from the reserve by a delegate.
type AllowanceTransfer struct {
	Safe         common.Address
	Token        common.Address
	To           common.Address
	Amount       *big.Int
	PaymentToken common.Address
	Payment      *big.Int
	Nonce        uint16
}

// checkUint96 refuses amounts that are negative or too large for the module.
func checkUint96(n *big.Int, allowZero bool) error {
	if n == nil || n.Sign() < 0 || (!allowZero && n.Sign() == 0) {
		return ErrBadAmount
	}
	if n.Cmp(maxUint96) > 0 {
		return ErrAmountTooLarge
	}
	return nil
}

// SetupAllowanceTx builds one SafeTx, signed once by staff, that enables the Allowance Module if asked and gives the delegate amount of token per resetMinutes.
func SetupAllowanceTx(d Deployment, safe common.Address, nonce *big.Int, enableModule bool, delegate, token common.Address, amount *big.Int, resetMinutes uint16) (Transaction, error) {
	if err := checkUint96(amount, false); err != nil {
		return Transaction{}, err
	}
	var calls []SubCall
	if enableModule {
		data, err := EnableModuleData(d.AllowanceModule)
		if err != nil {
			return Transaction{}, err
		}
		calls = append(calls, SubCall{To: safe, Data: data})
	}
	add, err := allowanceABI.Pack("addDelegate", delegate)
	if err != nil {
		return Transaction{}, fmt.Errorf("safe: pack addDelegate: %w", err)
	}
	set, err := allowanceABI.Pack("setAllowance", delegate, token, amount, resetMinutes, uint32(0))
	if err != nil {
		return Transaction{}, fmt.Errorf("safe: pack setAllowance: %w", err)
	}
	calls = append(calls, SubCall{To: d.AllowanceModule, Data: add}, SubCall{To: d.AllowanceModule, Data: set})
	return MultiSend(d, nonce, calls)
}

// DeleteAllowanceTx builds the SafeTx that revokes a delegate's allowance for a token.
func DeleteAllowanceTx(d Deployment, nonce *big.Int, delegate, token common.Address) (Transaction, error) {
	data, err := allowanceABI.Pack("deleteAllowance", delegate, token)
	if err != nil {
		return Transaction{}, fmt.Errorf("safe: pack deleteAllowance: %w", err)
	}
	return Transaction{To: d.AllowanceModule, Data: data, Operation: Call, Nonce: nonce}, nil
}

// Hash returns the digest a delegate signs for this pull, the same value as the module's generateTransferHash.
func (t AllowanceTransfer) Hash(chainID *big.Int, module common.Address) common.Hash {
	domain := crypto.Keccak256Hash(domainTypeHash.Bytes(), word(chainID), common.LeftPadBytes(module.Bytes(), 32))
	structHash := crypto.Keccak256Hash(
		allowanceTransferTypeHash.Bytes(),
		common.LeftPadBytes(t.Safe.Bytes(), 32),
		common.LeftPadBytes(t.Token.Bytes(), 32),
		common.LeftPadBytes(t.To.Bytes(), 32),
		word(t.Amount),
		common.LeftPadBytes(t.PaymentToken.Bytes(), 32),
		word(t.Payment),
		word(big.NewInt(int64(t.Nonce))),
	)
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, domain.Bytes(), structHash.Bytes())
}

// ExecuteAllowanceTransferData encodes the pull; with an empty signature the module takes the transaction's sender as the delegate.
func ExecuteAllowanceTransferData(t AllowanceTransfer, delegate common.Address, signature []byte) ([]byte, error) {
	if err := checkUint96(t.Amount, false); err != nil {
		return nil, err
	}
	payment := orZero(t.Payment)
	if err := checkUint96(payment, true); err != nil {
		return nil, err
	}
	data, err := allowanceABI.Pack("executeAllowanceTransfer", t.Safe, t.Token, t.To, t.Amount, t.PaymentToken, payment, delegate, signature)
	if err != nil {
		return nil, fmt.Errorf("safe: pack executeAllowanceTransfer: %w", err)
	}
	return data, nil
}

// DecodeExecuteAllowanceTransfer reads a pull and its delegate back out of executeAllowanceTransfer calldata, refusing anything that does not re-encode to the same bytes.
func DecodeExecuteAllowanceTransfer(data []byte) (AllowanceTransfer, common.Address, error) {
	m := allowanceABI.Methods["executeAllowanceTransfer"]
	if len(data) < 4 || !bytes.Equal(data[:4], m.ID) {
		return AllowanceTransfer{}, common.Address{}, ErrNotAllowanceTransfer
	}
	vals, err := m.Inputs.Unpack(data[4:])
	if err != nil {
		return AllowanceTransfer{}, common.Address{}, fmt.Errorf("%w: %w", ErrNotAllowanceTransfer, err)
	}
	t := AllowanceTransfer{
		Safe: vals[0].(common.Address), Token: vals[1].(common.Address), To: vals[2].(common.Address),
		Amount: vals[3].(*big.Int), PaymentToken: vals[4].(common.Address), Payment: vals[5].(*big.Int),
	}
	delegate, signature := vals[6].(common.Address), vals[7].([]byte)
	again, err := ExecuteAllowanceTransferData(t, delegate, signature)
	if err != nil || !bytes.Equal(again, data) {
		return AllowanceTransfer{}, common.Address{}, fmt.Errorf("%w: does not re-encode exactly", ErrNotAllowanceTransfer)
	}
	return t, delegate, nil
}

// GetTokenAllowanceData encodes getTokenAllowance(safe, delegate, token).
func GetTokenAllowanceData(safe, delegate, token common.Address) ([]byte, error) {
	return allowanceABI.Pack("getTokenAllowance", safe, delegate, token)
}

// DecodeAllowance decodes getTokenAllowance's [amount, spent, resetTimeMin, lastResetMin, nonce].
func DecodeAllowance(out []byte) (Allowance, error) {
	vals, err := allowanceABI.Unpack("getTokenAllowance", out)
	if err != nil || len(vals) != 1 {
		return Allowance{}, ErrBadAllowance
	}
	arr, ok := vals[0].([5]*big.Int)
	if !ok {
		return Allowance{}, ErrBadAllowance
	}
	return Allowance{
		Amount:       arr[0],
		Spent:        arr[1],
		ResetTimeMin: arr[2].Uint64(),
		LastResetMin: arr[3].Uint64(),
		Nonce:        uint16(arr[4].Uint64()),
	}, nil
}

// Remaining returns how much the delegate can still pull at nowMinutes (Unix time in minutes), counting a reset that is due.
func (a Allowance) Remaining(nowMinutes uint64) *big.Int {
	spent := a.Spent
	if a.ResetTimeMin > 0 && nowMinutes >= a.ResetTimeMin && a.LastResetMin <= nowMinutes-a.ResetTimeMin {
		spent = new(big.Int)
	}
	left := new(big.Int).Sub(orZero(a.Amount), orZero(spent))
	if left.Sign() < 0 {
		return new(big.Int)
	}
	return left
}
