// Builders for the Squads v4 instructions the reserve needs, account order and arguments as in IDL 2.1.0.
// Optional accounts that are left out are passed as the program id itself, which is how Anchor 0.29 marks "none".
// Each builder returns a solana-go instruction ready to put into a transaction.

package squads

import (
	"bytes"
	"errors"
	"fmt"

	sol "github.com/gagliardetto/solana-go"
)

var ErrInvalidArgs = errors.New("squads: invalid arguments")

// Member is one multisig member and what they may do.
type Member struct {
	Key         sol.PublicKey
	Permissions uint8
}

// CreateMultisig holds what multisig_create_v2 needs.
type CreateMultisig struct {
	Treasury  sol.PublicKey
	CreateKey sol.PublicKey
	Creator   sol.PublicKey
	Threshold uint16
	Members   []Member
	TimeLock  uint32
	Memo      string
}

// SpendingLimit holds what an add-spending-limit config action needs.
type SpendingLimit struct {
	CreateKey    sol.PublicKey
	VaultIndex   uint8
	Mint         sol.PublicKey
	Amount       uint64
	Period       Period
	Members      []sol.PublicKey
	Destinations []sol.PublicKey
}

// UseSpendingLimit holds what spending_limit_use needs to move tokens from the vault to an allowed destination.
type UseSpendingLimit struct {
	Multisig      sol.PublicKey
	Member        sol.PublicKey
	SpendingLimit sol.PublicKey
	VaultIndex    uint8
	Mint          sol.PublicKey
	TokenProgram  sol.PublicKey
	Destination   sol.PublicKey
	Amount        uint64
	Decimals      uint8
	Memo          string
}

// NewMultisigCreateV2 builds the instruction that creates an autonomous multisig with no config authority or rent collector.
func NewMultisigCreateV2(a CreateMultisig) (sol.Instruction, error) {
	if err := checkMembers(a.Threshold, a.Members); err != nil {
		return nil, err
	}
	w := &writer{buf: discriminator("global:multisig_create_v2")}
	w.optKey(nil)
	w.u16(a.Threshold)
	w.u32(uint32(len(a.Members)))
	for _, m := range a.Members {
		w.key(m.Key)
		w.u8(m.Permissions)
	}
	w.u32(a.TimeLock)
	w.optKey(nil)
	w.optString(a.Memo)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(ProgramConfigPDA()),
		sol.Meta(a.Treasury).WRITE(),
		sol.Meta(MultisigPDA(a.CreateKey)).WRITE(),
		sol.Meta(a.CreateKey).SIGNER(),
		sol.Meta(a.Creator).WRITE().SIGNER(),
		sol.Meta(sol.SystemProgramID),
	}, w.buf), nil
}

// NewAddSpendingLimitTransaction builds the config transaction that proposes adding one spending limit.
func NewAddSpendingLimitTransaction(multisig sol.PublicKey, index uint64, creator, rentPayer sol.PublicKey, l SpendingLimit, memo string) (sol.Instruction, error) {
	if l.Amount == 0 || len(l.Members) == 0 {
		return nil, fmt.Errorf("%w: a spending limit needs an amount and at least one member", ErrInvalidArgs)
	}
	if len(l.Destinations) == 0 {
		return nil, fmt.Errorf("%w: a spending limit without destinations can pay anyone", ErrInvalidArgs)
	}
	w := &writer{buf: discriminator("global:config_transaction_create")}
	w.u32(1)
	w.u8(4)
	w.key(l.CreateKey)
	w.u8(l.VaultIndex)
	w.key(l.Mint)
	w.u64(l.Amount)
	w.u8(uint8(l.Period))
	w.keys(l.Members)
	w.keys(l.Destinations)
	return configTransaction(multisig, index, creator, rentPayer, w, memo), nil
}

// NewRemoveSpendingLimitTransaction builds the config transaction that proposes removing one spending limit.
func NewRemoveSpendingLimitTransaction(multisig sol.PublicKey, index uint64, creator, rentPayer, spendingLimit sol.PublicKey, memo string) sol.Instruction {
	w := &writer{buf: discriminator("global:config_transaction_create")}
	w.u32(1)
	w.u8(5)
	w.key(spendingLimit)
	return configTransaction(multisig, index, creator, rentPayer, w, memo)
}

