// CCTP out of HyperCore. The till signs sendToEvmWithData; Hyperliquid hands the USDC to Circle's CoreDepositWallet,
// which burns it on HyperEVM with the forwarding hook, and the reply names no transaction. So the leg is confirmed by
// finding that MessageSent: from domain 19 to our domain and recipient, for exactly our amount, sent by the
// CoreDepositWallet or the USDC system address, within a window from broadcast; the mint is then followed through Iris.
// A withdrawal not above Circle's quoted forwarding fee is refused before anything is signed.

package transit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// ActionHyperCoreWithdraw is the leg that withdraws USDC out of HyperCore through CCTP.
const ActionHyperCoreWithdraw = "hypercore_withdraw"

// These are the defaults of the HyperCore withdrawal adapter.
const (
	defaultWithdrawGas      = 200_000
	defaultBurnLookback     = 20_000
	defaultBurnLogChunk     = 1_000
	burnWindowSlack         = 2 * time.Minute
	failureBelowForwardFee  = "below_forwarding_fee"
	alertBurnMissing        = "hypercore_burn_missing"
	hyperCoreUSDCSystemAddr = "0x2000000000000000000000000000000000000000"
)

var (
	ErrBelowForwardFee = errors.New("transit: the withdrawal is not above Circle's forwarding fee for the route")
	ErrRejected        = errors.New("transit: the venue refused the step outright")
)

// Withdrawal is what a HyperCore withdrawal asks Circle for: the destination domain and recipient, and the hook data.
type Withdrawal struct {
	Domain    cctp.Domain
	Recipient string
	Encoding  string
	Mint      [32]byte
	HookData  []byte
}

// HyperCoreAPI is the part of the Hyperliquid client the adapter uses; *hyperliquid.Client is one.
type HyperCoreAPI interface {
	SendToEvmWithData(r hyperliquid.SendToEvmRequest) (hyperliquid.Action, error)
	Sign(ctx context.Context, a hyperliquid.Action) (hyperliquid.Signature, error)
	Submit(ctx context.Context, a hyperliquid.Action, sig hyperliquid.Signature) error
}

// HyperEVMLogs reads HyperEVM blocks and logs; *evm.Client is one.
type HyperEVMLogs interface {
	evm.Headers
	evm.LogFilterer
}

// HyperCoreChain signs and submits HyperCore withdrawals and finds the HyperEVM burns they make.
type HyperCoreChain struct {
	hl       HyperCoreAPI
	hyperEVM HyperEVMLogs
	addrs    cctp.Addresses
	gas      uint64
	lookback uint64
}

// NewHyperCoreChain builds the HyperCore adapter over the Hyperliquid client and a HyperEVM reader.
func NewHyperCoreChain(hl HyperCoreAPI, hyperEVM HyperEVMLogs, addrs cctp.Addresses) *HyperCoreChain {
	return &HyperCoreChain{hl: hl, hyperEVM: hyperEVM, addrs: addrs, gas: defaultWithdrawGas, lookback: defaultBurnLookback}
}

// action rebuilds the sendToEvmWithData of a step; the same leg always gives the same action.
func (c *HyperCoreChain) action(step Step) (hyperliquid.Action, error) {
	if step.Withdraw == nil || step.Leg.Nonce == nil {
		return hyperliquid.Action{}, fmt.Errorf("%w: withdrawal without its request or nonce", ErrUnsupportedStep)
	}
	hook := ""
	if len(step.Withdraw.HookData) > 0 {
		hook = hexutil.Encode(step.Withdraw.HookData)
	}
	return c.hl.SendToEvmWithData(hyperliquid.SendToEvmRequest{
		From: step.Leg.SignerAddress, Amount: model.FormatUnits(model.MustAmount(step.Amount.String()), step.Decimals),
		SourceDex: hyperliquid.SourceDexPerp, Recipient: step.Withdraw.Recipient, Encoding: step.Withdraw.Encoding,
		DestinationDomain: uint32(step.Withdraw.Domain), GasLimit: c.gas, HookData: hook, Nonce: *step.Leg.Nonce,
	})
}

