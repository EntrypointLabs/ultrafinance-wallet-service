// The Chain adapter for EVM chains (Base, HyperEVM). It turns a step into calldata (an ERC-20 transfer, the Safe
// Allowance Module pull, a CCTP burn or receiveMessage), signs it through the Signer at the leg's own nonce and
// checks it by receipt. A pull is refused unless it pays the till that sends it, matching the till's Privy policy.

package transit

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
)

// messageSentTopic is the topic of MessageTransmitterV2's MessageSent(bytes) event.
var messageSentTopic = crypto.Keccak256Hash([]byte("MessageSent(bytes)"))

// ErrPullNotToTill means a spending-limit pull would pay someone other than the till that sends it.
var ErrPullNotToTill = errors.New("transit: a spending-limit pull may only pay the till itself")

// EVMRPC is the part of *evm.Client the EVM adapter uses.
type EVMRPC interface {
	Head(ctx context.Context) (evm.BlockRef, error)
	PendingNonce(ctx context.Context, addr common.Address) (uint64, error)
	SuggestFees(ctx context.Context) (evm.FeeQuote, error)
	EstimateGas(ctx context.Context, from, to common.Address, value *big.Int, data []byte) (uint64, error)
	SendRawTransaction(ctx context.Context, raw []byte) (common.Hash, error)
	Receipt(ctx context.Context, hash common.Hash) (*types.Receipt, error)
	L1Fee(ctx context.Context, hash common.Hash) (*big.Int, error)
	Call(ctx context.Context, to common.Address, data []byte, block *big.Int) ([]byte, error)
}

// usedNoncesSelector is the selector of MessageTransmitterV2's usedNonces(bytes32), non-zero once a message is received.
var usedNoncesSelector = crypto.Keccak256([]byte("usedNonces(bytes32)"))[:4]

// EVMChain signs, sends and checks steps on one EVM chain.
type EVMChain struct {
	rpc     EVMRPC
	signer  evm.Signer
	chainID *big.Int
	safe    safe.Deployment
	cctp    cctp.Addresses
}

// NewEVMChain builds the adapter for one EVM chain.
func NewEVMChain(rpc EVMRPC, signer evm.Signer, chainID *big.Int, d safe.Deployment, addrs cctp.Addresses) *EVMChain {
	return &EVMChain{rpc: rpc, signer: signer, chainID: chainID, safe: d, cctp: addrs}
}

// Calldata returns the contract and calldata a step sends.
func (c *EVMChain) Calldata(step Step) (common.Address, []byte, error) {
	switch step.Leg.Action {
	case ActionTransfer:
		data, err := evm.ERC20TransferData(common.HexToAddress(step.To.Address), step.Amount)
		return common.HexToAddress(step.Token), data, err
	case ActionSpendingLimitPull:
		if !strings.EqualFold(step.To.Address, step.Leg.SignerAddress) {
			return common.Address{}, nil, ErrPullNotToTill
		}
		till := common.HexToAddress(step.To.Address)
		data, err := safe.ExecuteAllowanceTransferData(safe.AllowanceTransfer{
			Safe: common.HexToAddress(step.From.Address), Token: common.HexToAddress(step.Token), To: till, Amount: step.Amount,
		}, till, nil)
		return c.safe.AllowanceModule, data, err
	case ActionCCTPBurn:
		if step.Burn == nil {
			return common.Address{}, nil, fmt.Errorf("%w: burn without a request", ErrBadMovement)
		}
		data, err := cctp.DepositForBurnCalldata(*step.Burn)
		return c.cctp.TokenMessengerV2, data, err
	case ActionCCTPMint:
		data, err := cctp.ReceiveMessageCalldata(step.Message, step.Attestation)
		return c.cctp.MessageTransmitterV2, data, err
	}
	return common.Address{}, nil, fmt.Errorf("%w: %s", ErrUnsupportedStep, step.Leg.Action)
}

// Prepare builds the transaction at the leg's nonce, has it signed, and checks the signature matches what was built.
func (c *EVMChain) Prepare(ctx context.Context, step Step) (Signed, error) {
	if step.Leg.Nonce == nil {
		return Signed{}, fmt.Errorf("%w: EVM leg has no nonce", ErrBadMovement)
	}
	to, data, err := c.Calldata(step)
	if err != nil {
		return Signed{}, err
	}
	from := common.HexToAddress(step.Leg.SignerAddress)
	fees, err := c.rpc.SuggestFees(ctx)
	if err != nil {
		return Signed{}, err
	}
	gas, err := c.rpc.EstimateGas(ctx, from, to, nil, data)
	if err != nil {
		return Signed{}, fmt.Errorf("transit: estimate gas: %w", err)
	}
	tx, err := evm.NewTx(evm.TxRequest{ChainID: c.chainID, Nonce: uint64(*step.Leg.Nonce), To: to, Data: data, Gas: gas + gas/4, Fees: fees})
	if err != nil {
		return Signed{}, err
	}
	raw, signed, err := evm.SignAndVerify(ctx, c.signer, from, tx)
	if err != nil {
		return Signed{}, err
	}
	return Signed{TxHash: strings.ToLower(signed.Hash().Hex()), Raw: raw}, nil
}

// Broadcast sends the signed transaction; a node that already has it is not an error.
func (c *EVMChain) Broadcast(ctx context.Context, _ Step, signed Signed) error {
	_, err := c.rpc.SendRawTransaction(ctx, signed.Raw)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "already known") {
		return nil
	}
	return err
}

