// Reads the Squads accounts the wallet service checks: the multisig, its spending limits, proposals, vault transactions,
// what kind of transaction holds an index, and the program config.
// Each decoder checks the 8-byte Anchor account prefix before reading the Borsh fields in IDL order.
// Matches compares a multisig found at a derived address with what we meant to create, for safe deploy retries.

package squads

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	sol "github.com/gagliardetto/solana-go"
)

var (
	ErrWrongAccount = errors.New("squads: account is not of the expected type")
	ErrNoAccount    = errors.New("squads: account does not exist")
)

// AccountReader returns an account's raw data, or nil if it does not exist; pkg/solana's Client implements it.
type AccountReader interface {
	AccountData(ctx context.Context, address string) ([]byte, error)
}

// Multisig is the multisig account's state.
type Multisig struct {
	CreateKey             sol.PublicKey
	ConfigAuthority       sol.PublicKey
	Threshold             uint16
	TimeLock              uint32
	TransactionIndex      uint64
	StaleTransactionIndex uint64
	RentCollector         *sol.PublicKey
	Members               []Member
}

// SpendingLimitState is a spending limit account's state.
type SpendingLimitState struct {
	Multisig        sol.PublicKey
	CreateKey       sol.PublicKey
	VaultIndex      uint8
	Mint            sol.PublicKey
	Amount          uint64
	Period          Period
	RemainingAmount uint64
	LastReset       int64
	Members         []sol.PublicKey
	Destinations    []sol.PublicKey
}

// ProposalStatus is where a proposal is in its life.
type ProposalStatus uint8

// These are the proposal statuses, in the order the program numbers them.
const (
	ProposalDraft ProposalStatus = iota
	ProposalActive
	ProposalRejected
	ProposalApproved
	ProposalExecuting
	ProposalExecuted
	ProposalCancelled
)

// Proposal is a proposal account's state.
type Proposal struct {
	Multisig         sol.PublicKey
	TransactionIndex uint64
	Status           ProposalStatus
	Approved         []sol.PublicKey
	Rejected         []sol.PublicKey
	Cancelled        []sol.PublicKey
}

// DecodeMultisig reads a multisig account's data.
func DecodeMultisig(data []byte) (Multisig, error) {
	r, err := open(data, "account:Multisig")
	if err != nil {
		return Multisig{}, err
	}
	m := Multisig{
		CreateKey:             r.key(),
		ConfigAuthority:       r.key(),
		Threshold:             r.u16(),
		TimeLock:              r.u32(),
		TransactionIndex:      r.u64(),
		StaleTransactionIndex: r.u64(),
		RentCollector:         r.optKey(),
	}
	r.u8()
	n := r.u32()
	for i := uint32(0); i < n && r.err == nil; i++ {
		m.Members = append(m.Members, Member{Key: r.key(), Permissions: r.u8()})
	}
	return m, r.err
}

// DecodeSpendingLimit reads a spending limit account's data.
func DecodeSpendingLimit(data []byte) (SpendingLimitState, error) {
	r, err := open(data, "account:SpendingLimit")
	if err != nil {
		return SpendingLimitState{}, err
	}
	s := SpendingLimitState{
		Multisig:        r.key(),
		CreateKey:       r.key(),
		VaultIndex:      r.u8(),
		Mint:            r.key(),
		Amount:          r.u64(),
		Period:          Period(r.u8()),
		RemainingAmount: r.u64(),
		LastReset:       int64(r.u64()),
	}
	r.u8()
	s.Members = readKeys(r)
	s.Destinations = readKeys(r)
	return s, r.err
}

// DecodeProposal reads a proposal account's data.
func DecodeProposal(data []byte) (Proposal, error) {
	r, err := open(data, "account:Proposal")
	if err != nil {
		return Proposal{}, err
	}
	p := Proposal{Multisig: r.key(), TransactionIndex: r.u64(), Status: ProposalStatus(r.u8())}
	if p.Status != ProposalExecuting {
		r.u64()
	}
	r.u8()
	p.Approved = readKeys(r)
	p.Rejected = readKeys(r)
	p.Cancelled = readKeys(r)
	return p, r.err
}

