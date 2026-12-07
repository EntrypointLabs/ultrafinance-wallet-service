// Tests for the Squads builders: discriminators pinned to the official SDK, argument layouts, address derivation,
// member checks, vault message compiling and account decoding, vault transactions included. Everything runs offline; the program config
// address and layout were also checked once against devnet by hand.

package squads

import (
	"context"
	"encoding/binary"
	"testing"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/stretchr/testify/require"
)

// fakeReader serves account data from a map, like an RPC node would.
type fakeReader map[string][]byte

// AccountData returns the stored data for an address, or nil if there is none.
func (f fakeReader) AccountData(_ context.Context, address string) ([]byte, error) {
	return f[address], nil
}

// newKey returns a fresh random public key.
func newKey(t *testing.T) sol.PublicKey {
	t.Helper()
	return sol.NewWallet().PublicKey()
}

// threeMembers returns three members with every permission.
func threeMembers(t *testing.T) []Member {
	return []Member{{newKey(t), PermAll}, {newKey(t), PermAll}, {newKey(t), PermAll}}
}

// instructionData returns the encoded data of an instruction.
func instructionData(t *testing.T, ix sol.Instruction) []byte {
	t.Helper()
	data, err := ix.Data()
	require.NoError(t, err)
	return data
}

// TestDiscriminatorsMatchSDK checks the instruction and account prefixes against the ones the TypeScript SDK ships.
func TestDiscriminatorsMatchSDK(t *testing.T) {
	cases := map[string][]byte{
		"global:multisig_create_v2":         {50, 221, 199, 93, 40, 245, 139, 233},
		"global:spending_limit_use":         {16, 57, 130, 127, 193, 20, 155, 134},
		"global:vault_transaction_create":   {48, 250, 78, 168, 208, 226, 218, 211},
		"global:config_transaction_execute": {114, 146, 244, 189, 252, 140, 36, 40},
		"account:Multisig":                  {224, 116, 121, 186, 68, 161, 79, 236},
		"account:ProgramConfig":             {196, 210, 90, 231, 144, 149, 140, 63},
		"account:SpendingLimit":             {10, 201, 27, 160, 218, 195, 222, 152},
	}
	for name, want := range cases {
		require.Equal(t, want, discriminator(name), name)
	}
}

// TestProgramConfigPDA checks the derived program config address against the account that exists on chain.
func TestProgramConfigPDA(t *testing.T) {
	require.Equal(t, "BSTq9w3kZwNwpBXJEvTZz2G9ZTNyKBvoSeXMvwb4cNZr", ProgramConfigPDA().String())
}

// TestDeriveCreateKeyIsStable checks a retry gets the same key, and another salt or secret gets a different one.
func TestDeriveCreateKeyIsStable(t *testing.T) {
	secret := make([]byte, 32)
	a, err := DeriveCreateKey(secret, "reserve-solana-1")
	require.NoError(t, err)
	b, err := DeriveCreateKey(secret, "reserve-solana-1")
	require.NoError(t, err)
	require.Equal(t, a.PublicKey(), b.PublicKey())
	require.Equal(t, MultisigPDA(a.PublicKey()), MultisigPDA(b.PublicKey()))
	c, err := DeriveCreateKey(secret, "reserve-solana-2")
	require.NoError(t, err)
	require.NotEqual(t, a.PublicKey(), c.PublicKey())
	other := make([]byte, 32)
	other[0] = 1
	d, err := DeriveCreateKey(other, "reserve-solana-1")
	require.NoError(t, err)
	require.NotEqual(t, a.PublicKey(), d.PublicKey())
	_, err = DeriveCreateKey(secret[:31], "x")
	require.ErrorIs(t, err, ErrShortSecret)
	_, err = DeriveCreateKey(secret, "")
	require.ErrorIs(t, err, ErrEmptySalt)
}

// TestSpendingLimitKeyIsStable checks a spending limit key depends only on the multisig and our record id.
func TestSpendingLimitKeyIsStable(t *testing.T) {
	m := newKey(t)
	require.Equal(t, SpendingLimitKey(m, "a"), SpendingLimitKey(m, "a"))
	require.NotEqual(t, SpendingLimitKey(m, "a"), SpendingLimitKey(m, "b"))
}

