// Tests for the evm package against a fake JSON-RPC server built with httptest, and for transaction
// building and signature checks with a throwaway local key that stands in for Privy.

package evm

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// rpcRequest is one JSON-RPC request the fake node receives.
type rpcRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// fakeNode answers JSON-RPC calls from a map of method to handler.
type fakeNode map[string]func(params []json.RawMessage) any

// ServeHTTP answers one JSON-RPC request or batch.
func (f fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h, ok := f[req.Method]
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if !ok {
		resp["error"] = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	res := h(req.Params)
	if e, isErr := res.(rpcErrorReply); isErr {
		resp["error"] = map[string]any{"code": -32000, "message": string(e)}
	} else {
		resp["result"] = res
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// rpcErrorReply makes the fake node answer a method with a JSON-RPC error carrying this message.
type rpcErrorReply string

// newTestClient starts a fake node and returns a client connected to it.
func newTestClient(t *testing.T, node fakeNode) *Client {
	t.Helper()
	srv := httptest.NewServer(node)
	t.Cleanup(srv.Close)
	c, err := Dial(context.Background(), srv.URL, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

// header returns a JSON block header with the given number and base fee.
func header(n uint64, baseFee int64) map[string]any {
	return map[string]any{
		"number": hexutil.EncodeUint64(n), "parentHash": common.Hash{1}.Hex(), "sha3Uncles": types.EmptyUncleHash.Hex(),
		"miner": common.Address{}.Hex(), "stateRoot": common.Hash{}.Hex(), "transactionsRoot": types.EmptyTxsHash.Hex(),
		"receiptsRoot": types.EmptyReceiptsHash.Hex(), "logsBloom": hexutil.Encode(make([]byte, 256)), "difficulty": "0x0",
		"gasLimit": "0x1c9c380", "gasUsed": "0x0", "timestamp": "0x6553f100", "extraData": "0x", "mixHash": common.Hash{}.Hex(),
		"nonce": "0x0000000000000000", "baseFeePerGas": hexutil.EncodeBig(big.NewInt(baseFee)),
	}
}

// transferLog returns a JSON Transfer log.
func transferLog(token, from, to common.Address, amount int64, tx common.Hash, idx, block uint64) map[string]any {
	return map[string]any{
		"address": token.Hex(),
		"topics":  []string{TransferEventTopic.Hex(), common.BytesToHash(from.Bytes()).Hex(), common.BytesToHash(to.Bytes()).Hex()},
		"data":    hexutil.Encode(common.LeftPadBytes(big.NewInt(amount).Bytes(), 32)), "blockNumber": hexutil.EncodeUint64(block),
		"transactionHash": tx.Hex(), "transactionIndex": "0x0", "blockHash": common.Hash{9}.Hex(), "logIndex": hexutil.EncodeUint64(idx), "removed": false,
	}
}

// TestHeadAndFees checks that the head block is read and the fee cap is twice the base fee plus the tip.
func TestHeadAndFees(t *testing.T) {
	c := newTestClient(t, fakeNode{
		"eth_getBlockByNumber":     func([]json.RawMessage) any { return header(42, 1000) },
		"eth_maxPriorityFeePerGas": func([]json.RawMessage) any { return "0x64" },
		"eth_chainId":              func([]json.RawMessage) any { return "0x14a34" },
	})
	ctx := context.Background()
	head, err := c.Head(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(42), head.Number)
	require.Equal(t, common.Hash{1}, head.ParentHash)
	fees, err := c.SuggestFees(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(100), fees.TipCap.Int64())
	require.Equal(t, int64(2100), fees.FeeCap.Int64())
	id, err := c.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(84532), id.Int64())
}

// TestHeadNotReady checks a node that cannot serve the height it announced is reported as not ready, and other errors are not.
func TestHeadNotReady(t *testing.T) {
	c := newTestClient(t, fakeNode{
		"eth_getBlockByNumber": func([]json.RawMessage) any { return rpcErrorReply("invalid block height: 53381350") },
	})
	_, err := c.Head(context.Background())
	require.ErrorIs(t, err, ErrBlockNotReady)

	c = newTestClient(t, fakeNode{
		"eth_getBlockByNumber": func([]json.RawMessage) any { return rpcErrorReply("upstream unavailable") },
	})
	_, err = c.Head(context.Background())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrBlockNotReady)
}

// TestTransfersTouchingMergesBothDirections checks both log queries are made, duplicates dropped and results ordered.
func TestTransfersTouchingMergesBothDirections(t *testing.T) {
	token := common.HexToAddress("0x036cbd53842c5426634e7929541ec2318f3dcf7e")
	ours := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	other := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	self := transferLog(token, ours, ours, 5, common.Hash{3}, 0, 10)
	calls := 0
	c := newTestClient(t, fakeNode{
		"eth_getLogs": func(p []json.RawMessage) any {
			calls++
			var q struct {
				Topics []any `json:"topics"`
			}
			require.NoError(t, json.Unmarshal(p[0], &q))
			if q.Topics[1] != nil {
				return []any{transferLog(token, ours, other, 7, common.Hash{2}, 1, 11), self}
			}
			return []any{transferLog(token, other, ours, 9, common.Hash{1}, 3, 9), self}
		},
	})
	out, err := c.TransfersTouching(context.Background(), 9, 11, []common.Address{token}, []common.Address{ours})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, out, 3)
	require.Equal(t, int64(9), out[0].Amount.Int64())
	require.Equal(t, int64(5), out[1].Amount.Int64())
	require.Equal(t, ours, out[2].From)
	_, err = c.TransfersTouching(context.Background(), 5, 4, nil, []common.Address{ours})
	require.ErrorIs(t, err, ErrBadRange)
	_, err = c.TransfersTouching(context.Background(), 1, 4, nil, nil)
	require.ErrorIs(t, err, ErrNoAddresses)
}

// TestTokenBalanceAndReceipt checks balanceOf decoding and that an unmined receipt is ErrNotFound.
func TestTokenBalanceAndReceipt(t *testing.T) {
	owner := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	c := newTestClient(t, fakeNode{
		"eth_call": func(p []json.RawMessage) any {
			var msg struct {
				Input string `json:"input"`
				Data  string `json:"data"`
			}
			require.NoError(t, json.Unmarshal(p[0], &msg))
			in := msg.Input
			if in == "" {
				in = msg.Data
			}
			require.Equal(t, hexutil.Encode(BalanceOfData(owner)), in)
			return hexutil.Encode(common.LeftPadBytes(big.NewInt(1_000_000).Bytes(), 32))
		},
		"eth_getTransactionReceipt": func([]json.RawMessage) any { return nil },
		"eth_sendRawTransaction":    func([]json.RawMessage) any { return common.Hash{7}.Hex() },
	})
	ctx := context.Background()
	bal, err := c.TokenBalance(ctx, common.Address{1}, owner, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1_000_000), bal.Int64())
	_, err = c.Receipt(ctx, common.Hash{1})
	require.ErrorIs(t, err, ErrNotFound)
	h, err := c.SendRawTransaction(ctx, []byte{1, 2})
	require.NoError(t, err)
	require.Equal(t, common.Hash{7}, h)
}

// keySigner signs with a local key, standing in for Privy in tests.
type keySigner struct {
	key    *ecdsa.PrivateKey
	tamper bool
}

// SignTransaction signs tx, or a changed copy of it when tamper is set.
func (k keySigner) SignTransaction(_ context.Context, _ common.Address, tx *types.Transaction) ([]byte, error) {
	if k.tamper {
		inner := &types.DynamicFeeTx{
			ChainID: tx.ChainId(), Nonce: tx.Nonce(), GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(),
			Gas: tx.Gas(), To: &common.Address{0xee}, Value: tx.Value(), Data: tx.Data(),
		}
		tx = types.NewTx(inner)
	}
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), k.key)
	if err != nil {
		return nil, err
	}
	return signed.MarshalBinary()
}

