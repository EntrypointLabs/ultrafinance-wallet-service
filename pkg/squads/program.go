// Squads v4 program id, member permissions, spending limit periods and the addresses derived from the multisig.
// Seeds match the official SDK: "multisig" then the account's own parts, with indexes as little-endian bytes.
// DeriveCreateKey and SpendingLimitKey make the keys that fix the multisig and spending limit addresses.

package squads

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	sol "github.com/gagliardetto/solana-go"
)

// ProgramID is the Squads v4 multisig program, the same on mainnet and devnet.
var ProgramID = sol.MustPublicKeyFromBase58("SQDS4ep65T869zMMBKyuUq6aD6EgTu8psMjkvj52pCf")

// These are the member permission bits: create proposals, vote on them, and execute them.
const (
	PermInitiate uint8 = 1 << 0
	PermVote     uint8 = 1 << 1
	PermExecute  uint8 = 1 << 2
	PermAll            = PermInitiate | PermVote | PermExecute
)

// Period is how often a spending limit resets.
type Period uint8

// These are the spending limit periods, in the order the program numbers them.
const (
	PeriodOneTime Period = iota
	PeriodDay
	PeriodWeek
	PeriodMonth
)

// Seconds returns how long a period lasts as the program counts it, or 0 for a one-time limit that never resets.
func (p Period) Seconds() int64 {
	switch p {
	case PeriodDay:
		return 86400
	case PeriodWeek:
		return 7 * 86400
	case PeriodMonth:
		return 30 * 86400
	}
	return 0
}

var (
	ErrShortSecret = errors.New("squads: create key secret must be at least 32 bytes")
	ErrEmptySalt   = errors.New("squads: deploy salt is empty")
)

// These are the seed words the program derives its addresses from.
var (
	seedPrefix        = []byte("multisig")
	seedProgramConfig = []byte("program_config")
	seedVault         = []byte("vault")
	seedTransaction   = []byte("transaction")
	seedProposal      = []byte("proposal")
	seedSpendingLimit = []byte("spending_limit")
)

// ProgramConfigPDA returns the program's global config account, which names the treasury that takes creation fees.
func ProgramConfigPDA() sol.PublicKey {
	return mustPDA(seedPrefix, seedProgramConfig)
}

// MultisigPDA returns the multisig account fixed by a create key.
func MultisigPDA(createKey sol.PublicKey) sol.PublicKey {
	return mustPDA(seedPrefix, seedPrefix, createKey.Bytes())
}

// VaultPDA returns the vault that holds the multisig's money; index 0 is the default vault.
func VaultPDA(multisig sol.PublicKey, index uint8) sol.PublicKey {
	return mustPDA(seedPrefix, multisig.Bytes(), seedVault, []byte{index})
}

// TransactionPDA returns the account that stores the multisig's transaction with the given index.
func TransactionPDA(multisig sol.PublicKey, index uint64) sol.PublicKey {
	return mustPDA(seedPrefix, multisig.Bytes(), seedTransaction, u64LE(index))
}

// ProposalPDA returns the proposal account that collects votes for the transaction with the given index.
func ProposalPDA(multisig sol.PublicKey, index uint64) sol.PublicKey {
	return mustPDA(seedPrefix, multisig.Bytes(), seedTransaction, u64LE(index), seedProposal)
}

// SpendingLimitPDA returns the spending limit account fixed by its create key.
func SpendingLimitPDA(multisig, createKey sol.PublicKey) sol.PublicKey {
	return mustPDA(seedPrefix, multisig.Bytes(), seedSpendingLimit, createKey.Bytes())
}

// DeriveCreateKey makes the signing key that fixes a reserve's multisig address from a server secret and its deploy salt.
func DeriveCreateKey(secret []byte, deploySalt string) (sol.PrivateKey, error) {
	if len(secret) < 32 {
		return nil, ErrShortSecret
	}
	if deploySalt == "" {
		return nil, ErrEmptySalt
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("ultrafinance/squads/create-key/v1:" + deploySalt))
	return sol.PrivateKey(ed25519.NewKeyFromSeed(mac.Sum(nil))), nil
}

// SpendingLimitKey makes the stable, non-signing key that fixes a spending limit's address from our record's id.
func SpendingLimitKey(multisig sol.PublicKey, limitID string) sol.PublicKey {
	sum := sha256.Sum256([]byte("ultrafinance/squads/spending-limit/v1:" + multisig.String() + ":" + limitID))
	return sol.PrivateKey(ed25519.NewKeyFromSeed(sum[:])).PublicKey()
}

// mustPDA finds a program address for the seeds, which cannot fail for seeds this short.
func mustPDA(seeds ...[]byte) sol.PublicKey {
	key, _, err := sol.FindProgramAddress(seeds, ProgramID)
	if err != nil {
		panic(fmt.Sprintf("squads: find program address: %v", err))
	}
	return key
}

// u64LE encodes a number as 8 little-endian bytes.
func u64LE(n uint64) []byte {
	return binary.LittleEndian.AppendUint64(nil, n)
}