// VaultTransaction is a vault transaction account's state, with its message re-encoded in the compact form CompileVaultMessage returns.
type VaultTransaction struct {
	Multisig   sol.PublicKey
	Creator    sol.PublicKey
	Index      uint64
	VaultIndex uint8
	Message    []byte
}

// DecodeVaultTransaction reads a vault transaction account's data.
func DecodeVaultTransaction(data []byte) (VaultTransaction, error) {
	r, err := open(data, "account:VaultTransaction")
	if err != nil {
		return VaultTransaction{}, err
	}
	v := VaultTransaction{Multisig: r.key(), Creator: r.key(), Index: r.u64()}
	r.u8()
	v.VaultIndex = r.u8()
	r.u8()
	r.take(int(r.u32()))
	w := &writer{}
	w.u8(r.u8())
	w.u8(r.u8())
	w.u8(r.u8())
	keys := readKeys(r)
	w.u8(uint8(len(keys)))
	for _, k := range keys {
		w.key(k)
	}
	n := r.u32()
	w.u8(uint8(n))
	for i := uint32(0); i < n && r.err == nil; i++ {
		w.u8(r.u8())
		accounts := r.take(int(r.u32()))
		w.u8(uint8(len(accounts)))
		w.buf = append(w.buf, accounts...)
		ixData := r.take(int(r.u32()))
		w.u16(uint16(len(ixData)))
		w.buf = append(w.buf, ixData...)
	}
	lookups := r.u32()
	w.u8(uint8(lookups))
	for i := uint32(0); i < lookups && r.err == nil; i++ {
		w.key(r.key())
		writable := r.take(int(r.u32()))
		w.u8(uint8(len(writable)))
		w.buf = append(w.buf, writable...)
		readonly := r.take(int(r.u32()))
		w.u8(uint8(len(readonly)))
		w.buf = append(w.buf, readonly...)
	}
	v.Message = w.buf
	return v, r.err
}

// FetchVaultTransaction reads and decodes the vault transaction at an index, returning ErrNoAccount if it has not been created.
func FetchVaultTransaction(ctx context.Context, rd AccountReader, multisig sol.PublicKey, index uint64) (VaultTransaction, error) {
	data, err := fetch(ctx, rd, TransactionPDA(multisig, index))
	if err != nil {
		return VaultTransaction{}, err
	}
	return DecodeVaultTransaction(data)
}

// TransactionKind is what sits at a multisig's transaction index.
type TransactionKind uint8

// These are the kinds FetchTransactionKind tells apart.
const (
	TransactionNone TransactionKind = iota
	TransactionVault
	TransactionConfig
	TransactionOther
)

// FetchTransactionKind reads the account at a transaction index and says whether it is missing, a vault transaction, a config transaction or something else.
func FetchTransactionKind(ctx context.Context, rd AccountReader, multisig sol.PublicKey, index uint64) (TransactionKind, error) {
	data, err := rd.AccountData(ctx, TransactionPDA(multisig, index).String())
	switch {
	case err != nil:
		return TransactionNone, err
	case data == nil:
		return TransactionNone, nil
	case len(data) >= 8 && bytes.Equal(data[:8], discriminator("account:VaultTransaction")):
		return TransactionVault, nil
	case len(data) >= 8 && bytes.Equal(data[:8], discriminator("account:ConfigTransaction")):
		return TransactionConfig, nil
	}
	return TransactionOther, nil
}

// DecodeProgramConfigTreasury reads the treasury address that receives multisig creation fees from the program config.
func DecodeProgramConfigTreasury(data []byte) (sol.PublicKey, error) {
	r, err := open(data, "account:ProgramConfig")
	if err != nil {
		return sol.PublicKey{}, err
	}
	r.key()
	r.u64()
	treasury := r.key()
	return treasury, r.err
}

// FetchMultisig reads and decodes a multisig account, returning ErrNoAccount if it has not been created.
func FetchMultisig(ctx context.Context, rd AccountReader, multisig sol.PublicKey) (Multisig, error) {
	data, err := fetch(ctx, rd, multisig)
	if err != nil {
		return Multisig{}, err
	}
	return DecodeMultisig(data)
}