// Prepare signs the withdrawal at the leg's nonce; its reference stands in for a hash until the burn is found.
func (c *HyperCoreChain) Prepare(ctx context.Context, step Step) (Signed, error) {
	a, err := c.action(step)
	if err != nil {
		return Signed{}, err
	}
	sig, err := c.hl.Sign(ctx, a)
	if err != nil {
		return Signed{}, err
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		return Signed{}, err
	}
	return Signed{TxHash: withdrawRef(step.Leg), Raw: raw, Nonce: step.Leg.Nonce}, nil
}

// Broadcast submits the signed withdrawal; a plain refusal from Hyperliquid is ErrRejected, anything else may have landed.
func (c *HyperCoreChain) Broadcast(ctx context.Context, step Step, signed Signed) error {
	a, err := c.action(step)
	if err != nil {
		return err
	}
	var sig hyperliquid.Signature
	if err := json.Unmarshal(signed.Raw, &sig); err != nil {
		return err
	}
	err = c.hl.Submit(ctx, a, sig)
	if errors.Is(err, venue.ErrRejected) {
		return fmt.Errorf("%w: %w", ErrRejected, err)
	}
	return err
}

// Check looks for the HyperEVM burn the withdrawal made and confirms the leg with it once deep enough.
func (c *HyperCoreChain) Check(ctx context.Context, step Step) (Outcome, error) {
	if step.Withdraw == nil {
		return Outcome{}, fmt.Errorf("%w: withdrawal without its request", ErrUnsupportedStep)
	}
	since := step.Leg.UpdatedAt
	if step.Leg.BroadcastAt != nil {
		since = *step.Leg.BroadcastAt
	}
	head, err := c.hyperEVM.Head(ctx)
	if err != nil {
		return Outcome{}, err
	}
	floor := uint64(0)
	if head.Number > c.lookback {
		floor = head.Number - c.lookback
	}
	from, _, err := evm.FirstBlockSince(ctx, c.hyperEVM, uint64(max(since.Add(-burnWindowSlack).Unix(), 0)), floor)
	if err != nil {
		return Outcome{}, err
	}
	q := ethereum.FilterQuery{Addresses: []common.Address{c.addrs.MessageTransmitterV2}, Topics: [][]common.Hash{{messageSentTopic}}}
	logs, err := evm.ScanLogs(ctx, c.hyperEVM, q, from, head.Number, defaultBurnLogChunk)
	if err != nil {
		return Outcome{}, err
	}
	for _, l := range logs {
		raw, ok := c.matchBurn(l, step)
		if !ok {
			continue
		}
		if head.Number+1 < l.BlockNumber+uint64(max(step.Confirmations, 1)) {
			return Outcome{State: StatePending}, nil
		}
		return Outcome{State: StateConfirmed, MessageHash: crypto.Keccak256Hash(raw).Hex(), TxHash: strings.ToLower(l.TxHash.Hex())}, nil
	}
	return Outcome{State: StatePending, Reason: "no matching HyperEVM burn yet"}, nil
}

// matchBurn decodes a MessageSent log and reports whether it is our withdrawal's burn and not one already claimed.
func (c *HyperCoreChain) matchBurn(l types.Log, step Step) ([]byte, bool) {
	raw, err := messageSentBytes(l.Data)
	if err != nil {
		return nil, false
	}
	m, err := cctp.DecodeMessage(raw)
	if err != nil || m.Amount == nil {
		return nil, false
	}
	sender := common.BytesToAddress(m.MessageSender[12:])
	fromHyperCore := sender == c.addrs.CoreDepositWallet || sender == common.HexToAddress(hyperCoreUSDCSystemAddr)
	ours := m.SourceDomain == cctp.DomainHyperEVM && m.DestinationDomain == step.Withdraw.Domain &&
		m.MintRecipient == step.Withdraw.Mint && m.Amount.Cmp(step.Amount) == 0 &&
		common.BytesToAddress(m.BurnToken[12:]) == c.addrs.HyperEVMUSDC && fromHyperCore
	if !ours {
		return nil, false
	}
	hash := crypto.Keccak256Hash(raw).Hex()
	for _, taken := range step.Taken {
		if strings.EqualFold(taken, hash) {
			return nil, false
		}
	}
	return raw, true
}

