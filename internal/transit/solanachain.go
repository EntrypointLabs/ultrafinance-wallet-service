// The Chain adapter for Solana. It builds an SPL transfer, a Squads spending-limit use, a CCTP burn with its fresh
// event account, or a CCTP mint, has the leg's wallet sign through the Signer, and keeps the blockhash's last valid
// block height in the leg's nonce column so a rerun can tell a transaction that may still land from one that never
// can. A confirmed burn's message is read back from its event account, whose rent Reclaim later gets back.

package transit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// SolanaRPC is the part of *solana.Client the Solana adapter uses.
type SolanaRPC interface {
	LatestBlockhash(ctx context.Context) (solana.Blockhash, error)
	Send(ctx context.Context, signed *sol.Transaction) (string, error)
	Confirm(ctx context.Context, signature string, lastValidBlockHeight uint64) error
	AccountData(ctx context.Context, address string) ([]byte, error)
	FeePayerSpent(ctx context.Context, signature string) (uint64, error)
}

// ErrEventAltered means the signer changed or dropped the event account's signature on a Solana burn.
var ErrEventAltered = errors.New("transit: signer dropped the burn event account's signature")

// ErrNotOurMint means an attested message would mint somewhere other than the leg's own USDC account.
var ErrNotOurMint = errors.New("transit: attested message mints to another account")

// MultisigOf returns the Squads multisig address behind a reserve wallet, whose address is the multisig's vault.
type MultisigOf func(reserve model.PlatformWallet) (sol.PublicKey, error)

// SolanaChain signs, sends and checks steps on Solana.
type SolanaChain struct {
	rpc        SolanaRPC
	signer     solana.Signer
	multisigOf MultisigOf
	addrs      cctp.Addresses
	checkWait  time.Duration
}

// solanaTx is what one Solana step runs: its instructions and, for a burn, the event account key that also signs.
type solanaTx struct {
	ixs   []sol.Instruction
	event sol.PrivateKey
}

// NewSolanaChain builds the Solana adapter for one CCTP network; checkWait bounds how long one check waits for a status.
func NewSolanaChain(rpc SolanaRPC, signer solana.Signer, multisigOf MultisigOf, addrs cctp.Addresses, checkWait time.Duration) *SolanaChain {
	if checkWait <= 0 {
		checkWait = 2 * time.Second
	}
	return &SolanaChain{rpc: rpc, signer: signer, multisigOf: multisigOf, addrs: addrs, checkWait: checkWait}
}

// SquadsMultisig derives a reserve's multisig address from the server secret and the wallet's deploy salt.
func SquadsMultisig(secret []byte) MultisigOf {
	return func(reserve model.PlatformWallet) (sol.PublicKey, error) {
		if reserve.DeploySalt == nil {
			return sol.PublicKey{}, fmt.Errorf("%w: reserve has no deploy salt", ErrBadMovement)
		}
		key, err := squads.DeriveCreateKey(secret, *reserve.DeploySalt)
		if err != nil {
			return sol.PublicKey{}, err
		}
		return squads.MultisigPDA(key.PublicKey()), nil
	}
}

// instructions returns what a step runs, paid for by the leg's signer.
func (c *SolanaChain) instructions(ctx context.Context, step Step) (solanaTx, error) {
	amount := step.Amount.Uint64()
	if !step.Amount.IsUint64() {
		return solanaTx{}, fmt.Errorf("%w: amount too large for Solana", ErrBadMovement)
	}
	var ixs []sol.Instruction
	var err error
	switch step.Leg.Action {
	case ActionTransfer:
		ixs, err = solana.TransferInstructions(solana.Transfer{
			FeePayer: step.Leg.SignerAddress, FromOwner: step.From.Address, ToOwner: step.To.Address, Mint: step.Token,
			Amount: amount, Decimals: uint8(step.Decimals), TokenProgram: sol.TokenProgramID.String(),
		})
	case ActionSpendingLimitPull:
		ixs, err = c.pull(step, amount)
	case ActionCCTPBurn:
		return c.burn(step, amount)
	case ActionCCTPMint:
		ixs, err = c.mint(ctx, step)
	default:
		err = fmt.Errorf("%w: %s on Solana", ErrUnsupportedStep, step.Leg.Action)
	}
	return solanaTx{ixs: ixs}, err
}