// TestMultisigCreateV2Layout checks the accounts and argument bytes of the create instruction.
func TestMultisigCreateV2Layout(t *testing.T) {
	members := threeMembers(t)
	createKey, creator, treasury := newKey(t), newKey(t), newKey(t)
	ix, err := NewMultisigCreateV2(CreateMultisig{Treasury: treasury, CreateKey: createKey, Creator: creator, Threshold: 2, Members: members})
	require.NoError(t, err)
	accs := ix.Accounts()
	require.Len(t, accs, 6)
	require.Equal(t, MultisigPDA(createKey), accs[2].PublicKey)
	require.True(t, accs[3].IsSigner)
	require.True(t, accs[4].IsSigner && accs[4].IsWritable)
	data := instructionData(t, ix)
	r := &reader{buf: data[8:]}
	require.Nil(t, r.optKey())
	require.Equal(t, uint16(2), r.u16())
	require.Equal(t, uint32(3), r.u32())
	for _, m := range members {
		require.Equal(t, m.Key, r.key())
		require.Equal(t, PermAll, r.u8())
	}
	require.Equal(t, uint32(0), r.u32())
	require.Nil(t, r.optKey())
	require.Equal(t, uint8(0), r.u8())
	require.NoError(t, r.err)
	require.Empty(t, r.buf)
}

// TestMemberChecks checks the creator refuses member lists the program would refuse.
func TestMemberChecks(t *testing.T) {
	m := threeMembers(t)
	base := CreateMultisig{Treasury: newKey(t), CreateKey: newKey(t), Creator: newKey(t)}
	cases := map[string]CreateMultisig{
		"zero threshold":     {Threshold: 0, Members: m},
		"threshold too high": {Threshold: 4, Members: m},
		"duplicate":          {Threshold: 2, Members: []Member{m[0], m[0], m[1]}},
		"no executor":        {Threshold: 2, Members: []Member{{m[0].Key, PermVote | PermInitiate}, {m[1].Key, PermVote}, {m[2].Key, PermVote}}},
		"bad permissions":    {Threshold: 1, Members: []Member{{m[0].Key, 8}}},
	}
	for name, c := range cases {
		c.Treasury, c.CreateKey, c.Creator = base.Treasury, base.CreateKey, base.Creator
		_, err := NewMultisigCreateV2(c)
		require.ErrorIs(t, err, ErrInvalidArgs, name)
	}
}

// TestAddSpendingLimitLayout checks the config action bytes and that an open-ended limit is refused.
func TestAddSpendingLimitLayout(t *testing.T) {
	multisig, creator, till, mint := newKey(t), newKey(t), newKey(t), newKey(t)
	l := SpendingLimit{CreateKey: SpendingLimitKey(multisig, "x"), Mint: mint, Amount: 5_000_000_000, Period: PeriodDay, Members: []sol.PublicKey{till}, Destinations: []sol.PublicKey{till}}
	ix, err := NewAddSpendingLimitTransaction(multisig, 7, creator, creator, l, "")
	require.NoError(t, err)
	require.Equal(t, TransactionPDA(multisig, 7), ix.Accounts()[1].PublicKey)
	r := &reader{buf: instructionData(t, ix)[8:]}
	require.Equal(t, uint32(1), r.u32())
	require.Equal(t, uint8(4), r.u8())
	require.Equal(t, l.CreateKey, r.key())
	require.Equal(t, uint8(0), r.u8())
	require.Equal(t, mint, r.key())
	require.Equal(t, uint64(5_000_000_000), r.u64())
	require.Equal(t, uint8(PeriodDay), r.u8())
	require.Equal(t, []sol.PublicKey{till}, readKeys(r))
	require.Equal(t, []sol.PublicKey{till}, readKeys(r))
	require.Equal(t, uint8(0), r.u8())
	require.NoError(t, r.err)
	require.Empty(t, r.buf)

	l.Destinations = nil
	_, err = NewAddSpendingLimitTransaction(multisig, 7, creator, creator, l, "")
	require.ErrorIs(t, err, ErrInvalidArgs)
}

