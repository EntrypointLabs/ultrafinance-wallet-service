// Builds the Solana instructions of a CCTP v2 transfer for Circle's
// TokenMessengerMinterV2 and MessageTransmitterV2 programs: burn with a fresh
// event account, receive with the fee recipient read from chain, and reclaim the
// event account's rent. Accounts follow the programs' Anchor sources.

package cctp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	sol "github.com/gagliardetto/solana-go"
)

// SolanaBurn is a deposit_for_burn on Solana; MessageSentEventData must be a fresh keypair that also signs.
type SolanaBurn struct {
	Owner                sol.PublicKey
	EventRentPayer       sol.PublicKey
	BurnTokenAccount     sol.PublicKey
	MessageSentEventData sol.PublicKey
	Amount               uint64
	DestinationDomain    Domain
	MintRecipient        [32]byte
	DestinationCaller    [32]byte
	MaxFee               uint64
	Finality             Finality
	HookData             []byte
}

// SolanaReceive mints an attested message on Solana into RecipientTokenAccount.
type SolanaReceive struct {
	Payer                    sol.PublicKey
	Caller                   sol.PublicKey
	Message                  []byte
	Attestation              []byte
	RecipientTokenAccount    sol.PublicKey
	FeeRecipientTokenAccount sol.PublicKey
}

// AccountReader returns an account's raw data, or nil when it does not exist; pkg/solana's Client implements it.
type AccountReader interface {
	AccountData(ctx context.Context, address string) ([]byte, error)
}

// SolanaBurnPlan is a ready burn instruction and the one-off event account keypair that must also sign the transaction.
type SolanaBurnPlan struct {
	Instruction  sol.Instruction
	EventAccount sol.PrivateKey
}

// SolanaReclaim gets back the rent of a burn's event account once Circle's five day window has passed.
type SolanaReclaim struct {
	Payee              sol.PublicKey
	EventAccount       sol.PublicKey
	Attestation        []byte
	DestinationMessage []byte
}

// feeRecipientOffset is where fee_recipient sits in the TokenMessenger account: discriminator, three keys, a u32 and a u8.
const feeRecipientOffset = 8 + 32*3 + 4 + 1

// ErrNoTokenMessenger means the TokenMessenger account could not be read or is not the expected account.
var ErrNoTokenMessenger = errors.New("cctp: token messenger account missing or malformed")

// solanaInstruction is a ready instruction that satisfies sol.Instruction.
type solanaInstruction struct {
	programID sol.PublicKey
	accounts  sol.AccountMetaSlice
	data      []byte
}

// ProgramID returns the program the instruction calls.
func (i *solanaInstruction) ProgramID() sol.PublicKey { return i.programID }

// Accounts returns the instruction's accounts in order.
func (i *solanaInstruction) Accounts() []*sol.AccountMeta { return i.accounts }

// Data returns the instruction's encoded data.
func (i *solanaInstruction) Data() ([]byte, error) { return i.data, nil }

// anchorDiscriminator returns the 8 byte Anchor prefix for a global instruction name.
func anchorDiscriminator(name string) []byte {
	sum := sha256.Sum256([]byte("global:" + name))
	return sum[:8]
}

// anchorAccountDiscriminator returns the 8 byte Anchor prefix of an account type's data.
func anchorAccountDiscriminator(name string) []byte {
	sum := sha256.Sum256([]byte("account:" + name))
	return sum[:8]
}

// mustPDA derives a program address and panics only if no bump exists, which cannot happen for these seeds.
func mustPDA(program sol.PublicKey, seeds ...[]byte) sol.PublicKey {
	pda, _, err := sol.FindProgramAddress(seeds, program)
	if err != nil {
		panic(err)
	}
	return pda
}

// domainSeed is the decimal string form of a domain, which the programs use as a seed.
func domainSeed(d Domain) []byte {
	return []byte(strconv.FormatUint(uint64(d), 10))
}

// borshBytes appends a Borsh Vec<u8>: a little-endian u32 length and the bytes.
func borshBytes(dst, b []byte) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(b)))
	return append(dst, b...)
}