// burn builds a CCTP deposit_for_burn from the signer's USDC account, with a fresh event account the signer pays rent for.
func (c *SolanaChain) burn(step Step, amount uint64) (solanaTx, error) {
	b := step.Burn
	if b == nil || b.MaxFee == nil || !b.MaxFee.IsUint64() {
		return solanaTx{}, fmt.Errorf("%w: burn needs a fee quote", ErrBadMovement)
	}
	owner, err := sol.PublicKeyFromBase58(step.Leg.SignerAddress)
	if err != nil {
		return solanaTx{}, err
	}
	from, _, err := sol.FindAssociatedTokenAddress(owner, c.addrs.SolanaUSDC)
	if err != nil {
		return solanaTx{}, err
	}
	plan, err := cctp.PrepareSolanaBurn(c.addrs, cctp.SolanaBurn{
		Owner: owner, EventRentPayer: owner, BurnTokenAccount: from, Amount: amount,
		DestinationDomain: b.DestinationDomain, MintRecipient: b.MintRecipient, DestinationCaller: b.DestinationCaller,
		MaxFee: b.MaxFee.Uint64(), Finality: b.Finality, HookData: b.HookData,
	})
	if err != nil {
		return solanaTx{}, err
	}
	return solanaTx{ixs: []sol.Instruction{plan.Instruction}, event: plan.EventAccount}, nil
}

// mint builds receive_message for an attested message, after making sure the signer's USDC account exists; it
// refuses a message whose mint recipient is not that account.
func (c *SolanaChain) mint(ctx context.Context, step Step) ([]sol.Instruction, error) {
	msg, err := cctp.DecodeMessage(step.Message)
	if err != nil {
		return nil, err
	}
	owner, err := sol.PublicKeyFromBase58(step.Leg.SignerAddress)
	if err != nil {
		return nil, err
	}
	ata, _, err := sol.FindAssociatedTokenAddress(owner, c.addrs.SolanaUSDC)
	if err != nil {
		return nil, err
	}
	if msg.MintRecipient != cctp.SolanaAddressToBytes32(ata) {
		return nil, ErrNotOurMint
	}
	feeAccount, err := cctp.SolanaFeeRecipientTokenAccount(ctx, c.rpc, c.addrs)
	if err != nil {
		return nil, err
	}
	create, err := solana.CreateATAIdempotent(owner, owner, c.addrs.SolanaUSDC, sol.TokenProgramID)
	if err != nil {
		return nil, err
	}
	receive, err := cctp.SolanaReceiveMessage(c.addrs, cctp.SolanaReceive{
		Payer: owner, Caller: owner, Message: step.Message, Attestation: step.Attestation,
		RecipientTokenAccount: ata, FeeRecipientTokenAccount: feeAccount,
	})
	if err != nil {
		return nil, err
	}
	return []sol.Instruction{create, receive}, nil
}

// pull builds the till's spending-limit use, paying the till only, after making sure its token account exists.
func (c *SolanaChain) pull(step Step, amount uint64) ([]sol.Instruction, error) {
	if step.To.Address != step.Leg.SignerAddress {
		return nil, ErrPullNotToTill
	}
	if step.SpendingLimit == nil || step.SpendingLimit.OnchainRef == nil || step.From.PlatformWallet == nil {
		return nil, fmt.Errorf("%w: pull needs an on-chain spending limit", ErrBadMovement)
	}
	multisig, err := c.multisigOf(*step.From.PlatformWallet)
	if err != nil {
		return nil, err
	}
	till, err := sol.PublicKeyFromBase58(step.To.Address)
	if err != nil {
		return nil, err
	}
	limit, err := sol.PublicKeyFromBase58(*step.SpendingLimit.OnchainRef)
	if err != nil {
		return nil, err
	}
	mint, err := sol.PublicKeyFromBase58(step.Token)
	if err != nil {
		return nil, err
	}
	ata, err := solana.CreateATAIdempotent(till, till, mint, sol.TokenProgramID)
	if err != nil {
		return nil, err
	}
	use, err := squads.NewSpendingLimitUse(squads.UseSpendingLimit{
		Multisig: multisig, Member: till, SpendingLimit: limit, Mint: mint, TokenProgram: sol.TokenProgramID,
		Destination: till, Amount: amount, Decimals: uint8(step.Decimals),
	})
	if err != nil {
		return nil, err
	}
	return []sol.Instruction{ata, use}, nil
}