// TestChangeMembersLayout checks a member swap writes the add action before the remove action, and an empty change is refused.
func TestChangeMembersLayout(t *testing.T) {
	multisig, creator, in, out := newKey(t), newKey(t), newKey(t), newKey(t)
	ix, err := NewChangeMembersTransaction(multisig, 9, creator, creator, []Member{{Key: in, Permissions: PermAll}}, []sol.PublicKey{out}, "")
	require.NoError(t, err)
	require.Equal(t, TransactionPDA(multisig, 9), ix.Accounts()[1].PublicKey)
	r := &reader{buf: instructionData(t, ix)[8:]}
	require.Equal(t, uint32(2), r.u32())
	require.Equal(t, uint8(0), r.u8())
	require.Equal(t, in, r.key())
	require.Equal(t, PermAll, r.u8())
	require.Equal(t, uint8(1), r.u8())
	require.Equal(t, out, r.key())
	require.Equal(t, uint8(0), r.u8())
	require.NoError(t, r.err)
	require.Empty(t, r.buf)

	_, err = NewChangeMembersTransaction(multisig, 9, creator, creator, nil, nil, "")
	require.ErrorIs(t, err, ErrInvalidArgs)
}

// TestConfigExecutePassesSpendingLimits checks the spending limit accounts are appended as writable.
func TestConfigExecutePassesSpendingLimits(t *testing.T) {
	multisig, member, limit := newKey(t), newKey(t), newKey(t)
	ix := NewConfigTransactionExecute(multisig, 3, member, member, limit)
	accs := ix.Accounts()
	require.Len(t, accs, 7)
	require.Equal(t, limit, accs[6].PublicKey)
	require.True(t, accs[6].IsWritable)
	require.Equal(t, ProposalPDA(multisig, 3), accs[2].PublicKey)
}

// TestSpendingLimitUseAccounts checks the vault, token accounts and argument bytes of a till pull.
func TestSpendingLimitUseAccounts(t *testing.T) {
	multisig, till, mint := newKey(t), newKey(t), newKey(t)
	limit := SpendingLimitPDA(multisig, SpendingLimitKey(multisig, "x"))
	ix, err := NewSpendingLimitUse(UseSpendingLimit{Multisig: multisig, Member: till, SpendingLimit: limit, Mint: mint, Destination: till, Amount: 1_000_000, Decimals: 6})
	require.NoError(t, err)
	accs := ix.Accounts()
	require.Len(t, accs, 10)
	vault := VaultPDA(multisig, 0)
	require.Equal(t, vault, accs[3].PublicKey)
	vaultATA, _, _ := sol.FindAssociatedTokenAddress(vault, mint)
	tillATA, _, _ := sol.FindAssociatedTokenAddress(till, mint)
	require.Equal(t, vaultATA, accs[7].PublicKey)
	require.Equal(t, tillATA, accs[8].PublicKey)
	require.Equal(t, sol.TokenProgramID, accs[9].PublicKey)
	data := instructionData(t, ix)
	require.Equal(t, uint64(1_000_000), binary.LittleEndian.Uint64(data[8:16]))
	require.Equal(t, byte(6), data[16])

	_, err = NewSpendingLimitUse(UseSpendingLimit{Multisig: multisig, Member: till, SpendingLimit: limit, Mint: mint, Destination: till})
	require.ErrorIs(t, err, ErrInvalidArgs)
}