// bytesArgs is the ABI layout of MessageSent's one argument.
var bytesArgs = abi.Arguments{{Type: mustType("bytes")}}

// mustType parses an ABI type name and panics if it is malformed.
func mustType(name string) abi.Type {
	t, err := abi.NewType(name, "", nil)
	if err != nil {
		panic(err)
	}
	return t
}

// messageSentBytes unpacks the CCTP message from MessageSent's log data.
func messageSentBytes(data []byte) ([]byte, error) {
	out, err := bytesArgs.Unpack(data)
	if err != nil || len(out) != 1 {
		return nil, fmt.Errorf("transit: bad MessageSent data: %w", err)
	}
	raw, ok := out[0].([]byte)
	if !ok {
		return nil, errors.New("transit: MessageSent data is not bytes")
	}
	return raw, nil
}

// withdrawRef names a HyperCore withdrawal by signer and nonce until its HyperEVM burn is found.
func withdrawRef(leg model.MovementLeg) string {
	return fmt.Sprintf("hl:%s:%d", strings.ToLower(leg.SignerAddress), *leg.Nonce)
}

// withdrawal works out what a HyperCore withdrawal asks for: an EVM address with Circle's default forwarding, or a Solana USDC account with the hook that creates it.
func (e *Executor) withdrawal(ctx context.Context, r route) (Withdrawal, error) {
	dst, ok := cctp.DomainForChain(r.To.ChainID)
	if !ok {
		return Withdrawal{}, fmt.Errorf("%w: %s has no CCTP domain", ErrBadMovement, r.To.ChainID)
	}
	family, err := chainFamily(ctx, e.db, r.To.ChainID)
	if err != nil {
		return Withdrawal{}, err
	}
	switch family {
	case "evm":
		if !common.IsHexAddress(r.To.Address) {
			return Withdrawal{}, fmt.Errorf("%w: %s is not an EVM address", ErrBadMovement, r.To.Address)
		}
		return Withdrawal{
			Domain: dst, Recipient: lower(r.To.Address), Encoding: hyperliquid.EncodingHex,
			Mint: cctp.AddressToBytes32(common.HexToAddress(r.To.Address)),
		}, nil
	case "solana":
		owner, err := sol.PublicKeyFromBase58(r.To.Address)
		if err != nil {
			return Withdrawal{}, fmt.Errorf("%w: %s is not a Solana address", ErrBadMovement, r.To.Address)
		}
		ata, err := solana.FindATA(owner.String(), e.addrs.SolanaUSDC.String(), sol.TokenProgramID.String())
		if err != nil {
			return Withdrawal{}, err
		}
		account := sol.MustPublicKeyFromBase58(ata)
		return Withdrawal{
			Domain: dst, Recipient: ata, Encoding: hyperliquid.EncodingBase58,
			Mint: cctp.SolanaAddressToBytes32(account), HookData: cctp.SolanaCreateATAHookData(owner),
		}, nil
	}
	return Withdrawal{}, fmt.Errorf("%w: CCTP out of HyperCore only lands on EVM chains or Solana", ErrBadMovement)
}

