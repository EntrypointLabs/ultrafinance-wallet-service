// Builds the calldata for every EVM call a CCTP transfer makes, using go-ethereum's
// ABI packer on a small hand-written ABI. EVMBurner sends approve then the burn
// through an EVMSender, so signing, nonces and gas stay with the caller.

package cctp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// cctpABI holds the five functions this package calls on EVM chains.
const cctpABI = `[
{"type":"function","name":"allowance","stateMutability":"view","inputs":[{"name":"owner","type":"address"},{"name":"spender","type":"address"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"approve","stateMutability":"nonpayable","inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[{"type":"bool"}]},
{"type":"function","name":"depositForBurn","stateMutability":"nonpayable","inputs":[{"name":"amount","type":"uint256"},{"name":"destinationDomain","type":"uint32"},{"name":"mintRecipient","type":"bytes32"},{"name":"burnToken","type":"address"},{"name":"destinationCaller","type":"bytes32"},{"name":"maxFee","type":"uint256"},{"name":"minFinalityThreshold","type":"uint32"}],"outputs":[]},
{"type":"function","name":"depositForBurnWithHook","stateMutability":"nonpayable","inputs":[{"name":"amount","type":"uint256"},{"name":"destinationDomain","type":"uint32"},{"name":"mintRecipient","type":"bytes32"},{"name":"burnToken","type":"address"},{"name":"destinationCaller","type":"bytes32"},{"name":"maxFee","type":"uint256"},{"name":"minFinalityThreshold","type":"uint32"},{"name":"hookData","type":"bytes"}],"outputs":[]},
{"type":"function","name":"receiveMessage","stateMutability":"nonpayable","inputs":[{"name":"message","type":"bytes"},{"name":"attestation","type":"bytes"}],"outputs":[{"type":"bool"}]}
]`

// parsedABI is cctpABI parsed once at start-up.
var parsedABI = mustParseABI(cctpABI)

var (
	ErrNonPositiveAmount = errors.New("cctp: amount must be greater than zero")
	ErrNegativeFee       = errors.New("cctp: max fee must not be negative")
	ErrFeeNotBelowAmount = errors.New("cctp: max fee must be below the amount")
	ErrBadCalldata       = errors.New("cctp: calldata is not a CCTP call this package builds")
)

// BurnRequest is one EVM burn: how much, to which domain and account, and how fast.
type BurnRequest struct {
	Amount            *big.Int
	DestinationDomain Domain
	MintRecipient     [32]byte
	BurnToken         common.Address
	DestinationCaller [32]byte
	MaxFee            *big.Int
	Finality          Finality
	HookData          []byte
}

// EVMSender signs and broadcasts one transaction from the sending wallet and returns its hash.
type EVMSender interface {
	SendTransaction(ctx context.Context, to common.Address, data []byte) (common.Hash, error)
}

// EVMBurner sends the approve and burn transactions of an EVM CCTP transfer.
type EVMBurner struct {
	sender         EVMSender
	tokenMessenger common.Address
}

// BurnResult holds the hashes of the approve and burn transactions.
type BurnResult struct {
	ApproveTx common.Hash
	BurnTx    common.Hash
}

// mustParseABI parses an ABI JSON string and panics if it is malformed.
func mustParseABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}
	return a
}

// AddressToBytes32 left-pads a 20 byte EVM address into the 32 byte form CCTP uses.
func AddressToBytes32(a common.Address) [32]byte {
	var out [32]byte
	copy(out[12:], a.Bytes())
	return out
}

// ApproveCalldata returns the calldata letting spender take amount of an ERC-20 token.
func ApproveCalldata(spender common.Address, amount *big.Int) ([]byte, error) {
	if amount == nil || amount.Sign() <= 0 {
		return nil, ErrNonPositiveAmount
	}
	return parsedABI.Pack("approve", spender, amount)
}

// AllowanceCalldata returns the calldata reading how much of an ERC-20 token spender may still take from owner.
func AllowanceCalldata(owner, spender common.Address) ([]byte, error) {
	return parsedABI.Pack("allowance", owner, spender)
}

// Validate checks that a burn request has a positive amount and a fee below it.
func (r BurnRequest) Validate() error {
	if r.Amount == nil || r.Amount.Sign() <= 0 {
		return ErrNonPositiveAmount
	}
	if r.MaxFee == nil || r.MaxFee.Sign() < 0 {
		return ErrNegativeFee
	}
	if r.MaxFee.Cmp(r.Amount) >= 0 {
		return ErrFeeNotBelowAmount
	}
	if r.Finality != FinalityFast && r.Finality != FinalityStandard {
		return fmt.Errorf("cctp: unknown finality threshold %d", r.Finality)
	}
	return nil
}