// TestCompileVaultMessage checks key order, counts and the execute account list for a USDC transfer out of the vault.
func TestCompileVaultMessage(t *testing.T) {
	multisig, mint, dest := newKey(t), newKey(t), newKey(t)
	vault := VaultPDA(multisig, 0)
	src, _, _ := sol.FindAssociatedTokenAddress(vault, mint)
	dst, _, _ := sol.FindAssociatedTokenAddress(dest, mint)
	ix := token.NewTransferCheckedInstruction(10, 6, src, mint, dst, vault, nil).Build()
	msg, metas, err := CompileVaultMessage(vault, []sol.Instruction{ix})
	require.NoError(t, err)
	require.Equal(t, []byte{1, 1, 2, 5}, msg[:4])
	require.Equal(t, vault, sol.PublicKeyFromBytes(msg[4:36]))
	require.Len(t, metas, 5)
	require.Equal(t, vault, metas[0].PublicKey)
	require.False(t, metas[0].IsSigner)
	require.True(t, metas[0].IsWritable)
	require.Equal(t, sol.TokenProgramID, metas[4].PublicKey)
	require.False(t, metas[4].IsWritable)
	require.Equal(t, byte(0), msg[len(msg)-1])

	stranger := newKey(t)
	bad := sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{sol.Meta(stranger).SIGNER()}, []byte{1})
	_, _, err = CompileVaultMessage(vault, []sol.Instruction{bad})
	require.ErrorIs(t, err, ErrInvalidArgs)
}

// TestVaultTransactionExecuteAppendsAccounts checks the message accounts follow the fixed four.
func TestVaultTransactionExecuteAppendsAccounts(t *testing.T) {
	multisig, member := newKey(t), newKey(t)
	extra := sol.AccountMetaSlice{sol.Meta(newKey(t)).WRITE()}
	ix := NewVaultTransactionExecute(multisig, 9, member, extra)
	require.Len(t, ix.Accounts(), 5)
	require.Equal(t, TransactionPDA(multisig, 9), ix.Accounts()[2].PublicKey)
}

// encodeMultisig writes a multisig account the way the program stores it.
func encodeMultisig(m Multisig) []byte {
	w := &writer{buf: discriminator("account:Multisig")}
	w.key(m.CreateKey)
	w.key(m.ConfigAuthority)
	w.u16(m.Threshold)
	w.u32(m.TimeLock)
	w.u64(m.TransactionIndex)
	w.u64(m.StaleTransactionIndex)
	w.optKey(m.RentCollector)
	w.u8(255)
	w.u32(uint32(len(m.Members)))
	for _, mem := range m.Members {
		w.key(mem.Key)
		w.u8(mem.Permissions)
	}
	return w.buf
}

// TestFetchMultisigAndMatches checks decoding and that a retry recognises the multisig it meant to create.
func TestFetchMultisigAndMatches(t *testing.T) {
	members := threeMembers(t)
	want := Multisig{CreateKey: newKey(t), Threshold: 2, TransactionIndex: 4, Members: members}
	key := MultisigPDA(want.CreateKey)
	rd := fakeReader{key.String(): encodeMultisig(want)}
	got, err := FetchMultisig(context.Background(), rd, key)
	require.NoError(t, err)
	require.Equal(t, want, got)
	reversed := []Member{members[2], members[1], members[0]}
	require.True(t, got.Matches(2, 0, reversed))
	require.False(t, got.Matches(3, 0, members))
	require.False(t, got.Matches(2, 0, threeMembers(t)))

	_, err = FetchMultisig(context.Background(), rd, newKey(t))
	require.ErrorIs(t, err, ErrNoAccount)
	_, err = DecodeMultisig(discriminator("account:Proposal"))
	require.ErrorIs(t, err, ErrWrongAccount)
	_, err = DecodeMultisig(encodeMultisig(want)[:50])
	require.ErrorIs(t, err, ErrShortData)
}