// Prepare builds the transaction on a fresh blockhash and has the leg's signer sign it; a burn's event account signs first.
func (c *SolanaChain) Prepare(ctx context.Context, step Step) (Signed, error) {
	built, err := c.instructions(ctx, step)
	if err != nil {
		return Signed{}, err
	}
	signed, err := c.signed(ctx, step.Leg.SignerAddress, built)
	if err == nil && built.event != nil {
		signed.EventAccount = built.event.PublicKey().String()
	}
	return signed, err
}

// signed builds instructions into a transaction paid for by payer on a fresh blockhash and has payer sign it.
func (c *SolanaChain) signed(ctx context.Context, payer string, built solanaTx) (Signed, error) {
	bh, err := c.rpc.LatestBlockhash(ctx)
	if err != nil {
		return Signed{}, err
	}
	tx, err := solana.BuildTransaction(payer, built.ixs, bh.Hash)
	if err != nil {
		return Signed{}, err
	}
	var eventSig sol.Signature
	if built.event != nil {
		if _, err := tx.PartialSign(func(key sol.PublicKey) *sol.PrivateKey {
			if key.Equals(built.event.PublicKey()) {
				return &built.event
			}
			return nil
		}); err != nil {
			return Signed{}, fmt.Errorf("transit: sign with event account: %w", err)
		}
		at := slices.Index(tx.Message.AccountKeys, built.event.PublicKey())
		if at < 0 || at >= len(tx.Signatures) {
			return Signed{}, ErrEventAltered
		}
		eventSig = tx.Signatures[at]
	}
	signed, err := solana.Sign(ctx, c.signer, payer, tx)
	if err != nil {
		return Signed{}, err
	}
	if built.event != nil && !slices.Contains(signed.Signatures, eventSig) {
		return Signed{}, ErrEventAltered
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		return Signed{}, err
	}
	lastValid := int64(bh.LastValidBlockHeight)
	return Signed{TxHash: signed.Signatures[0].String(), Raw: raw, Nonce: &lastValid}, nil
}

// Broadcast sends the signed transaction.
func (c *SolanaChain) Broadcast(ctx context.Context, _ Step, signed Signed) error {
	tx, err := sol.TransactionFromBytes(signed.Raw)
	if err != nil {
		return err
	}
	_, err = c.rpc.Send(ctx, tx)
	return err
}

// Check waits briefly for the signature: confirmed, failed, gone once its blockhash has expired, otherwise pending.
// A transaction that landed, failed or not, reports what its fee payer spent on fees and rent as its gas.
func (c *SolanaChain) Check(ctx context.Context, step Step) (Outcome, error) {
	if step.Leg.TxHash == nil || step.Leg.Nonce == nil {
		return Outcome{}, fmt.Errorf("%w: leg was never signed", ErrBadMovement)
	}
	wait, cancel := context.WithTimeout(ctx, c.checkWait)
	defer cancel()
	err := c.rpc.Confirm(wait, *step.Leg.TxHash, uint64(*step.Leg.Nonce))
	var out Outcome
	switch {
	case err == nil && step.Leg.Action == ActionCCTPBurn:
		out, err = c.burnOutcome(ctx, step.Leg)
		if err != nil {
			return Outcome{}, err
		}
	case err == nil:
		out = Outcome{State: StateConfirmed}
	case errors.Is(err, solana.ErrTxFailed):
		out = Outcome{State: StateFailed, Reason: err.Error()}
	case errors.Is(err, solana.ErrBlockhashExpired):
		return Outcome{State: StateGone, Reason: "blockhash expired before the transaction landed"}, nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return Outcome{State: StatePending}, nil
	default:
		return Outcome{}, err
	}
	spent, err := c.rpc.FeePayerSpent(ctx, *step.Leg.TxHash)
	if err != nil {
		return Outcome{}, err
	}
	out.FeeAmount = new(big.Int).SetUint64(spent)
	return out, nil
}