// NewChangeMembersTransaction builds the config transaction that proposes adding and removing members in one go;
// the program checks the threshold still fits only after every action has run.
func NewChangeMembersTransaction(multisig sol.PublicKey, index uint64, creator, rentPayer sol.PublicKey, add []Member, remove []sol.PublicKey, memo string) (sol.Instruction, error) {
	if len(add)+len(remove) == 0 {
		return nil, fmt.Errorf("%w: a member change needs at least one member to add or remove", ErrInvalidArgs)
	}
	w := &writer{buf: discriminator("global:config_transaction_create")}
	w.u32(uint32(len(add) + len(remove)))
	for _, m := range add {
		w.u8(0)
		w.key(m.Key)
		w.u8(m.Permissions)
	}
	for _, k := range remove {
		w.u8(1)
		w.key(k)
	}
	return configTransaction(multisig, index, creator, rentPayer, w, memo), nil
}

// configTransaction finishes a config_transaction_create whose actions are already written, adding the memo and accounts.
func configTransaction(multisig sol.PublicKey, index uint64, creator, rentPayer sol.PublicKey, w *writer, memo string) sol.Instruction {
	w.optString(memo)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(multisig).WRITE(),
		sol.Meta(TransactionPDA(multisig, index)).WRITE(),
		sol.Meta(creator).SIGNER(),
		sol.Meta(rentPayer).WRITE().SIGNER(),
		sol.Meta(sol.SystemProgramID),
	}, w.buf)
}

// NewConfigTransactionExecute builds the instruction that runs an approved config transaction; pass the spending limits it adds or removes.
func NewConfigTransactionExecute(multisig sol.PublicKey, index uint64, member, rentPayer sol.PublicKey, spendingLimits ...sol.PublicKey) sol.Instruction {
	metas := sol.AccountMetaSlice{
		sol.Meta(multisig).WRITE(),
		sol.Meta(member).SIGNER(),
		sol.Meta(ProposalPDA(multisig, index)).WRITE(),
		sol.Meta(TransactionPDA(multisig, index)),
		sol.Meta(rentPayer).WRITE().SIGNER(),
		sol.Meta(sol.SystemProgramID),
	}
	for _, l := range spendingLimits {
		metas = append(metas, sol.Meta(l).WRITE())
	}
	return sol.NewInstruction(ProgramID, metas, discriminator("global:config_transaction_execute"))
}

// NewVaultTransactionCreate builds the instruction that stores a compiled vault message as the multisig's next transaction.
func NewVaultTransactionCreate(multisig sol.PublicKey, index uint64, vaultIndex uint8, creator, rentPayer sol.PublicKey, message []byte, memo string) sol.Instruction {
	w := &writer{buf: discriminator("global:vault_transaction_create")}
	w.u8(vaultIndex)
	w.u8(0)
	w.bytes(message)
	w.optString(memo)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(multisig).WRITE(),
		sol.Meta(TransactionPDA(multisig, index)).WRITE(),
		sol.Meta(creator).SIGNER(),
		sol.Meta(rentPayer).WRITE().SIGNER(),
		sol.Meta(sol.SystemProgramID),
	}, w.buf)
}

// NewProposalCreate builds the instruction that opens voting on a stored transaction.
func NewProposalCreate(multisig sol.PublicKey, index uint64, creator, rentPayer sol.PublicKey) sol.Instruction {
	w := &writer{buf: discriminator("global:proposal_create")}
	w.u64(index)
	w.boolean(false)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(multisig),
		sol.Meta(ProposalPDA(multisig, index)).WRITE(),
		sol.Meta(creator).SIGNER(),
		sol.Meta(rentPayer).WRITE().SIGNER(),
		sol.Meta(sol.SystemProgramID),
	}, w.buf)
}

// NewProposalApprove builds one member's approval vote on a proposal.
func NewProposalApprove(multisig sol.PublicKey, index uint64, member sol.PublicKey, memo string) sol.Instruction {
	return proposalVote("global:proposal_approve", multisig, index, member, memo)
}

// NewProposalReject builds one member's vote to reject a proposal that is still being voted on.
func NewProposalReject(multisig sol.PublicKey, index uint64, member sol.PublicKey, memo string) sol.Instruction {
	return proposalVote("global:proposal_reject", multisig, index, member, memo)
}

// NewProposalCancel builds one member's vote to cancel a proposal that was approved but not executed.
func NewProposalCancel(multisig sol.PublicKey, index uint64, member sol.PublicKey, memo string) sol.Instruction {
	return proposalVote("global:proposal_cancel", multisig, index, member, memo)
}

