// Finds the SPL token transfers inside one confirmed transaction, top-level and inner, for the mints asked for.
// Account indexes are resolved against the static keys followed by the keys loaded from lookup tables, which is
// the order the runtime uses. Plain Transfer carries no mint, so the mint and owners come from the token balances.

package solana

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

// These are the SPL token instruction numbers for Transfer and TransferChecked, and the step between positions.
const (
	tokenTransfer        = 3
	tokenTransferChecked = 12
	positionStride       = 1000
)

// TokenTransfer is one SPL token transfer inside a transaction, in the shape onchain_transfer stores.
type TokenTransfer struct {
	Signature   string
	Position    int
	Slot        uint64
	Mint        string
	Amount      *big.Int
	FromAccount string
	ToAccount   string
	FromOwner   string
	ToOwner     string
}

// tokenInfo is what the transaction's token balances say about one token account.
type tokenInfo struct {
	mint  string
	owner string
}

// TokenTransfers returns the transfers of the given mints in a confirmed transaction, or none if it failed.
func TokenTransfers(signature string, res *rpc.GetTransactionResult, mints []string) ([]TokenTransfer, error) {
	if res == nil || res.Transaction == nil || res.Meta == nil {
		return nil, fmt.Errorf("solana: transaction %s has no body or metadata", signature)
	}
	if res.Meta.Err != nil {
		return nil, nil
	}
	tx, err := res.Transaction.GetTransaction()
	if err != nil || tx == nil {
		return nil, fmt.Errorf("solana: decode transaction %s: %v", signature, err)
	}
	keys := slices.Concat(tx.Message.AccountKeys, res.Meta.LoadedAddresses.Writable, res.Meta.LoadedAddresses.ReadOnly)
	infos := tokenInfos(keys, res.Meta)
	var out []TokenTransfer
	for i, ix := range tx.Message.Instructions {
		if t, ok := decodeTransfer(keys, infos, ix.ProgramIDIndex, ix.Accounts, ix.Data); ok {
			out = appendIfWanted(out, t, signature, res.Slot, i*positionStride, mints)
		}
	}
	for _, inner := range res.Meta.InnerInstructions {
		for j, ix := range inner.Instructions {
			if t, ok := decodeTransfer(keys, infos, ix.ProgramIDIndex, ix.Accounts, ix.Data); ok {
				out = appendIfWanted(out, t, signature, res.Slot, int(inner.Index)*positionStride+j+1, mints)
			}
		}
	}
	slices.SortFunc(out, func(a, b TokenTransfer) int { return a.Position - b.Position })
	return out, nil
}

// appendIfWanted stamps a transfer with where it was found and keeps it if its mint is one we follow.
func appendIfWanted(out []TokenTransfer, t TokenTransfer, signature string, slot uint64, position int, mints []string) []TokenTransfer {
	if !slices.Contains(mints, t.Mint) {
		return out
	}
	t.Signature, t.Slot, t.Position = signature, slot, position
	return append(out, t)
}

// tokenInfos maps each token account in the transaction to its mint and owner, from the before and after balances.
func tokenInfos(keys []sol.PublicKey, meta *rpc.TransactionMeta) map[string]tokenInfo {
	out := map[string]tokenInfo{}
	for _, b := range slices.Concat(meta.PreTokenBalances, meta.PostTokenBalances) {
		if int(b.AccountIndex) >= len(keys) {
			continue
		}
		info := tokenInfo{mint: b.Mint.String()}
		if b.Owner != nil {
			info.owner = b.Owner.String()
		}
		out[keys[b.AccountIndex].String()] = info
	}
	return out
}

// decodeTransfer reads a Transfer or TransferChecked instruction of either token program, if that is what it is.
func decodeTransfer(keys []sol.PublicKey, infos map[string]tokenInfo, programIndex uint16, accounts []uint16, data []byte) (TokenTransfer, bool) {
	if int(programIndex) >= len(keys) || len(data) < 9 {
		return TokenTransfer{}, false
	}
	program := keys[programIndex]
	if !program.Equals(sol.TokenProgramID) && !program.Equals(sol.Token2022ProgramID) {
		return TokenTransfer{}, false
	}
	var src, dst, mint int
	switch {
	case data[0] == tokenTransfer && len(accounts) >= 3:
		src, dst, mint = 0, 1, -1
	case data[0] == tokenTransferChecked && len(accounts) >= 4:
		src, mint, dst = 0, 1, 2
	default:
		return TokenTransfer{}, false
	}
	for _, a := range accounts {
		if int(a) >= len(keys) {
			return TokenTransfer{}, false
		}
	}
	from, to := keys[accounts[src]].String(), keys[accounts[dst]].String()
	t := TokenTransfer{
		Amount:      new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[1:9])),
		FromAccount: from,
		ToAccount:   to,
		FromOwner:   infos[from].owner,
		ToOwner:     infos[to].owner,
		Mint:        infos[from].mint,
	}
	if mint >= 0 {
		t.Mint = keys[accounts[mint]].String()
	}
	if t.Mint == "" {
		t.Mint = infos[to].mint
	}
	return t, t.Amount.Sign() > 0
}
