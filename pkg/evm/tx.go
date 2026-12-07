// Builds unsigned EIP-1559 transactions (plain and ERC-20 transfers) and checks what a signer returns.
// Keys never come here: a Signer (Privy in production) signs, and VerifySigned decodes the result and
// refuses it unless it recovers to the expected sender and matches the transaction we built field by field.

package evm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	ErrNegativeAmount = errors.New("evm: amount must not be negative")
	ErrMissingFees    = errors.New("evm: fee quote is incomplete")
	ErrWrongSender    = errors.New("evm: signed transaction is from a different address")
	ErrTxMismatch     = errors.New("evm: signed transaction differs from the one built")
)

// transferSelector is the 4-byte selector of the ERC-20 transfer(address,uint256) call.
var transferSelector = crypto.Keccak256([]byte("transfer(address,uint256)"))[:4]

// approveSelector is the 4-byte selector of the ERC-20 approve(address,uint256) call.
var approveSelector = crypto.Keccak256([]byte("approve(address,uint256)"))[:4]

// Signer signs a transaction for an address whose key it holds and returns the signed transaction's raw bytes.
type Signer interface {
	SignTransaction(ctx context.Context, from common.Address, tx *types.Transaction) ([]byte, error)
}

// TxRequest is everything needed to build one unsigned EIP-1559 transaction.
type TxRequest struct {
	ChainID *big.Int
	Nonce   uint64
	To      common.Address
	Value   *big.Int
	Data    []byte
	Gas     uint64
	Fees    FeeQuote
}

// NewTx builds an unsigned EIP-1559 transaction from a request.
func NewTx(req TxRequest) (*types.Transaction, error) {
	if req.Fees.TipCap == nil || req.Fees.FeeCap == nil || req.ChainID == nil {
		return nil, ErrMissingFees
	}
	value := req.Value
	if value == nil {
		value = new(big.Int)
	}
	if value.Sign() < 0 {
		return nil, ErrNegativeAmount
	}
	to := req.To
	return types.NewTx(&types.DynamicFeeTx{
		ChainID:   new(big.Int).Set(req.ChainID),
		Nonce:     req.Nonce,
		GasTipCap: new(big.Int).Set(req.Fees.TipCap),
		GasFeeCap: new(big.Int).Set(req.Fees.FeeCap),
		Gas:       req.Gas,
		To:        &to,
		Value:     new(big.Int).Set(value),
		Data:      append([]byte(nil), req.Data...),
	}), nil
}

// ERC20TransferData encodes the calldata of transfer(to, amount).
func ERC20TransferData(to common.Address, amount *big.Int) ([]byte, error) {
	if amount == nil || amount.Sign() < 0 {
		return nil, ErrNegativeAmount
	}
	out := make([]byte, 0, 68)
	out = append(out, transferSelector...)
	out = append(out, common.LeftPadBytes(to.Bytes(), 32)...)
	return append(out, common.LeftPadBytes(amount.Bytes(), 32)...), nil
}

// DecodeERC20Transfer reads the recipient and amount back out of transfer(to, amount) calldata, refusing anything longer or malformed.
func DecodeERC20Transfer(data []byte) (common.Address, *big.Int, bool) {
	return decodeAddressAmount(transferSelector, data)
}

// DecodeERC20Approve reads the spender and amount back out of approve(spender, amount) calldata, refusing anything longer or malformed.
func DecodeERC20Approve(data []byte) (common.Address, *big.Int, bool) {
	return decodeAddressAmount(approveSelector, data)
}

// decodeAddressAmount reads an (address, uint256) call with the given selector, accepting only its exact 68-byte form.
func decodeAddressAmount(selector, data []byte) (common.Address, *big.Int, bool) {
	if len(data) != 68 || !bytes.Equal(data[:4], selector) || !bytes.Equal(data[4:16], make([]byte, 12)) {
		return common.Address{}, nil, false
	}
	return common.BytesToAddress(data[16:36]), new(big.Int).SetBytes(data[36:68]), true
}

// BalanceOfData encodes the calldata of balanceOf(owner).
func BalanceOfData(owner common.Address) []byte {
	return append(append([]byte(nil), balanceOfSelector...), common.LeftPadBytes(owner.Bytes(), 32)...)
}

// NewERC20Transfer builds an unsigned EIP-1559 transaction that moves amount of token to a recipient.
func NewERC20Transfer(chainID *big.Int, nonce uint64, token, to common.Address, amount *big.Int, gas uint64, fees FeeQuote) (*types.Transaction, error) {
	data, err := ERC20TransferData(to, amount)
	if err != nil {
		return nil, err
	}
	return NewTx(TxRequest{ChainID: chainID, Nonce: nonce, To: token, Data: data, Gas: gas, Fees: fees})
}

// VerifySigned decodes a signed transaction and returns it only if it recovers to from and matches the unsigned one exactly.
func VerifySigned(raw []byte, unsigned *types.Transaction, from common.Address) (*types.Transaction, error) {
	signed := new(types.Transaction)
	if err := signed.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("evm: decode signed transaction: %w", err)
	}
	sender, err := types.Sender(types.LatestSignerForChainID(unsigned.ChainId()), signed)
	if err != nil {
		return nil, fmt.Errorf("evm: recover sender: %w", err)
	}
	if sender != from {
		return nil, ErrWrongSender
	}
	signer := types.LatestSignerForChainID(unsigned.ChainId())
	if signer.Hash(signed) != signer.Hash(unsigned) {
		return nil, ErrTxMismatch
	}
	return signed, nil
}

// SignAndVerify asks the signer to sign tx for from and checks the result with VerifySigned, returning the raw bytes to broadcast.
func SignAndVerify(ctx context.Context, s Signer, from common.Address, tx *types.Transaction) ([]byte, *types.Transaction, error) {
	raw, err := s.SignTransaction(ctx, from, tx)
	if err != nil {
		return nil, nil, fmt.Errorf("evm: sign: %w", err)
	}
	signed, err := VerifySigned(raw, tx, from)
	if err != nil {
		return nil, nil, err
	}
	return raw, signed, nil
}
