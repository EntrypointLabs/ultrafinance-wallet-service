// Compiles inner instructions into the compact vault transaction message Squads stores, and the execute account list.
// Keys are ordered writable signers, read-only signers, writable others, read-only others, with the vault first as
// payer. Lengths are one byte except instruction data, which is two, as in the SDK's transactionMessageBeet.

package squads

import (
	"fmt"
	"math"

	sol "github.com/gagliardetto/solana-go"
)

// keyFlags records whether a key signs and whether it is written anywhere in the message.
type keyFlags struct {
	key      sol.PublicKey
	signer   bool
	writable bool
}

// CompileVaultMessage encodes instructions the vault will run, and returns the accounts vault_transaction_execute needs.
func CompileVaultMessage(vault sol.PublicKey, ixs []sol.Instruction) ([]byte, sol.AccountMetaSlice, error) {
	keys, err := orderKeys(vault, ixs)
	if err != nil {
		return nil, nil, err
	}
	if len(keys) > math.MaxUint8 {
		return nil, nil, fmt.Errorf("%w: %d accounts do not fit in one vault message", ErrInvalidArgs, len(keys))
	}
	index := map[sol.PublicKey]uint8{}
	var numSigners, numWritableSigners, numWritableNonSigners uint8
	for i, k := range keys {
		index[k.key] = uint8(i)
		switch {
		case k.signer && k.writable:
			numSigners++
			numWritableSigners++
		case k.signer:
			numSigners++
		case k.writable:
			numWritableNonSigners++
		}
	}
	w := &writer{}
	w.u8(numSigners)
	w.u8(numWritableSigners)
	w.u8(numWritableNonSigners)
	w.u8(uint8(len(keys)))
	for _, k := range keys {
		w.key(k.key)
	}
	w.u8(uint8(len(ixs)))
	for _, ix := range ixs {
		data, err := ix.Data()
		if err != nil {
			return nil, nil, fmt.Errorf("squads: encode inner instruction: %w", err)
		}
		if len(data) > math.MaxUint16 || len(ix.Accounts()) > math.MaxUint8 {
			return nil, nil, fmt.Errorf("%w: inner instruction too large", ErrInvalidArgs)
		}
		w.u8(index[ix.ProgramID()])
		w.u8(uint8(len(ix.Accounts())))
		for _, a := range ix.Accounts() {
			w.u8(index[a.PublicKey])
		}
		w.u16(uint16(len(data)))
		w.buf = append(w.buf, data...)
	}
	w.u8(0)
	metas := make(sol.AccountMetaSlice, 0, len(keys))
	for _, k := range keys {
		metas = append(metas, &sol.AccountMeta{PublicKey: k.key, IsWritable: k.writable, IsSigner: k.signer && !k.key.Equals(vault)})
	}
	return w.buf, metas, nil
}

// orderKeys merges every account of the instructions into the order a Solana message uses, with the vault first.
func orderKeys(vault sol.PublicKey, ixs []sol.Instruction) ([]keyFlags, error) {
	flags := map[sol.PublicKey]*keyFlags{vault: {key: vault, signer: true, writable: true}}
	order := []sol.PublicKey{vault}
	add := func(k sol.PublicKey, signer, writable bool) {
		f, ok := flags[k]
		if !ok {
			f = &keyFlags{key: k}
			flags[k] = f
			order = append(order, k)
		}
		f.signer = f.signer || signer
		f.writable = f.writable || writable
	}
	for _, ix := range ixs {
		for _, a := range ix.Accounts() {
			add(a.PublicKey, a.IsSigner, a.IsWritable)
		}
		add(ix.ProgramID(), false, false)
	}
	var out []keyFlags
	for _, group := range []func(f *keyFlags) bool{
		func(f *keyFlags) bool { return f.signer && f.writable },
		func(f *keyFlags) bool { return f.signer && !f.writable },
		func(f *keyFlags) bool { return !f.signer && f.writable },
		func(f *keyFlags) bool { return !f.signer && !f.writable },
	} {
		for _, k := range order {
			if group(flags[k]) {
				out = append(out, *flags[k])
			}
		}
	}
	for _, f := range out[1:] {
		if f.signer {
			return nil, fmt.Errorf("%w: only the vault may sign inside a vault transaction, not %s", ErrInvalidArgs, f.key)
		}
	}
	return out, nil
}
