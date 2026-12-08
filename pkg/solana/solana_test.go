// Tests for the Solana package: transfer building, signing checks, transfer parsing and the RPC client.
// The RPC tests run against a local fake JSON-RPC server that answers by method name, so nothing reaches a network.
// Parsing tests build a real transaction, encode it the way getTransaction returns it, and read it back.

package solana

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/phoenix"
)

// testBlockhash is any valid block hash for building transactions in tests.
const testBlockhash = "4sGjMW1sUnHzSxGspuhpqLDx6wiyjNtZAMdL4VZHirAn"

// keySigner signs with real private keys held in memory, standing in for Privy; partial leaves other signers' slots empty.
type keySigner struct {
	keys    map[string]sol.PrivateKey
	tweak   bool
	partial bool
}

// SignTransaction signs the transaction with the key for the address, optionally changing it first to test the check.
func (s keySigner) SignTransaction(_ context.Context, address string, unsigned []byte) ([]byte, error) {
	tx, err := sol.TransactionFromBytes(unsigned)
	if err != nil {
		return nil, err
	}
	if s.tweak {
		tx.Message.RecentBlockhash = sol.Hash{1}
	}
	getter := func(k sol.PublicKey) *sol.PrivateKey {
		if pk, ok := s.keys[k.String()]; ok && k.String() == address {
			return &pk
		}
		return nil
	}
	sign := tx.Sign
	if s.partial {
		sign = tx.PartialSign
	}
	if _, err := sign(getter); err != nil {
		return nil, err
	}
	return tx.MarshalBinary()
}

// fakeRPC answers JSON-RPC calls by method name with canned results.
func fakeRPC(t *testing.T, results map[string]any) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		require.NoError(t, json.Unmarshal(body, &req))
		res, ok := results[req.Method]
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "no " + req.Method}})
			return
		}
		if e, isErr := res.(rpcErrorReply); isErr {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": e.code, "message": "fail"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	t.Cleanup(srv.Close)
	return NewWithRPC(rpc.New(srv.URL), Config{PollInterval: time.Millisecond, ConfirmTimeout: 2 * time.Second})
}

// rpcErrorReply makes the fake server answer a method with a JSON-RPC error code.
type rpcErrorReply struct{ code int }

// TestBuildTransfer checks the transfer creates the receiver's token account then moves tokens between the right accounts.
func TestBuildTransfer(t *testing.T) {
	payer, from, to := sol.NewWallet(), sol.NewWallet(), sol.NewWallet()
	mint := sol.NewWallet().PublicKey()
	tx, err := BuildTransfer(Transfer{FeePayer: payer.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String(), Amount: 2_500_000, Decimals: 6}, testBlockhash)
	require.NoError(t, err)
	require.Len(t, tx.Message.Instructions, 2)
	require.Equal(t, payer.PublicKey(), tx.Message.AccountKeys[0])
	keys := tx.Message.AccountKeys
	create := tx.Message.Instructions[0]
	require.Equal(t, sol.SPLAssociatedTokenAccountProgramID, keys[create.ProgramIDIndex])
	require.Equal(t, []byte{createIdempotent}, []byte(create.Data))
	move := tx.Message.Instructions[1]
	require.Equal(t, sol.TokenProgramID, keys[move.ProgramIDIndex])
	dst, _, _ := sol.FindAssociatedTokenAddress(to.PublicKey(), mint)
	require.Equal(t, dst, keys[move.Accounts[2]])
	require.Equal(t, from.PublicKey(), keys[move.Accounts[3]])

	_, err = BuildTransfer(Transfer{FeePayer: payer.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String()}, testBlockhash)
	require.ErrorIs(t, err, ErrInvalidTransfer)
	_, err = BuildTransfer(Transfer{FeePayer: payer.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: from.PublicKey().String(), Mint: mint.String(), Amount: 1}, testBlockhash)
	require.ErrorIs(t, err, ErrInvalidTransfer)
	_, err = BuildTransfer(Transfer{FeePayer: "nope", FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String(), Amount: 1}, testBlockhash)
	require.ErrorIs(t, err, ErrInvalidTransfer)
}