// TestERC20TransferSignAndVerify checks calldata layout and that only an untampered signature from the right key passes.
func TestERC20TransferSignAndVerify(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	to := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	fees := FeeQuote{TipCap: big.NewInt(1), FeeCap: big.NewInt(10)}
	tx, err := NewERC20Transfer(big.NewInt(8453), 4, common.Address{1}, to, big.NewInt(250_000_000), 60_000, fees)
	require.NoError(t, err)
	require.Equal(t, "0xa9059cbb", hexutil.Encode(tx.Data()[:4]))
	require.Equal(t, to, common.BytesToAddress(tx.Data()[4:36]))
	require.Equal(t, int64(250_000_000), new(big.Int).SetBytes(tx.Data()[36:]).Int64())

	ctx := context.Background()
	raw, signed, err := SignAndVerify(ctx, keySigner{key: key}, from, tx)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	require.Equal(t, uint64(4), signed.Nonce())

	_, _, err = SignAndVerify(ctx, keySigner{key: key, tamper: true}, from, tx)
	require.ErrorIs(t, err, ErrTxMismatch)

	_, _, err = SignAndVerify(ctx, keySigner{key: key}, common.Address{0x01}, tx)
	require.ErrorIs(t, err, ErrWrongSender)

	_, err = ERC20TransferData(to, big.NewInt(-1))
	require.ErrorIs(t, err, ErrNegativeAmount)
	_, err = NewTx(TxRequest{ChainID: big.NewInt(1)})
	require.ErrorIs(t, err, ErrMissingFees)
}

// TestAddressKey checks addresses are stored lower-case.
func TestAddressKey(t *testing.T) {
	require.Equal(t, "0x036cbd53842c5426634e7929541ec2318f3dcf7e", AddressKey(common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e")))
}

// TestDialTimesOutAHungNode gives up on a node that never answers instead of waiting forever.
func TestDialTimesOutAHungNode(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	c, err := Dial(context.Background(), srv.URL, 100*time.Millisecond)
	require.NoError(t, err)
	defer c.Close()
	start := time.Now()
	_, err = c.ChainID(context.Background())
	require.Error(t, err)
	require.Less(t, time.Since(start), 2*time.Second)
}
