// Builds the unsigned USDC transfer transaction: create the receiver's token account if missing, then TransferChecked.
// Every address goes through FindATA, so the sender and receiver are wallet owners, never raw token accounts.
// The fee payer is given separately, so a gas wallet can pay fees for a till's transfer.

package solana

import (
	"errors"
	"fmt"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
)

// createIdempotent is the associated token account instruction that does nothing if the account already exists.
const createIdempotent = 1

var ErrInvalidTransfer = errors.New("solana: invalid transfer")

// Transfer describes one SPL token transfer between two wallets.
type Transfer struct {
	FeePayer     string
	FromOwner    string
	ToOwner      string
	Mint         string
	Amount       uint64
	Decimals     uint8
	TokenProgram string
}

// FindATA returns the associated token account of an owner for a mint under a token program.
func FindATA(owner, mint, tokenProgram string) (string, error) {
	keys, err := parseKeys(owner, mint, tokenProgram)
	if err != nil {
		return "", err
	}
	ata, _, err := sol.FindAssociatedTokenAddressWithProgram(keys[0], keys[1], keys[2])
	if err != nil {
		return "", fmt.Errorf("solana: find token account: %w", err)
	}
	return ata.String(), nil
}

// CreateATAIdempotent returns the instruction that creates an owner's token account only if it is missing.
func CreateATAIdempotent(payer, owner, mint, tokenProgram sol.PublicKey) (sol.Instruction, error) {
	ata, _, err := sol.FindAssociatedTokenAddressWithProgram(owner, mint, tokenProgram)
	if err != nil {
		return nil, fmt.Errorf("solana: find token account: %w", err)
	}
	return sol.NewInstruction(sol.SPLAssociatedTokenAccountProgramID, sol.AccountMetaSlice{
		sol.Meta(payer).WRITE().SIGNER(),
		sol.Meta(ata).WRITE(),
		sol.Meta(owner),
		sol.Meta(mint),
		sol.Meta(sol.SystemProgramID),
		sol.Meta(tokenProgram),
	}, []byte{createIdempotent}), nil
}

// TransferInstructions returns the two instructions that move tokens from one owner's token account to another's.
func TransferInstructions(t Transfer) ([]sol.Instruction, error) {
	if t.Amount == 0 {
		return nil, fmt.Errorf("%w: amount must be above zero", ErrInvalidTransfer)
	}
	program := t.TokenProgram
	if program == "" {
		program = sol.TokenProgramID.String()
	}
	keys, err := parseKeys(t.FeePayer, t.FromOwner, t.ToOwner, t.Mint, program)
	if err != nil {
		return nil, err
	}
	payer, from, to, mint, tokenProgram := keys[0], keys[1], keys[2], keys[3], keys[4]
	if from.Equals(to) {
		return nil, fmt.Errorf("%w: sender and receiver are the same", ErrInvalidTransfer)
	}
	src, _, err := sol.FindAssociatedTokenAddressWithProgram(from, mint, tokenProgram)
	if err != nil {
		return nil, fmt.Errorf("solana: find token account: %w", err)
	}
	dst, _, err := sol.FindAssociatedTokenAddressWithProgram(to, mint, tokenProgram)
	if err != nil {
		return nil, fmt.Errorf("solana: find token account: %w", err)
	}
	create, err := CreateATAIdempotent(payer, to, mint, tokenProgram)
	if err != nil {
		return nil, err
	}
	checked := token.NewTransferCheckedInstruction(t.Amount, t.Decimals, src, mint, dst, from, nil).Build()
	move := sol.NewInstruction(tokenProgram, checked.Accounts(), mustData(checked))
	return []sol.Instruction{create, move}, nil
}

// BuildTransfer returns the unsigned transaction for a transfer, using the given recent block hash.
func BuildTransfer(t Transfer, blockhash string) (*sol.Transaction, error) {
	ixs, err := TransferInstructions(t)
	if err != nil {
		return nil, err
	}
	return BuildTransaction(t.FeePayer, ixs, blockhash)
}

// BuildTransaction wraps instructions into an unsigned transaction with a fee payer and a recent block hash.
func BuildTransaction(feePayer string, ixs []sol.Instruction, blockhash string) (*sol.Transaction, error) {
	payer, err := parseKey(feePayer)
	if err != nil {
		return nil, err
	}
	hash, err := sol.HashFromBase58(blockhash)
	if err != nil {
		return nil, fmt.Errorf("%w: block hash %q: %w", ErrInvalidTransfer, blockhash, err)
	}
	tx, err := sol.NewTransaction(ixs, hash, sol.TransactionPayer(payer))
	if err != nil {
		return nil, fmt.Errorf("solana: build transaction: %w", err)
	}
	return tx, nil
}

// mustData returns an instruction's data, which the token program builders never fail to produce for valid input.
func mustData(ix sol.Instruction) []byte {
	data, err := ix.Data()
	if err != nil {
		panic(fmt.Sprintf("solana: encode token instruction: %v", err))
	}
	return data
}

// parseKey reads a Solana address from text.
func parseKey(s string) (sol.PublicKey, error) {
	key, err := sol.PublicKeyFromBase58(s)
	if err != nil {
		return sol.PublicKey{}, fmt.Errorf("%w: address %q: %w", ErrInvalidTransfer, s, err)
	}
	return key, nil
}

// parseKeys reads several Solana addresses from text, stopping at the first bad one.
func parseKeys(ss ...string) ([]sol.PublicKey, error) {
	keys := make([]sol.PublicKey, len(ss))
	for i, s := range ss {
		key, err := parseKey(s)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	return keys, nil
}