// TestSignRefusesAlteredOrUnsigned checks the signer's output is used only if it is our message, fully signed.
func TestSignRefusesAlteredOrUnsigned(t *testing.T) {
	from, to := sol.NewWallet(), sol.NewWallet()
	mint := sol.NewWallet().PublicKey()
	tx, err := BuildTransfer(Transfer{FeePayer: from.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String(), Amount: 1, Decimals: 6}, testBlockhash)
	require.NoError(t, err)
	keys := map[string]sol.PrivateKey{from.PublicKey().String(): from.PrivateKey}
	signed, err := Sign(context.Background(), keySigner{keys: keys}, from.PublicKey().String(), tx)
	require.NoError(t, err)
	require.NoError(t, signed.VerifySignatures())

	_, err = Sign(context.Background(), keySigner{keys: keys, tweak: true}, from.PublicKey().String(), tx)
	require.ErrorIs(t, err, ErrSignerAltered)

	payer := sol.NewWallet()
	twoSigners, err := BuildTransfer(Transfer{FeePayer: payer.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String(), Amount: 1, Decimals: 6}, testBlockhash)
	require.NoError(t, err)
	_, err = Sign(context.Background(), keySigner{keys: keys}, from.PublicKey().String(), twoSigners)
	require.Error(t, err)
}

// TestSignForCoSigned checks SignFor accepts a transaction with only the asked-for signer's signature and refuses one without it.
func TestSignForCoSigned(t *testing.T) {
	from, to, payer := sol.NewWallet(), sol.NewWallet(), sol.NewWallet()
	mint := sol.NewWallet().PublicKey()
	tx, err := BuildTransfer(Transfer{FeePayer: payer.PublicKey().String(), FromOwner: from.PublicKey().String(), ToOwner: to.PublicKey().String(), Mint: mint.String(), Amount: 1, Decimals: 6}, testBlockhash)
	require.NoError(t, err)
	keys := map[string]sol.PrivateKey{payer.PublicKey().String(): payer.PrivateKey}
	signed, err := SignFor(context.Background(), keySigner{keys: keys, partial: true}, payer.PublicKey().String(), tx)
	require.NoError(t, err)
	require.False(t, signed.Signatures[0].IsZero())
	require.True(t, signed.Signatures[1].IsZero())

	_, err = SignFor(context.Background(), keySigner{keys: map[string]sol.PrivateKey{}, partial: true}, payer.PublicKey().String(), tx)
	require.ErrorIs(t, err, ErrNotSigned)
	_, err = SignFor(context.Background(), keySigner{keys: keys, partial: true, tweak: true}, payer.PublicKey().String(), tx)
	require.ErrorIs(t, err, ErrSignerAltered)
	_, err = Sign(context.Background(), keySigner{keys: keys, partial: true}, payer.PublicKey().String(), tx)
	require.ErrorIs(t, err, ErrNotSigned)
}

// transactionResult encodes a transaction and metadata the way getTransaction returns them with base64 encoding.
func transactionResult(t *testing.T, tx *sol.Transaction, meta map[string]any) *rpc.GetTransactionResult {
	t.Helper()
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"slot":        77,
		"transaction": []string{base64.StdEncoding.EncodeToString(raw), "base64"},
		"meta":        meta,
	})
	require.NoError(t, err)
	var out rpc.GetTransactionResult
	require.NoError(t, json.Unmarshal(body, &out))
	return &out
}