// FetchSpendingLimit reads and decodes a spending limit account, returning ErrNoAccount if it does not exist.
func FetchSpendingLimit(ctx context.Context, rd AccountReader, spendingLimit sol.PublicKey) (SpendingLimitState, error) {
	data, err := fetch(ctx, rd, spendingLimit)
	if err != nil {
		return SpendingLimitState{}, err
	}
	return DecodeSpendingLimit(data)
}

// FetchProposal reads and decodes a proposal account, returning ErrNoAccount if it does not exist.
func FetchProposal(ctx context.Context, rd AccountReader, multisig sol.PublicKey, index uint64) (Proposal, error) {
	data, err := fetch(ctx, rd, ProposalPDA(multisig, index))
	if err != nil {
		return Proposal{}, err
	}
	return DecodeProposal(data)
}

// FetchTreasury reads the program config and returns the treasury multisig_create_v2 must be given.
func FetchTreasury(ctx context.Context, rd AccountReader) (sol.PublicKey, error) {
	data, err := fetch(ctx, rd, ProgramConfigPDA())
	if err != nil {
		return sol.PublicKey{}, err
	}
	return DecodeProgramConfigTreasury(data)
}

// Matches reports whether a multisig on chain has exactly the threshold, time lock and members we asked for, with no config authority.
func (m Multisig) Matches(threshold uint16, timeLock uint32, members []Member) bool {
	if m.Threshold != threshold || m.TimeLock != timeLock || !m.ConfigAuthority.IsZero() || len(m.Members) != len(members) {
		return false
	}
	want := slices.Clone(members)
	got := slices.Clone(m.Members)
	byKey := func(a, b Member) int { return bytes.Compare(a.Key[:], b.Key[:]) }
	slices.SortFunc(want, byKey)
	slices.SortFunc(got, byKey)
	return slices.Equal(want, got)
}

// Matches reports whether a spending limit on chain is the one we recorded: same mint, amount, period, members and destinations.
func (s SpendingLimitState) Matches(l SpendingLimit) bool {
	sameSet := func(a, b []sol.PublicKey) bool {
		a, b = slices.Clone(a), slices.Clone(b)
		cmp := func(x, y sol.PublicKey) int { return bytes.Compare(x[:], y[:]) }
		slices.SortFunc(a, cmp)
		slices.SortFunc(b, cmp)
		return slices.Equal(a, b)
	}
	return s.CreateKey == l.CreateKey && s.VaultIndex == l.VaultIndex && s.Mint == l.Mint && s.Amount == l.Amount &&
		s.Period == l.Period && sameSet(s.Members, l.Members) && sameSet(s.Destinations, l.Destinations)
}

// RemainingAt returns what the limit lets the till take at unix time now, counting the reset the program applies
// on the next use once more than a whole period has passed since the last reset.
func (s SpendingLimitState) RemainingAt(now int64) uint64 {
	if period := s.Period.Seconds(); period > 0 && now-s.LastReset > period {
		return s.Amount
	}
	return s.RemainingAmount
}

// open checks an account's Anchor prefix and returns a reader positioned after it.
func open(data []byte, name string) (*reader, error) {
	if len(data) < 8 {
		return nil, ErrShortData
	}
	if !bytes.Equal(data[:8], discriminator(name)) {
		return nil, fmt.Errorf("%w: want %s", ErrWrongAccount, name)
	}
	return &reader{buf: data[8:]}, nil
}

// readKeys reads a vec of public keys.
func readKeys(r *reader) []sol.PublicKey {
	n := r.u32()
	var out []sol.PublicKey
	for i := uint32(0); i < n && r.err == nil; i++ {
		out = append(out, r.key())
	}
	return out
}

// fetch reads one account's data and turns a missing account into ErrNoAccount.
func fetch(ctx context.Context, rd AccountReader, key sol.PublicKey) ([]byte, error) {
	data, err := rd.AccountData(ctx, key.String())
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, key)
	}
	return data, nil
}
