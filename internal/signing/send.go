// Ready-made senders for the plain "transfer" and "hypercore_send" legs: build, sign through the gate, record the
// hash, then send. The hash is written before the send, so a crash after sending still leaves the leg findable by
// the chain reader. An EVM send error leaves the leg broadcast for the receipt check, an expired Solana block hash
// drops the leg and adds a new attempt, and a HyperCore refusal fails the leg while an unknown outcome leaves it.

package signing

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// EVMChain is the part of an EVM client a transfer needs.
type EVMChain interface {
	SuggestFees(ctx context.Context) (evm.FeeQuote, error)
	EstimateGas(ctx context.Context, from, to common.Address, value *big.Int, data []byte) (uint64, error)
	SendRawTransaction(ctx context.Context, raw []byte) (common.Hash, error)
}

// SolanaChain is the part of a Solana client a transfer needs.
type SolanaChain interface {
	LatestBlockhash(ctx context.Context) (solana.Blockhash, error)
	Send(ctx context.Context, signed *sol.Transaction) (string, error)
	Confirm(ctx context.Context, signature string, lastValidBlockHeight uint64) error
}

// HyperCore is the part of the Hyperliquid client a HyperCore USDC send needs.
type HyperCore interface {
	UsdSend(from, destination, amount string, nonce int64) (hyperliquid.Action, error)
	Submit(ctx context.Context, a hyperliquid.Action, sig hyperliquid.Signature) error
}

// SendEVMTransfer signs and sends the leg's ERC-20 transfer and returns its transaction hash.
func (s *Service) SendEVMTransfer(ctx context.Context, legID uuid.UUID, chain EVMChain) (string, error) {
	p, err := s.Prepare(ctx, legID)
	if err != nil {
		return "", err
	}
	if p.Chain.EVMChainID == nil || p.Asset.ContractAddress == nil {
		return "", s.fail(ctx, p, fmt.Errorf("signing: leg %s is not an EVM token transfer", legID))
	}
	from, token, to := common.HexToAddress(p.From.Address), common.HexToAddress(*p.Asset.ContractAddress), common.HexToAddress(p.To)
	data, err := evm.ERC20TransferData(to, amountBig(p))
	if err != nil {
		return "", s.fail(ctx, p, err)
	}
	fees, err := chain.SuggestFees(ctx)
	if err != nil {
		return "", err
	}
	gas, err := chain.EstimateGas(ctx, from, token, nil, data)
	if err != nil {
		return "", err
	}
	tx, err := evm.NewTx(evm.TxRequest{
		ChainID: big.NewInt(*p.Chain.EVMChainID), Nonce: uint64(*p.Leg.Nonce), To: token, Data: data, Gas: gas, Fees: fees,
	})
	if err != nil {
		return "", s.fail(ctx, p, err)
	}
	raw, signed, err := s.SignEVM(ctx, p, tx)
	if err != nil {
		return "", s.failIfRefused(ctx, p, err)
	}
	hash := signed.Hash().Hex()
	if err := s.MarkBroadcast(ctx, p, strings.ToLower(hash)); err != nil {
		return "", s.failIfRefused(ctx, p, err)
	}
	if _, err := chain.SendRawTransaction(ctx, raw); err != nil {
		return strings.ToLower(hash), fmt.Errorf("signing: send %s: %w", hash, err)
	}
	return strings.ToLower(hash), nil
}