// DepositForBurnCalldata returns TokenMessengerV2 calldata for the request, with the hook variant when HookData is set.
func DepositForBurnCalldata(r BurnRequest) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if len(r.HookData) > 0 {
		return parsedABI.Pack("depositForBurnWithHook", r.Amount, uint32(r.DestinationDomain), r.MintRecipient,
			r.BurnToken, r.DestinationCaller, r.MaxFee, uint32(r.Finality), r.HookData)
	}
	return parsedABI.Pack("depositForBurn", r.Amount, uint32(r.DestinationDomain), r.MintRecipient,
		r.BurnToken, r.DestinationCaller, r.MaxFee, uint32(r.Finality))
}

// DecodeDepositForBurn reads a burn back out of depositForBurn or depositForBurnWithHook calldata, refusing anything that does not re-encode to the same bytes.
func DecodeDepositForBurn(data []byte) (BurnRequest, error) {
	vals, name, err := unpack(data)
	if err != nil {
		return BurnRequest{}, err
	}
	if name != "depositForBurn" && name != "depositForBurnWithHook" {
		return BurnRequest{}, fmt.Errorf("%w: %s is not a burn", ErrBadCalldata, name)
	}
	r := BurnRequest{
		Amount: vals[0].(*big.Int), DestinationDomain: Domain(vals[1].(uint32)), MintRecipient: vals[2].([32]byte),
		BurnToken: vals[3].(common.Address), DestinationCaller: vals[4].([32]byte), MaxFee: vals[5].(*big.Int),
		Finality: Finality(vals[6].(uint32)),
	}
	if name == "depositForBurnWithHook" {
		r.HookData = vals[7].([]byte)
	}
	again, err := DepositForBurnCalldata(r)
	if err != nil || !bytes.Equal(again, data) {
		return BurnRequest{}, fmt.Errorf("%w: burn does not re-encode exactly", ErrBadCalldata)
	}
	return r, nil
}

// IsReceiveMessage reports whether calldata is a well-formed MessageTransmitterV2 receiveMessage call.
func IsReceiveMessage(data []byte) bool {
	_, name, err := unpack(data)
	return err == nil && name == "receiveMessage"
}

// unpack decodes calldata against the CCTP ABI and returns its arguments and the function's name.
func unpack(data []byte) ([]any, string, error) {
	if len(data) < 4 {
		return nil, "", ErrBadCalldata
	}
	m, err := parsedABI.MethodById(data[:4])
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrBadCalldata, err)
	}
	vals, err := m.Inputs.Unpack(data[4:])
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrBadCalldata, err)
	}
	return vals, m.Name, nil
}

// ReceiveMessageCalldata returns MessageTransmitterV2 calldata that mints an attested message.
func ReceiveMessageCalldata(message, attestation []byte) ([]byte, error) {
	if len(message) == 0 || len(attestation) == 0 {
		return nil, errors.New("cctp: message and attestation are required")
	}
	return parsedABI.Pack("receiveMessage", message, attestation)
}

// NewEVMBurner returns a burner that sends through sender to the given TokenMessengerV2.
func NewEVMBurner(sender EVMSender, tokenMessenger common.Address) *EVMBurner {
	return &EVMBurner{sender: sender, tokenMessenger: tokenMessenger}
}

// Burn approves exactly the amount and then burns it; an approve repeated on retry sets the same value.
func (b *EVMBurner) Burn(ctx context.Context, r BurnRequest) (BurnResult, error) {
	burnData, err := DepositForBurnCalldata(r)
	if err != nil {
		return BurnResult{}, err
	}
	approveData, err := ApproveCalldata(b.tokenMessenger, r.Amount)
	if err != nil {
		return BurnResult{}, err
	}
	approveTx, err := b.sender.SendTransaction(ctx, r.BurnToken, approveData)
	if err != nil {
		return BurnResult{}, fmt.Errorf("cctp: approve: %w", err)
	}
	burnTx, err := b.sender.SendTransaction(ctx, b.tokenMessenger, burnData)
	if err != nil {
		return BurnResult{ApproveTx: approveTx}, fmt.Errorf("cctp: burn: %w", err)
	}
	return BurnResult{ApproveTx: approveTx, BurnTx: burnTx}, nil
}

// MaxFee works out the maxFee for an amount from a fee in basis points plus a fixed forwarding fee, with a buffer in percent.
func MaxFee(amount *big.Int, minimumFeeBps float64, forwardFee *big.Int, bufferPct int64) *big.Int {
	centiBps := big.NewInt(int64(minimumFeeBps*100 + 0.5))
	fee := new(big.Int).Mul(amount, centiBps)
	fee.Add(fee, big.NewInt(999_999))
	fee.Quo(fee, big.NewInt(1_000_000))
	if forwardFee != nil {
		fee.Add(fee, forwardFee)
	}
	fee.Mul(fee, big.NewInt(100+bufferPct))
	return fee.Quo(fee, big.NewInt(100))
}