// SolanaDepositForBurn returns the deposit_for_burn instruction, or deposit_for_burn_with_hook when HookData is set.
func SolanaDepositForBurn(addrs Addresses, b SolanaBurn) (sol.Instruction, error) {
	if b.Amount == 0 {
		return nil, ErrNonPositiveAmount
	}
	if b.MaxFee >= b.Amount {
		return nil, ErrFeeNotBelowAmount
	}
	tmm, mt, mint := addrs.SolanaTokenMessenger, addrs.SolanaMessageTransmitter, addrs.SolanaUSDC
	name := SolanaIxDepositForBurn
	if len(b.HookData) > 0 {
		name = SolanaIxDepositForBurnWithHook
	}
	data := anchorDiscriminator(name)
	data = binary.LittleEndian.AppendUint64(data, b.Amount)
	data = binary.LittleEndian.AppendUint32(data, uint32(b.DestinationDomain))
	data = append(data, b.MintRecipient[:]...)
	data = append(data, b.DestinationCaller[:]...)
	data = binary.LittleEndian.AppendUint64(data, b.MaxFee)
	data = binary.LittleEndian.AppendUint32(data, uint32(b.Finality))
	if len(b.HookData) > 0 {
		data = borshBytes(data, b.HookData)
	}
	accounts := sol.AccountMetaSlice{
		sol.Meta(b.Owner).SIGNER(),
		sol.Meta(b.EventRentPayer).SIGNER().WRITE(),
		sol.Meta(mustPDA(tmm, []byte("sender_authority"))),
		sol.Meta(b.BurnTokenAccount).WRITE(),
		sol.Meta(mustPDA(tmm, []byte("denylist_account"), b.Owner.Bytes())),
		sol.Meta(mustPDA(mt, []byte("message_transmitter"))).WRITE(),
		sol.Meta(mustPDA(tmm, []byte("token_messenger"))),
		sol.Meta(mustPDA(tmm, []byte("remote_token_messenger"), domainSeed(b.DestinationDomain))),
		sol.Meta(mustPDA(tmm, []byte("token_minter"))),
		sol.Meta(mustPDA(tmm, []byte("local_token"), mint.Bytes())).WRITE(),
		sol.Meta(mint).WRITE(),
		sol.Meta(b.MessageSentEventData).SIGNER().WRITE(),
		sol.Meta(mt),
		sol.Meta(tmm),
		sol.Meta(sol.TokenProgramID),
		sol.Meta(sol.SystemProgramID),
		sol.Meta(mustPDA(tmm, []byte("__event_authority"))),
		sol.Meta(tmm),
	}
	return &solanaInstruction{programID: tmm, accounts: accounts, data: data}, nil
}

// PrepareSolanaBurn makes a fresh event account keypair and returns the burn instruction that uses it; store the
// event account's public key with the leg so its rent can be reclaimed later.
func PrepareSolanaBurn(addrs Addresses, b SolanaBurn) (SolanaBurnPlan, error) {
	event, err := sol.NewRandomPrivateKey()
	if err != nil {
		return SolanaBurnPlan{}, fmt.Errorf("cctp: event account key: %w", err)
	}
	b.MessageSentEventData = event.PublicKey()
	ix, err := SolanaDepositForBurn(addrs, b)
	if err != nil {
		return SolanaBurnPlan{}, err
	}
	return SolanaBurnPlan{Instruction: ix, EventAccount: event}, nil
}

// SolanaFeeRecipientTokenAccount reads the TokenMessenger account and returns the USDC account that receives Circle's fee.
func SolanaFeeRecipientTokenAccount(ctx context.Context, rd AccountReader, addrs Addresses) (sol.PublicKey, error) {
	key := mustPDA(addrs.SolanaTokenMessenger, []byte("token_messenger"))
	data, err := rd.AccountData(ctx, key.String())
	if err != nil {
		return sol.PublicKey{}, err
	}
	if len(data) < feeRecipientOffset+32 || !bytes.Equal(data[:8], anchorAccountDiscriminator("TokenMessenger")) {
		return sol.PublicKey{}, ErrNoTokenMessenger
	}
	owner := sol.PublicKeyFromBytes(data[feeRecipientOffset : feeRecipientOffset+32])
	ata, _, err := sol.FindAssociatedTokenAddress(owner, addrs.SolanaUSDC)
	if err != nil {
		return sol.PublicKey{}, err
	}
	return ata, nil
}