// SendSolanaTransfer signs and sends the leg's SPL token transfer; on an expired block hash it drops the leg and returns the new attempt's id.
func (s *Service) SendSolanaTransfer(ctx context.Context, legID uuid.UUID, chain SolanaChain) (string, uuid.UUID, error) {
	p, err := s.Prepare(ctx, legID)
	if err != nil {
		return "", uuid.Nil, err
	}
	if p.Asset.ContractAddress == nil || !p.Movement.Amount.BigInt().IsUint64() {
		return "", uuid.Nil, s.fail(ctx, p, fmt.Errorf("signing: leg %s is not a Solana token transfer", legID))
	}
	bh, err := chain.LatestBlockhash(ctx)
	if err != nil {
		return "", uuid.Nil, err
	}
	tx, err := solana.BuildTransfer(solana.Transfer{
		FeePayer: p.From.Address, FromOwner: p.From.Address, ToOwner: p.To, Mint: *p.Asset.ContractAddress,
		Amount: p.Movement.Amount.BigInt().Uint64(), Decimals: uint8(p.Asset.Decimals),
	}, bh.Hash)
	if err != nil {
		return "", uuid.Nil, s.fail(ctx, p, err)
	}
	signed, err := s.SignSolana(ctx, p, tx)
	if err != nil {
		return "", uuid.Nil, s.failIfRefused(ctx, p, err)
	}
	sig := signed.Signatures[0].String()
	if err := s.MarkBroadcast(ctx, p, sig); err != nil {
		return "", uuid.Nil, s.failIfRefused(ctx, p, err)
	}
	if _, err := chain.Send(ctx, signed); err != nil {
		return sig, uuid.Nil, fmt.Errorf("signing: send %s: %w", sig, err)
	}
	if err := chain.Confirm(ctx, sig, bh.LastValidBlockHeight); errors.Is(err, solana.ErrBlockhashExpired) {
		next, aerr := s.NewAttempt(ctx, p.Leg.ID, "block hash expired", false)
		if aerr != nil {
			return sig, uuid.Nil, aerr
		}
		return sig, next.ID, err
	} else if err != nil {
		return sig, uuid.Nil, err
	}
	return sig, uuid.Nil, nil
}

// SendHyperCoreUSD signs and submits the leg's HyperCore usdSend and returns the reference recorded as its hash.
func (s *Service) SendHyperCoreUSD(ctx context.Context, legID uuid.UUID, hc HyperCore) (string, error) {
	p, err := s.Prepare(ctx, legID)
	if err != nil {
		return "", err
	}
	amount := model.FormatUnits(p.Movement.Amount, p.Asset.Decimals)
	a, err := hc.UsdSend(p.From.Address, p.To, amount, *p.Leg.Nonce)
	if err != nil {
		return "", s.fail(ctx, p, err)
	}
	sig, err := s.SignTypedData(ctx, p, a)
	if err != nil {
		return "", s.failIfRefused(ctx, p, err)
	}
	ref := HyperCoreRef(p.From.Address, *p.Leg.Nonce)
	if err := s.MarkBroadcast(ctx, p, ref); err != nil {
		return "", s.failIfRefused(ctx, p, err)
	}
	if err := hc.Submit(ctx, a, sig); err != nil {
		if !errors.Is(err, venue.ErrUnconfirmed) {
			return ref, s.fail(ctx, p, err)
		}
		return ref, err
	}
	return ref, nil
}

// HyperCoreRef is the reference stored as a HyperCore leg's tx_hash: the sender and the action nonce, unique per sender.
func HyperCoreRef(sender string, nonce int64) string {
	return hyperliquid.ActionRef(sender, nonce)
}

// fail marks the leg failed and returns the cause, or the marking error if that went wrong.
func (s *Service) fail(ctx context.Context, p Prepared, cause error) error {
	if err := s.MarkFailed(ctx, p, cause); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// gateRefusals are the checks that may pass later, such as a paused business or a full till cap.
var gateRefusals = []error{
	ErrSigningPaused, ErrWalletNotActive, ErrReconciliationMismatch, ErrDestinationNotReady,
	ErrNoFloatRule, ErrOverTransferCap, ErrOverDailyCap,
}

// integrityRefusals mean what came back from Privy, or what was handed in, is not what the leg describes.
var integrityRefusals = []error{
	ErrMovementClosed, ErrLegMismatch, ErrWrongTypedDataSigner,
	evm.ErrWrongSender, evm.ErrTxMismatch, solana.ErrSignerAltered, solana.ErrNotSigned,
}

// failIfRefused fails the leg on an integrity refusal, puts it back to pending on a gate refusal, and leaves it signing otherwise.
func (s *Service) failIfRefused(ctx context.Context, p Prepared, err error) error {
	if isAny(err, integrityRefusals) {
		return s.fail(ctx, p, err)
	}
	if isAny(err, gateRefusals) {
		if rerr := s.release(ctx, p); rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	return err
}

// isAny reports whether err matches any of the targets.
func isAny(err error, targets []error) bool {
	for _, t := range targets {
		if errors.Is(err, t) {
			return true
		}
	}
	return false
}
