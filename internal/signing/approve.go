// The one-time USDC approval that lets an EVM till burn through Circle's TokenMessengerV2. It runs inside the
// caller's transaction: it reads the till's allowance on chain and does nothing when it is already unlimited;
// otherwise it reserves the till's next nonce, signs approve(TokenMessenger, max) through Privy and broadcasts.
// If the caller's transaction then rolls back the nonce is handed out again, so the same approval is re-sent.

package signing

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/nonce"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

var ErrNoChainRPC = errors.New("signing: no RPC is configured for this chain")

// ApproveRPC is the part of an EVM node the approval reads and sends through.
type ApproveRPC interface {
	Call(ctx context.Context, to common.Address, data []byte, block *big.Int) ([]byte, error)
	PendingNonce(ctx context.Context, addr common.Address) (uint64, error)
	SuggestFees(ctx context.Context) (evm.FeeQuote, error)
	EstimateGas(ctx context.Context, from, to common.Address, value *big.Int, data []byte) (uint64, error)
	SendRawTransaction(ctx context.Context, raw []byte) (common.Hash, error)
}

// CCTPApprover gives a till's USDC allowance to Circle's TokenMessengerV2, once per till and chain.
type CCTPApprover struct {
	rpcs    map[string]ApproveRPC
	signer  evm.Signer
	spender common.Address
}

// NewCCTPApprover returns an approver that reads and sends through rpcs, keyed by chain id, and signs with signer.
func NewCCTPApprover(rpcs map[string]ApproveRPC, signer evm.Signer, tokenMessenger common.Address) *CCTPApprover {
	return &CCTPApprover{rpcs: rpcs, signer: signer, spender: tokenMessenger}
}

// ApproveCCTP approves the TokenMessenger to take the till's USDC without limit, unless it already may.
func (a *CCTPApprover) ApproveCCTP(ctx context.Context, tx bun.Tx, chain model.Chain, till model.PlatformWallet, usdc string) error {
	rpc, ok := a.rpcs[chain.ID]
	if !ok || chain.EVMChainID == nil || till.Address == nil {
		return fmt.Errorf("%w: %s", ErrNoChainRPC, chain.ID)
	}
	owner, token := common.HexToAddress(*till.Address), common.HexToAddress(usdc)
	query, err := cctp.AllowanceCalldata(owner, a.spender)
	if err != nil {
		return err
	}
	out, err := rpc.Call(ctx, token, query, nil)
	if err != nil {
		return fmt.Errorf("signing: read allowance: %w", err)
	}
	if new(big.Int).SetBytes(out).Cmp(privy.MaxUint256) == 0 {
		return nil
	}
	n, err := a.nextNonce(ctx, tx, rpc, chain.ID, owner)
	if err != nil {
		return err
	}
	data, err := cctp.ApproveCalldata(a.spender, privy.MaxUint256)
	if err != nil {
		return err
	}
	fees, err := rpc.SuggestFees(ctx)
	if err != nil {
		return err
	}
	gas, err := rpc.EstimateGas(ctx, owner, token, nil, data)
	if err != nil {
		return fmt.Errorf("signing: estimate approve gas: %w", err)
	}
	unsigned, err := evm.NewTx(evm.TxRequest{ChainID: big.NewInt(*chain.EVMChainID), Nonce: uint64(n), To: token, Data: data, Gas: gas + gas/4, Fees: fees})
	if err != nil {
		return err
	}
	raw, _, err := evm.SignAndVerify(ctx, a.signer, owner, unsigned)
	if err != nil {
		return err
	}
	if _, err := rpc.SendRawTransaction(ctx, raw); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already known") {
		return fmt.Errorf("signing: send approve: %w", err)
	}
	return nil
}

// nextNonce raises the till's stored nonce to the chain's pending count and reserves the next one inside tx.
func (a *CCTPApprover) nextNonce(ctx context.Context, tx bun.Tx, rpc ApproveRPC, chainID string, owner common.Address) (int64, error) {
	pending, err := rpc.PendingNonce(ctx, owner)
	if err != nil {
		return 0, err
	}
	address := strings.ToLower(owner.Hex())
	if err := nonce.AtLeast(ctx, tx, chainID, address, int64(pending)); err != nil {
		return 0, err
	}
	return nonce.Take(ctx, tx, chainID, address)
}