// Check reads the receipt: confirmed once deep enough, failed if reverted, gone if unknown while its nonce is still
// free. When the nonce is used but this hash has no receipt, an earlier attempt at the same nonce replaced it, so
// their receipts are read and whichever landed settles the leg under its own hash.
func (c *EVMChain) Check(ctx context.Context, step Step) (Outcome, error) {
	if step.Leg.TxHash == nil || step.Leg.Nonce == nil {
		return Outcome{}, fmt.Errorf("%w: leg was never signed", ErrBadMovement)
	}
	receipt, err := c.rpc.Receipt(ctx, common.HexToHash(*step.Leg.TxHash))
	if errors.Is(err, evm.ErrNotFound) {
		next, err := c.rpc.PendingNonce(ctx, common.HexToAddress(step.Leg.SignerAddress))
		if err != nil {
			return Outcome{}, err
		}
		if next <= uint64(*step.Leg.Nonce) {
			return Outcome{State: StateGone, NonceFree: true, Reason: "transaction unknown to the node"}, nil
		}
		return c.earlier(ctx, step)
	}
	if err != nil {
		return Outcome{}, err
	}
	return c.outcome(ctx, step, receipt, "")
}

// earlier reads the receipts of the earlier attempts that used the leg's nonce and settles on the one that landed.
func (c *EVMChain) earlier(ctx context.Context, step Step) (Outcome, error) {
	for _, hash := range step.Earlier {
		receipt, err := c.rpc.Receipt(ctx, common.HexToHash(hash))
		if errors.Is(err, evm.ErrNotFound) {
			continue
		}
		if err != nil {
			return Outcome{}, err
		}
		return c.outcome(ctx, step, receipt, strings.ToLower(hash))
	}
	return Outcome{State: StatePending, Reason: "nonce used but no receipt yet"}, nil
}

// outcome turns a receipt into what the leg reports, with the gas it paid; hash names the transaction when it is not the leg's own.
func (c *EVMChain) outcome(ctx context.Context, step Step, receipt *types.Receipt, hash string) (Outcome, error) {
	fee, err := c.gasCost(ctx, receipt)
	if err != nil {
		return Outcome{}, err
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return Outcome{State: StateFailed, Reason: "transaction reverted", FeeAmount: fee, TxHash: hash}, nil
	}
	head, err := c.rpc.Head(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if head.Number+1 < receipt.BlockNumber.Uint64()+uint64(max(step.Confirmations, 1)) {
		return Outcome{State: StatePending, Reason: "waiting for confirmations"}, nil
	}
	out := Outcome{State: StateConfirmed, FeeAmount: fee, TxHash: hash}
	if step.Leg.Action == ActionCCTPBurn {
		out.MessageHash = c.messageHash(receipt)
	}
	return out, nil
}

// MintReceived reports whether the message a mint carries was already received on this chain, by whoever sent it.
func (c *EVMChain) MintReceived(ctx context.Context, step Step) (bool, error) {
	msg, err := cctp.DecodeMessage(step.Message)
	if err != nil {
		return false, err
	}
	out, err := c.rpc.Call(ctx, c.cctp.MessageTransmitterV2, append(slices.Clone(usedNoncesSelector), msg.Nonce[:]...), nil)
	if err != nil {
		return false, err
	}
	return new(big.Int).SetBytes(out).Sign() != 0, nil
}

// FillNonce sends a zero-value transfer from signer to itself at nonce, unless the nonce is already used.
func (c *EVMChain) FillNonce(ctx context.Context, signer string, nonce int64) (string, error) {
	from := common.HexToAddress(signer)
	next, err := c.rpc.PendingNonce(ctx, from)
	if err != nil {
		return "", err
	}
	if next > uint64(nonce) {
		return "", nil
	}
	fees, err := c.rpc.SuggestFees(ctx)
	if err != nil {
		return "", err
	}
	tx, err := evm.NewTx(evm.TxRequest{ChainID: c.chainID, Nonce: uint64(nonce), To: from, Gas: 21_000, Fees: fees})
	if err != nil {
		return "", err
	}
	raw, signed, err := evm.SignAndVerify(ctx, c.signer, from, tx)
	if err != nil {
		return "", err
	}
	if err := c.Broadcast(ctx, Step{}, Signed{Raw: raw}); err != nil {
		return "", err
	}
	return strings.ToLower(signed.Hash().Hex()), nil
}

// messageHash finds the CCTP message the burn emitted and returns its hash.
func (c *EVMChain) messageHash(r *types.Receipt) string {
	for _, l := range r.Logs {
		if l.Address != c.cctp.MessageTransmitterV2 || len(l.Topics) == 0 || l.Topics[0] != messageSentTopic || len(l.Data) < 64 {
			continue
		}
		size := new(big.Int).SetBytes(l.Data[32:64]).Uint64()
		if uint64(len(l.Data)) < 64+size {
			continue
		}
		return crypto.Keccak256Hash(l.Data[64 : 64+size]).Hex()
	}
	return ""
}

// gasCost is what a transaction paid in the chain's native coin: gas used at its price, plus the L1 data fee an OP
// Stack chain such as Base reports on the receipt.
func (c *EVMChain) gasCost(ctx context.Context, r *types.Receipt) (*big.Int, error) {
	if r.EffectiveGasPrice == nil {
		return nil, nil
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(r.GasUsed), r.EffectiveGasPrice)
	l1, err := c.rpc.L1Fee(ctx, r.TxHash)
	if err != nil {
		return nil, err
	}
	if l1 != nil {
		fee.Add(fee, l1)
	}
	return fee, nil
}