// TestDecodeSpendingLimitAndProposal checks both decoders read every field in order.
func TestDecodeSpendingLimitAndProposal(t *testing.T) {
	multisig, till, mint, ck := newKey(t), newKey(t), newKey(t), newKey(t)
	w := &writer{buf: discriminator("account:SpendingLimit")}
	w.key(multisig)
	w.key(ck)
	w.u8(0)
	w.key(mint)
	w.u64(100)
	w.u8(uint8(PeriodDay))
	w.u64(40)
	w.u64(1700000000)
	w.u8(254)
	w.keys([]sol.PublicKey{till})
	w.keys([]sol.PublicKey{till})
	s, err := DecodeSpendingLimit(w.buf)
	require.NoError(t, err)
	require.Equal(t, uint64(40), s.RemainingAmount)
	require.Equal(t, uint64(40), s.RemainingAt(1700000000+86400))
	require.Equal(t, uint64(100), s.RemainingAt(1700000000+86401))
	s.Period = PeriodOneTime
	require.Equal(t, uint64(40), s.RemainingAt(1800000000))
	s.Period = PeriodDay
	require.True(t, s.Matches(SpendingLimit{CreateKey: ck, Mint: mint, Amount: 100, Period: PeriodDay, Members: []sol.PublicKey{till}, Destinations: []sol.PublicKey{till}}))
	require.False(t, s.Matches(SpendingLimit{CreateKey: ck, Mint: mint, Amount: 101, Period: PeriodDay, Members: []sol.PublicKey{till}, Destinations: []sol.PublicKey{till}}))

	approver := newKey(t)
	p := &writer{buf: discriminator("account:Proposal")}
	p.key(multisig)
	p.u64(5)
	p.u8(uint8(ProposalApproved))
	p.u64(1700000000)
	p.u8(253)
	p.keys([]sol.PublicKey{approver})
	p.keys(nil)
	p.keys(nil)
	prop, err := DecodeProposal(p.buf)
	require.NoError(t, err)
	require.Equal(t, ProposalApproved, prop.Status)
	require.Equal(t, []sol.PublicKey{approver}, prop.Approved)
}

// TestDecodeVaultTransaction stores a compiled message the way the program does and reads back the same compact bytes.
func TestDecodeVaultTransaction(t *testing.T) {
	multisig, mint, dest, creator := newKey(t), newKey(t), newKey(t), newKey(t)
	vault := VaultPDA(multisig, 0)
	src, _, _ := sol.FindAssociatedTokenAddress(vault, mint)
	dst, _, _ := sol.FindAssociatedTokenAddress(dest, mint)
	ix := token.NewTransferCheckedInstruction(10, 6, src, mint, dst, vault, nil).Build()
	msg, _, err := CompileVaultMessage(vault, []sol.Instruction{ix})
	require.NoError(t, err)
	data := instructionData(t, ix)
	at := 4 + 32*int(msg[3])
	accounts := msg[at+3 : at+3+int(msg[at+2])]

	w := &writer{buf: discriminator("account:VaultTransaction")}
	w.key(multisig)
	w.key(creator)
	w.u64(7)
	w.u8(255)
	w.u8(0)
	w.u8(254)
	w.bytes(nil)
	w.u8(msg[0])
	w.u8(msg[1])
	w.u8(msg[2])
	keys := make([]sol.PublicKey, msg[3])
	for i := range keys {
		keys[i] = sol.PublicKeyFromBytes(msg[4+32*i : 36+32*i])
	}
	w.keys(keys)
	w.u32(1)
	w.u8(msg[at+1])
	w.bytes(accounts)
	w.bytes(data)
	w.u32(0)
	reader := fakeReader{TransactionPDA(multisig, 7).String(): w.buf}

	got, err := FetchVaultTransaction(context.Background(), reader, multisig, 7)
	require.NoError(t, err)
	require.Equal(t, creator, got.Creator)
	require.Equal(t, uint64(7), got.Index)
	require.Equal(t, msg, got.Message)
	_, err = FetchVaultTransaction(context.Background(), reader, multisig, 8)
	require.ErrorIs(t, err, ErrNoAccount)
}

// TestFetchTransactionKind tells a missing index, a vault transaction, a config transaction and anything else apart.
func TestFetchTransactionKind(t *testing.T) {
	multisig := newKey(t)
	rd := fakeReader{
		TransactionPDA(multisig, 1).String(): append(discriminator("account:VaultTransaction"), 1, 2),
		TransactionPDA(multisig, 2).String(): append(discriminator("account:ConfigTransaction"), 1, 2),
		TransactionPDA(multisig, 3).String(): append(discriminator("account:Proposal"), 1, 2),
	}
	want := map[uint64]TransactionKind{0: TransactionNone, 1: TransactionVault, 2: TransactionConfig, 3: TransactionOther}
	for index, kind := range want {
		got, err := FetchTransactionKind(context.Background(), rd, multisig, index)
		require.NoError(t, err)
		require.Equal(t, kind, got, "index %d", index)
	}
}