// forwardFloor returns the least a withdrawal must exceed: Circle's highest forwarding fee plus its highest protocol fee over every finality it quotes.
func (e *Executor) forwardFloor(ctx context.Context, w Withdrawal, amount *big.Int) (*big.Int, error) {
	fees, err := e.iris.Fees(ctx, cctp.FeeQuery{Source: cctp.DomainHyperEVM, Destination: w.Domain, Forward: true})
	if err != nil {
		return nil, fmt.Errorf("transit: forwarding fee quote: %w", err)
	}
	if len(fees) == 0 {
		return nil, errors.New("transit: Circle quoted no forwarding fee for the route")
	}
	floor := big.NewInt(0)
	for _, f := range fees {
		forward := big.NewInt(0)
		if f.ForwardFee != nil {
			forward = new(big.Int).Set(f.ForwardFee.MediumUnits())
			for _, v := range []int64{f.ForwardFee.Low, f.ForwardFee.High} {
				if big.NewInt(v).Cmp(forward) > 0 {
					forward = big.NewInt(v)
				}
			}
		}
		if total := cctp.MaxFee(amount, f.MinimumFeeBps, forward, 0); total.Cmp(floor) > 0 {
			floor = total
		}
	}
	return floor, nil
}

// belowForwardFee fails the leg and movement before signing when the withdrawal is not above Circle's forwarding fee, and reports whether it refused.
func (e *Executor) belowForwardFee(ctx context.Context, r route, leg model.MovementLeg) (bool, error) {
	w, err := e.withdrawal(ctx, r)
	if err != nil {
		return false, err
	}
	amount := r.Movement.Amount.BigInt()
	floor, err := e.forwardFloor(ctx, w, amount)
	if err != nil {
		return false, err
	}
	if amount.Cmp(floor) > 0 {
		return false, nil
	}
	reason := fmt.Sprintf("%s: %s is not above %s", ErrBelowForwardFee, amount, floor)
	return true, e.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := setLeg(ctx, tx, leg.ID, LegFailed, reason); err != nil {
			return err
		}
		return e.failMovement(ctx, tx, r.Movement, failureBelowForwardFee)
	})
}

// withdrawCheckStep adds what finding a withdrawal's burn needs: the request it made and the burns other legs already claimed.
func (e *Executor) withdrawCheckStep(ctx context.Context, r route, step Step) (Step, error) {
	w, err := e.withdrawal(ctx, r)
	if err != nil {
		return step, err
	}
	step.Withdraw = &w
	err = e.db.NewSelect().Table("movement_leg").Column("cctp_message_hash").
		Where("action = ?", ActionHyperCoreWithdraw).Where("cctp_message_hash is not null").Where("id <> ?", step.Leg.ID).
		Scan(ctx, &step.Taken)
	if err != nil {
		return step, fmt.Errorf("transit: claimed HyperEVM burns: %w", err)
	}
	return step, nil
}

// burnMissing tells staff once when a withdrawal's burn has not shown up on HyperEVM in time; the leg keeps waiting and is never sent again.
func (e *Executor) burnMissing(ctx context.Context, r route, leg model.MovementLeg) error {
	since := leg.UpdatedAt
	if leg.BroadcastAt != nil {
		since = *leg.BroadcastAt
	}
	if time.Since(since) < e.opts.ForwardAlertAfter {
		return nil
	}
	return e.alert(ctx, StuckLeg{MovementID: r.Movement.ID, LegID: leg.ID, Code: alertBurnMissing, Detail: "no matching HyperEVM burn found", Since: since})
}

// claimBurn makes sure no other withdrawal leg has confirmed with the same HyperEVM burn, under a lock on the burn.
func claimBurn(ctx context.Context, tx bun.Tx, legID uuid.UUID, messageHash string) error {
	if err := lock.AdvisoryXact(ctx, tx, "transit:hyperevm-burn:"+strings.ToLower(messageHash)); err != nil {
		return fmt.Errorf("transit: lock HyperEVM burn: %w", err)
	}
	taken, err := tx.NewSelect().Table("movement_leg").
		Where("action = ?", ActionHyperCoreWithdraw).Where("lower(cctp_message_hash) = ?", strings.ToLower(messageHash)).Where("id <> ?", legID).
		Exists(ctx)
	if err != nil {
		return fmt.Errorf("transit: read claimed HyperEVM burn: %w", err)
	}
	if taken {
		return errStale
	}
	return nil
}
