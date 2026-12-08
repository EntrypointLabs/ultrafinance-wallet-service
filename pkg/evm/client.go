// Package evm is a thin JSON-RPC wrapper over go-ethereum for one EVM chain, exposing only what the wallet needs: chain
// head and blocks, ERC-20 Transfer logs touching our addresses, balances, fee quotes, gas estimates, raw broadcast and
// receipts. Every call takes a context and returns big.Int base units; nothing here holds a key.
package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

var (
	ErrNotFound      = errors.New("evm: not found")
	ErrBlockNotReady = errors.New("evm: block not available yet")
	ErrNoBaseFee     = errors.New("evm: chain head has no base fee")
	ErrBadRange      = errors.New("evm: from block is after to block")
	ErrNoAddresses   = errors.New("evm: no addresses to watch")
	ErrShortResponse = errors.New("evm: short contract response")
)

// TransferEventTopic is the log topic of the ERC-20 Transfer(address,address,uint256) event.
var TransferEventTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

// balanceOfSelector is the 4-byte selector of the ERC-20 balanceOf(address) call.
var balanceOfSelector = crypto.Keccak256([]byte("balanceOf(address)"))[:4]

// Client reads from and broadcasts to one EVM chain over JSON-RPC.
type Client struct {
	rpc *rpc.Client
	eth *ethclient.Client
}

// BlockRef identifies one block: its number, its hash and its parent's hash, used to detect reorgs.
type BlockRef struct {
	Number     uint64
	Hash       common.Hash
	ParentHash common.Hash
	Time       uint64
	BaseFee    *big.Int
}

// Transfer is one ERC-20 Transfer log, unique on transaction hash and log index.
type Transfer struct {
	Token       common.Address
	From        common.Address
	To          common.Address
	Amount      *big.Int
	TxHash      common.Hash
	LogIndex    uint
	BlockNumber uint64
	BlockHash   common.Hash
}

// FeeQuote is an EIP-1559 fee pair: the priority tip and the maximum total fee per gas.
type FeeQuote struct {
	TipCap *big.Int
	FeeCap *big.Int
}

// Dial connects to the JSON-RPC endpoint at url; each HTTP call gives up after timeout.
func Dial(ctx context.Context, url string, timeout time.Duration) (*Client, error) {
	rc, err := rpc.DialOptions(ctx, url, rpc.WithHTTPClient(pqtls.Client(timeout)))
	if err != nil {
		return nil, fmt.Errorf("evm: dial: %w", err)
	}
	return NewClient(rc), nil
}

// NewClient wraps an existing RPC connection.
func NewClient(rc *rpc.Client) *Client {
	return &Client{rpc: rc, eth: ethclient.NewClient(rc)}
}

// Close closes the RPC connection.
func (c *Client) Close() {
	c.rpc.Close()
}

// ChainID returns the chain id the endpoint reports.
func (c *Client) ChainID(ctx context.Context) (*big.Int, error) {
	id, err := c.eth.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("evm: chain id: %w", err)
	}
	return id, nil
}

// Head returns the latest block.
func (c *Client) Head(ctx context.Context) (BlockRef, error) {
	return c.header(ctx, nil)
}

// BlockAt returns the block at number n.
func (c *Client) BlockAt(ctx context.Context, n uint64) (BlockRef, error) {
	return c.header(ctx, new(big.Int).SetUint64(n))
}

// header reads one block header, nil meaning the latest.
func (c *Client) header(ctx context.Context, n *big.Int) (BlockRef, error) {
	h, err := c.eth.HeaderByNumber(ctx, n)
	if errors.Is(err, ethereum.NotFound) {
		return BlockRef{}, ErrNotFound
	}
	if err != nil && strings.Contains(err.Error(), "invalid block height") {
		return BlockRef{}, fmt.Errorf("%w: %v", ErrBlockNotReady, err)
	}
	if err != nil {
		return BlockRef{}, fmt.Errorf("evm: header: %w", err)
	}
	return BlockRef{Number: h.Number.Uint64(), Hash: h.Hash(), ParentHash: h.ParentHash, Time: h.Time, BaseFee: h.BaseFee}, nil
}

// TransfersTouching returns every Transfer log of the given tokens between blocks from and to, inclusive,
// where one of addrs is the sender or the receiver, ordered by block and log index.
func (c *Client) TransfersTouching(ctx context.Context, from, to uint64, tokens, addrs []common.Address) ([]Transfer, error) {
	if from > to {
		return nil, ErrBadRange
	}
	if len(addrs) == 0 {
		return nil, ErrNoAddresses
	}
	topics := make([]common.Hash, len(addrs))
	for i, a := range addrs {
		topics[i] = common.BytesToHash(a.Bytes())
	}
	base := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: tokens,
	}
	outgoing, incoming := base, base
	outgoing.Topics = [][]common.Hash{{TransferEventTopic}, topics}
	incoming.Topics = [][]common.Hash{{TransferEventTopic}, nil, topics}
	seen := map[string]bool{}
	var out []Transfer
	for _, q := range []ethereum.FilterQuery{outgoing, incoming} {
		logs, err := c.eth.FilterLogs(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("evm: get logs: %w", err)
		}
		for _, l := range logs {
			t, ok := decodeTransfer(l)
			key := fmt.Sprintf("%s:%d", l.TxHash.Hex(), l.Index)
			if !ok || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Transfer) int {
		if a.BlockNumber != b.BlockNumber {
			return cmpUint(a.BlockNumber, b.BlockNumber)
		}
		return cmpUint(uint64(a.LogIndex), uint64(b.LogIndex))
	})
	return out, nil
}