// SolanaReclaimEventAccount returns the reclaim_event_account instruction, which closes a burn's event account to the payee.
func SolanaReclaimEventAccount(addrs Addresses, r SolanaReclaim) (sol.Instruction, error) {
	if len(r.Attestation) == 0 || len(r.DestinationMessage) == 0 {
		return nil, errors.New("cctp: attestation and destination message are required")
	}
	mt := addrs.SolanaMessageTransmitter
	data := anchorDiscriminator(SolanaIxReclaimEventAccount)
	data = borshBytes(data, r.Attestation)
	data = borshBytes(data, r.DestinationMessage)
	accounts := sol.AccountMetaSlice{
		sol.Meta(r.Payee).SIGNER().WRITE(),
		sol.Meta(mustPDA(mt, []byte("message_transmitter"))).WRITE(),
		sol.Meta(r.EventAccount).WRITE(),
	}
	return &solanaInstruction{programID: mt, accounts: accounts, data: data}, nil
}

// SolanaReceiveMessage returns the receive_message instruction with the accounts TokenMessengerMinterV2 needs to mint.
func SolanaReceiveMessage(addrs Addresses, r SolanaReceive) (sol.Instruction, error) {
	m, err := DecodeMessage(r.Message)
	if err != nil {
		return nil, err
	}
	if len(r.Attestation) == 0 {
		return nil, errors.New("cctp: attestation is required")
	}
	if r.FeeRecipientTokenAccount.IsZero() {
		return nil, errors.New("cctp: fee recipient token account is required; read it with SolanaFeeRecipientTokenAccount")
	}
	tmm, mt, mint := addrs.SolanaTokenMessenger, addrs.SolanaMessageTransmitter, addrs.SolanaUSDC
	data := anchorDiscriminator(SolanaIxReceiveMessage)
	data = borshBytes(data, r.Message)
	data = borshBytes(data, r.Attestation)
	accounts := sol.AccountMetaSlice{
		sol.Meta(r.Payer).SIGNER().WRITE(),
		sol.Meta(r.Caller).SIGNER(),
		sol.Meta(mustPDA(mt, []byte("message_transmitter_authority"), tmm.Bytes())),
		sol.Meta(mustPDA(mt, []byte("message_transmitter"))),
		sol.Meta(mustPDA(mt, []byte("used_nonce"), m.Nonce[:])).WRITE(),
		sol.Meta(tmm),
		sol.Meta(sol.SystemProgramID),
		sol.Meta(mustPDA(mt, []byte("__event_authority"))),
		sol.Meta(mt),
		sol.Meta(mustPDA(tmm, []byte("token_messenger"))),
		sol.Meta(mustPDA(tmm, []byte("remote_token_messenger"), domainSeed(m.SourceDomain))),
		sol.Meta(mustPDA(tmm, []byte("token_minter"))).WRITE(),
		sol.Meta(mustPDA(tmm, []byte("local_token"), mint.Bytes())).WRITE(),
		sol.Meta(mustPDA(tmm, []byte("token_pair"), domainSeed(m.SourceDomain), m.BurnToken[:])),
		sol.Meta(r.FeeRecipientTokenAccount).WRITE(),
		sol.Meta(r.RecipientTokenAccount).WRITE(),
		sol.Meta(mustPDA(tmm, []byte("custody"), mint.Bytes())).WRITE(),
		sol.Meta(sol.TokenProgramID),
		sol.Meta(mustPDA(tmm, []byte("__event_authority"))),
		sol.Meta(tmm),
	}
	return &solanaInstruction{programID: mt, accounts: accounts, data: data}, nil
}

// SolanaAddressToBytes32 returns a Solana account as the 32 bytes CCTP carries as mintRecipient.
func SolanaAddressToBytes32(pk sol.PublicKey) [32]byte {
	var out [32]byte
	copy(out[:], pk.Bytes())
	return out
}