// proposalVote builds a vote instruction: the multisig, the voting member and the proposal, with an optional memo.
func proposalVote(name string, multisig sol.PublicKey, index uint64, member sol.PublicKey, memo string) sol.Instruction {
	w := &writer{buf: discriminator(name)}
	w.optString(memo)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(multisig),
		sol.Meta(member).WRITE().SIGNER(),
		sol.Meta(ProposalPDA(multisig, index)).WRITE(),
	}, w.buf)
}

// NewVaultTransactionExecute builds the instruction that runs an approved vault transaction with the accounts from CompileVaultMessage.
func NewVaultTransactionExecute(multisig sol.PublicKey, index uint64, member sol.PublicKey, accounts sol.AccountMetaSlice) sol.Instruction {
	metas := sol.AccountMetaSlice{
		sol.Meta(multisig),
		sol.Meta(ProposalPDA(multisig, index)).WRITE(),
		sol.Meta(TransactionPDA(multisig, index)),
		sol.Meta(member).SIGNER(),
	}
	return sol.NewInstruction(ProgramID, append(metas, accounts...), discriminator("global:vault_transaction_execute"))
}

// NewSpendingLimitUse builds the instruction a spending limit member signs to move tokens from the vault without a vote.
func NewSpendingLimitUse(a UseSpendingLimit) (sol.Instruction, error) {
	if a.Amount == 0 {
		return nil, fmt.Errorf("%w: amount must be above zero", ErrInvalidArgs)
	}
	program := a.TokenProgram
	if program.IsZero() {
		program = sol.TokenProgramID
	}
	vault := VaultPDA(a.Multisig, a.VaultIndex)
	vaultATA, _, err := sol.FindAssociatedTokenAddressWithProgram(vault, a.Mint, program)
	if err != nil {
		return nil, fmt.Errorf("squads: vault token account: %w", err)
	}
	destATA, _, err := sol.FindAssociatedTokenAddressWithProgram(a.Destination, a.Mint, program)
	if err != nil {
		return nil, fmt.Errorf("squads: destination token account: %w", err)
	}
	w := &writer{buf: discriminator("global:spending_limit_use")}
	w.u64(a.Amount)
	w.u8(a.Decimals)
	w.optString(a.Memo)
	return sol.NewInstruction(ProgramID, sol.AccountMetaSlice{
		sol.Meta(a.Multisig),
		sol.Meta(a.Member).SIGNER(),
		sol.Meta(a.SpendingLimit).WRITE(),
		sol.Meta(vault).WRITE(),
		sol.Meta(a.Destination).WRITE(),
		sol.Meta(sol.SystemProgramID),
		sol.Meta(a.Mint),
		sol.Meta(vaultATA).WRITE(),
		sol.Meta(destATA).WRITE(),
		sol.Meta(program),
	}, w.buf), nil
}

// checkMembers refuses what the program refuses: a bad threshold, a repeated member, or nobody to propose or execute.
func checkMembers(threshold uint16, members []Member) error {
	seen := map[sol.PublicKey]bool{}
	voters, proposers, executors := 0, 0, 0
	for _, m := range members {
		if seen[m.Key] {
			return fmt.Errorf("%w: member %s listed twice", ErrInvalidArgs, m.Key)
		}
		if m.Permissions == 0 || m.Permissions&^PermAll != 0 {
			return fmt.Errorf("%w: member %s has invalid permissions %d", ErrInvalidArgs, m.Key, m.Permissions)
		}
		seen[m.Key] = true
		if m.Permissions&PermVote != 0 {
			voters++
		}
		if m.Permissions&PermInitiate != 0 {
			proposers++
		}
		if m.Permissions&PermExecute != 0 {
			executors++
		}
	}
	if proposers == 0 || executors == 0 {
		return fmt.Errorf("%w: at least one member must be able to propose and one to execute", ErrInvalidArgs)
	}
	if threshold == 0 || int(threshold) > voters {
		return fmt.Errorf("%w: threshold %d with %d voting members", ErrInvalidArgs, threshold, voters)
	}
	return nil
}

// IsSpendingLimitUse reports whether instruction data is a spending_limit_use.
func IsSpendingLimitUse(data []byte) bool {
	return len(data) >= 8 && bytes.Equal(data[:8], discriminator("global:spending_limit_use"))
}