// MintReceived reports whether the message a mint carries was already received, by whoever sent it: its used-nonce account exists.
func (c *SolanaChain) MintReceived(ctx context.Context, step Step) (bool, error) {
	msg, err := cctp.DecodeMessage(step.Message)
	if err != nil {
		return false, err
	}
	used, _, err := sol.FindProgramAddress([][]byte{[]byte("used_nonce"), msg.Nonce[:]}, c.addrs.SolanaMessageTransmitter)
	if err != nil {
		return false, err
	}
	data, err := c.rpc.AccountData(ctx, used.String())
	return data != nil, err
}

// burnOutcome reads a confirmed burn's message from its event account and returns its hash.
func (c *SolanaChain) burnOutcome(ctx context.Context, leg model.MovementLeg) (Outcome, error) {
	if leg.SolanaEventAccount == nil {
		return Outcome{}, fmt.Errorf("%w: Solana burn has no event account", ErrBadMovement)
	}
	data, err := c.rpc.AccountData(ctx, *leg.SolanaEventAccount)
	if err != nil {
		return Outcome{}, err
	}
	msg, err := eventMessage(data)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{State: StateConfirmed, MessageHash: crypto.Keccak256Hash(msg).Hex()}, nil
}

// eventMessage finds the CCTP message in a MessageSent event account: after the Anchor prefix and the rent payer,
// with or without the created_at time CCTP v2 adds, as a length-prefixed byte string that runs to the end.
func eventMessage(data []byte) ([]byte, error) {
	for _, at := range []int{8 + 32 + 8, 8 + 32} {
		if len(data) < at+4 {
			continue
		}
		n := int(binary.LittleEndian.Uint32(data[at : at+4]))
		body := data[at+4:]
		if n > len(body) || len(bytes.TrimRight(body[n:], "\x00")) > 0 {
			continue
		}
		if _, err := cctp.DecodeMessage(body[:n]); err == nil {
			return body[:n], nil
		}
	}
	return nil, fmt.Errorf("%w: event account holds no CCTP message", ErrNoMessageHash)
}

// Reclaim signs the transaction that closes a burn's event account and pays its rent back to the burn's signer.
func (c *SolanaChain) Reclaim(ctx context.Context, leg model.MovementLeg, message, attestation []byte) (Signed, error) {
	if leg.SolanaEventAccount == nil {
		return Signed{}, fmt.Errorf("%w: leg has no event account", ErrBadMovement)
	}
	payee, err := sol.PublicKeyFromBase58(leg.SignerAddress)
	if err != nil {
		return Signed{}, err
	}
	event, err := sol.PublicKeyFromBase58(*leg.SolanaEventAccount)
	if err != nil {
		return Signed{}, err
	}
	ix, err := cctp.SolanaReclaimEventAccount(c.addrs, cctp.SolanaReclaim{
		Payee: payee, EventAccount: event, Attestation: attestation, DestinationMessage: message,
	})
	if err != nil {
		return Signed{}, err
	}
	return c.signed(ctx, leg.SignerAddress, solanaTx{ixs: []sol.Instruction{ix}})
}

// EventAccountExists reports whether a burn's event account is still open on chain.
func (c *SolanaChain) EventAccountExists(ctx context.Context, address string) (bool, error) {
	data, err := c.rpc.AccountData(ctx, address)
	return data != nil, err
}