// TestTokenTransfersTopLevelAndInner checks transfers are found at the top level and inside other programs, with stable positions.
func TestTokenTransfersTopLevelAndInner(t *testing.T) {
	from, to, other := sol.NewWallet().PublicKey(), sol.NewWallet().PublicKey(), sol.NewWallet().PublicKey()
	usdc, junk := sol.NewWallet().PublicKey(), sol.NewWallet().PublicKey()
	src, _, _ := sol.FindAssociatedTokenAddress(from, usdc)
	dst, _, _ := sol.FindAssociatedTokenAddress(to, usdc)
	junkSrc, _, _ := sol.FindAssociatedTokenAddress(from, junk)
	junkDst, _, _ := sol.FindAssociatedTokenAddress(other, junk)
	checked := token.NewTransferCheckedInstruction(3_000_000, 6, src, usdc, dst, from, nil).Build()
	plainJunk := token.NewTransferInstruction(9, junkSrc, junkDst, from, nil).Build()
	tx, err := sol.NewTransaction([]sol.Instruction{checked, plainJunk}, sol.MustHashFromBase58(testBlockhash), sol.TransactionPayer(from))
	require.NoError(t, err)
	keys := tx.Message.AccountKeys
	idx := func(k sol.PublicKey) int {
		for i, key := range keys {
			if key.Equals(k) {
				return i
			}
		}
		t.Fatalf("key %s not in transaction", k)
		return -1
	}
	innerPlain := map[string]any{
		"programIdIndex": idx(sol.TokenProgramID),
		"accounts":       []int{idx(dst), idx(src), idx(from)},
		"data":           sol.Base58(append([]byte{tokenTransfer}, 0x40, 0x42, 0x0f, 0, 0, 0, 0, 0)).String(),
	}
	meta := map[string]any{
		"err":               nil,
		"innerInstructions": []any{map[string]any{"index": 1, "instructions": []any{innerPlain}}},
		"preTokenBalances": []any{
			map[string]any{"accountIndex": idx(src), "mint": usdc.String(), "owner": from.String(), "uiTokenAmount": map[string]any{"amount": "5000000", "decimals": 6}},
			map[string]any{"accountIndex": idx(dst), "mint": usdc.String(), "owner": to.String(), "uiTokenAmount": map[string]any{"amount": "0", "decimals": 6}},
			map[string]any{"accountIndex": idx(junkSrc), "mint": junk.String(), "owner": from.String(), "uiTokenAmount": map[string]any{"amount": "9", "decimals": 0}},
		},
		"postTokenBalances": []any{},
		"loadedAddresses":   map[string]any{"writable": []string{}, "readonly": []string{}},
	}
	got, err := TokenTransfers("sig1", transactionResult(t, tx, meta), []string{usdc.String()})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, 0, got[0].Position)
	require.Equal(t, "3000000", got[0].Amount.String())
	require.Equal(t, from.String(), got[0].FromOwner)
	require.Equal(t, to.String(), got[0].ToOwner)
	require.Equal(t, dst.String(), got[0].ToAccount)
	require.Equal(t, uint64(77), got[0].Slot)
	require.Equal(t, 1001, got[1].Position)
	require.Equal(t, "1000000", got[1].Amount.String())
	require.Equal(t, usdc.String(), got[1].Mint)
	require.Equal(t, to.String(), got[1].FromOwner)

	meta["err"] = map[string]any{"InstructionError": []any{0, "Custom"}}
	failed, err := TokenTransfers("sig1", transactionResult(t, tx, meta), []string{usdc.String()})
	require.NoError(t, err)
	require.Empty(t, failed)
}

// TestClientReads checks slot, block, signatures, balances and block hash are read and converted.
func TestClientReads(t *testing.T) {
	addr := sol.NewWallet().PublicKey().String()
	c := fakeRPC(t, map[string]any{
		"getSlot":  123,
		"getBlock": map[string]any{"blockhash": testBlockhash, "previousBlockhash": testBlockhash, "parentSlot": 122},
		"getSignaturesForAddress": []any{
			map[string]any{"signature": "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW", "slot": 120, "err": nil},
		},
		"getTokenAccountBalance": map[string]any{"context": map[string]any{"slot": 121}, "value": map[string]any{"amount": "123456789012345678901", "decimals": 6}},
		"getLatestBlockhash":     map[string]any{"context": map[string]any{"slot": 1}, "value": map[string]any{"blockhash": testBlockhash, "lastValidBlockHeight": 999}},
	})
	ctx := context.Background()
	slot, err := c.Slot(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(123), slot)
	b, err := c.Block(ctx, 123)
	require.NoError(t, err)
	require.Equal(t, BlockRef{Slot: 123, Hash: testBlockhash, ParentSlot: 122, PreviousBlockhash: testBlockhash}, b)
	sigs, err := c.Signatures(ctx, addr, "", "", 10)
	require.NoError(t, err)
	require.Len(t, sigs, 1)
	require.Equal(t, uint64(120), sigs[0].Slot)
	bal, at, err := c.TokenBalance(ctx, addr)
	require.NoError(t, err)
	require.Equal(t, "123456789012345678901", bal.String())
	require.Equal(t, uint64(121), at)
	bh, err := c.LatestBlockhash(ctx)
	require.NoError(t, err)
	require.Equal(t, Blockhash{Hash: testBlockhash, LastValidBlockHeight: 999}, bh)
}