// decodeTransfer turns a log into a Transfer, reporting false for removed logs and logs that are not a standard Transfer.
func decodeTransfer(l types.Log) (Transfer, bool) {
	if l.Removed || len(l.Topics) != 3 || l.Topics[0] != TransferEventTopic || len(l.Data) != 32 {
		return Transfer{}, false
	}
	return Transfer{
		Token:       l.Address,
		From:        common.BytesToAddress(l.Topics[1].Bytes()),
		To:          common.BytesToAddress(l.Topics[2].Bytes()),
		Amount:      new(big.Int).SetBytes(l.Data),
		TxHash:      l.TxHash,
		LogIndex:    l.Index,
		BlockNumber: l.BlockNumber,
		BlockHash:   l.BlockHash,
	}, true
}

// cmpUint compares two unsigned numbers for sorting.
func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Call runs a read-only contract call at the given block, nil meaning the latest.
func (c *Client) Call(ctx context.Context, to common.Address, data []byte, block *big.Int) ([]byte, error) {
	out, err := c.eth.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, block)
	if err != nil {
		return nil, fmt.Errorf("evm: call %s: %w", to.Hex(), err)
	}
	return out, nil
}

// TokenBalance returns owner's balance of an ERC-20 token at the given block, nil meaning the latest.
func (c *Client) TokenBalance(ctx context.Context, token, owner common.Address, block *big.Int) (*big.Int, error) {
	out, err := c.Call(ctx, token, BalanceOfData(owner), block)
	if err != nil {
		return nil, err
	}
	if len(out) < 32 {
		return nil, ErrShortResponse
	}
	return new(big.Int).SetBytes(out[:32]), nil
}

// NativeBalance returns owner's native coin balance at the given block, nil meaning the latest.
func (c *Client) NativeBalance(ctx context.Context, owner common.Address, block *big.Int) (*big.Int, error) {
	b, err := c.eth.BalanceAt(ctx, owner, block)
	if err != nil {
		return nil, fmt.Errorf("evm: balance: %w", err)
	}
	return b, nil
}

// PendingNonce returns the next nonce the node expects from addr, counting pending transactions.
func (c *Client) PendingNonce(ctx context.Context, addr common.Address) (uint64, error) {
	n, err := c.eth.PendingNonceAt(ctx, addr)
	if err != nil {
		return 0, fmt.Errorf("evm: nonce: %w", err)
	}
	return n, nil
}

// SuggestFees quotes EIP-1559 fees: the node's suggested tip, and a fee cap of twice the head's base fee plus the tip.
func (c *Client) SuggestFees(ctx context.Context) (FeeQuote, error) {
	tip, err := c.eth.SuggestGasTipCap(ctx)
	if err != nil {
		return FeeQuote{}, fmt.Errorf("evm: tip: %w", err)
	}
	head, err := c.Head(ctx)
	if err != nil {
		return FeeQuote{}, err
	}
	if head.BaseFee == nil {
		return FeeQuote{}, ErrNoBaseFee
	}
	feeCap := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tip)
	return FeeQuote{TipCap: tip, FeeCap: feeCap}, nil
}

// EstimateGas estimates the gas a call from one address to another would use.
func (c *Client) EstimateGas(ctx context.Context, from, to common.Address, value *big.Int, data []byte) (uint64, error) {
	g, err := c.eth.EstimateGas(ctx, ethereum.CallMsg{From: from, To: &to, Value: value, Data: data})
	if err != nil {
		return 0, fmt.Errorf("evm: estimate gas: %w", err)
	}
	return g, nil
}

// SendRawTransaction broadcasts a signed transaction and returns its hash.
// A node answering "already known" or "nonce too low" for the same hash is treated as success by the caller, not here.
func (c *Client) SendRawTransaction(ctx context.Context, raw []byte) (common.Hash, error) {
	var h common.Hash
	if err := c.rpc.CallContext(ctx, &h, "eth_sendRawTransaction", hexutil.Encode(raw)); err != nil {
		return common.Hash{}, fmt.Errorf("evm: send raw transaction: %w", err)
	}
	return h, nil
}

// Receipt returns the receipt of a mined transaction, or ErrNotFound while it is not mined.
func (c *Client) Receipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	r, err := c.eth.TransactionReceipt(ctx, hash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("evm: receipt: %w", err)
	}
	return r, nil
}

// L1Fee returns the L1 data fee an OP Stack chain such as Base charged a transaction, from its receipt's l1Fee
// field; it is nil on chains whose receipts carry none.
func (c *Client) L1Fee(ctx context.Context, hash common.Hash) (*big.Int, error) {
	var r struct {
		L1Fee *hexutil.Big `json:"l1Fee"`
	}
	if err := c.rpc.CallContext(ctx, &r, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("evm: receipt l1 fee: %w", err)
	}
	if r.L1Fee == nil {
		return nil, nil
	}
	return r.L1Fee.ToInt(), nil
}

// AddressKey returns the lower-case hex form of an address, the form the database stores.
func AddressKey(a common.Address) string {
	return strings.ToLower(a.Hex())
}