// TestClientMissingAndSkipped checks a missing token account reads as zero and a skipped slot is reported as such.
func TestClientMissingAndSkipped(t *testing.T) {
	c := fakeRPC(t, map[string]any{
		"getTokenAccountBalance": rpcErrorReply{code: -32602},
		"getBlock":               rpcErrorReply{code: -32007},
	})
	bal, _, err := c.TokenBalance(context.Background(), sol.NewWallet().PublicKey().String())
	require.NoError(t, err)
	require.Equal(t, int64(0), bal.Int64())
	_, err = c.Block(context.Background(), 5)
	require.ErrorIs(t, err, ErrBlockSkipped)
}

// TestClientBlockNotReady checks a block the node has not stored yet is reported as not ready, not as skipped.
func TestClientBlockNotReady(t *testing.T) {
	c := fakeRPC(t, map[string]any{"getBlock": rpcErrorReply{code: -32004}})
	_, err := c.Block(context.Background(), 5)
	require.ErrorIs(t, err, ErrBlockNotReady)
	require.NotErrorIs(t, err, ErrBlockSkipped)
}

// TestConfirmOutcomes checks confirmed, failed and expired transactions are told apart.
func TestConfirmOutcomes(t *testing.T) {
	sig := "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"
	status := func(v any) map[string]any {
		return map[string]any{"context": map[string]any{"slot": 1}, "value": []any{v}}
	}
	ok := fakeRPC(t, map[string]any{"getSignatureStatuses": status(map[string]any{"slot": 1, "confirmationStatus": "confirmed", "err": nil}), "getBlockHeight": 1})
	require.NoError(t, ok.Confirm(context.Background(), sig, 10))

	failed := fakeRPC(t, map[string]any{"getSignatureStatuses": status(map[string]any{"slot": 1, "confirmationStatus": "confirmed", "err": map[string]any{"InstructionError": []any{0, "Custom"}}}), "getBlockHeight": 1})
	require.ErrorIs(t, failed.Confirm(context.Background(), sig, 10), ErrTxFailed)

	expired := fakeRPC(t, map[string]any{"getSignatureStatuses": status(nil), "getBlockHeight": 11})
	require.ErrorIs(t, expired.Confirm(context.Background(), sig, 10), ErrBlockhashExpired)
}

// TestPhoenixConstants pins the wallet's copy of Phoenix's constants to the routing service's port and rise-public's vectors.
func TestPhoenixConstants(t *testing.T) {
	cfg, err := env.ParseAsWithOptions[phoenix.Config](env.Options{Environment: map[string]string{}})
	require.NoError(t, err)
	require.Equal(t, cfg.ProgramID, PhoenixProgram.String())
	require.Equal(t, phoenix.EmberProgramID, EmberProgram.String())
	require.Equal(t, "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz", EmberState(PhoenixProgram).String())
	require.Equal(t, "GHkq1eHeZGi96RmGPZ23e3BDEcdfpPzsPwpYdm17SWgc", PhoenixTrader(PhoenixProgram, sol.MustPublicKeyFromBase58("7isfNVgkf2Wz22DRuB1Yipdk7pLz3wVG8vroJCCQpVKX"), 0, 0).String())
	for tag, want := range map[[8]byte]string{TagRegisterTrader: "4bf3e0a701053320", TagEmberWithdraw: "b712469c946da122"} {
		require.Equal(t, want, hex.EncodeToString(tag[:]))
	}
	require.Equal(t, AnchorTag("set_trader_capabilities_delegated"), TagSetCapabilitiesDelegated)
}
