// Package solana is the Solana RPC client: slots, block hashes, signatures for an address, token balances, sending and
// confirming, at the confirmed level by default. Confirm polls the signature status and, once the block hash has
// expired, checks one last time before returning ErrBlockhashExpired.
package solana

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// invalidParamsCode is the RPC error code a node returns for a token account it cannot find.
const invalidParamsCode = -32602

// skippedSlotCodes are the RPC error codes that mean a slot has no block: skipped, or missing from storage.
var skippedSlotCodes = []int{-32007, -32009}

// blockNotAvailableCode is the RPC error code for a slot whose block the node has not stored yet.
const blockNotAvailableCode = -32004

var (
	ErrBlockhashExpired = errors.New("solana: block hash expired before the transaction landed")
	ErrTxFailed         = errors.New("solana: transaction failed on chain")
	ErrSignerAltered    = errors.New("solana: signer changed the transaction message")
	ErrNotSigned        = errors.New("solana: transaction is missing the fee payer signature")
	ErrBlockSkipped     = errors.New("solana: slot has no block")
	ErrBlockNotReady    = errors.New("solana: block not available yet")
	ErrNotFound         = errors.New("solana: not found")
)

// defaultHTTPTimeout is how long one RPC call may take when the config does not say.
const defaultHTTPTimeout = 20 * time.Second

// Config holds the Solana RPC address and the confirmation timing.
type Config struct {
	RPCURL         string        `env:"SOLANA_RPC_URL"`
	Commitment     string        `env:"SOLANA_COMMITMENT" envDefault:"confirmed"`
	PollInterval   time.Duration `env:"SOLANA_POLL_INTERVAL" envDefault:"500ms"`
	ConfirmTimeout time.Duration `env:"SOLANA_CONFIRM_TIMEOUT" envDefault:"90s"`
	HTTPTimeout    time.Duration `env:"SOLANA_HTTP_TIMEOUT" envDefault:"20s"`
}

// Client reads the Solana chain and sends signed transactions.
type Client struct {
	rpc            *rpc.Client
	commitment     rpc.CommitmentType
	pollInterval   time.Duration
	confirmTimeout time.Duration
}

// BlockRef is one block's slot and hash, and its parent's, as the chain cursor needs them.
type BlockRef struct {
	Slot              uint64
	Hash              string
	ParentSlot        uint64
	PreviousBlockhash string
}

// SignatureRef is one transaction that touched an address.
type SignatureRef struct {
	Signature string
	Slot      uint64
	Failed    bool
}

// Blockhash is a recent block hash and the last block height a transaction using it can land at.
type Blockhash struct {
	Hash                 string
	LastValidBlockHeight uint64
}

// New builds a client for the RPC address in the config.
func New(cfg Config) *Client {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	httpClient := pqtls.Client(timeout)
	return NewWithRPC(rpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts(cfg.RPCURL, &jsonrpc.RPCClientOpts{HTTPClient: httpClient})), cfg)
}

// NewWithRPC builds a client around an RPC client that already exists, mainly for tests.
func NewWithRPC(r *rpc.Client, cfg Config) *Client {
	commitment := rpc.CommitmentType(cfg.Commitment)
	if commitment == "" {
		commitment = rpc.CommitmentConfirmed
	}
	poll, timeout := cfg.PollInterval, cfg.ConfirmTimeout
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &Client{rpc: r, commitment: commitment, pollInterval: poll, confirmTimeout: timeout}
}

// Slot returns the newest slot at the client's confirmation level.
func (c *Client) Slot(ctx context.Context) (uint64, error) {
	slot, err := c.rpc.GetSlot(ctx, c.commitment)
	if err != nil {
		return 0, fmt.Errorf("solana: get slot: %w", err)
	}
	return slot, nil
}

// Block returns the hash of the block at a slot and its parent, without its transactions.
func (c *Client) Block(ctx context.Context, slot uint64) (BlockRef, error) {
	maxVersion := uint64(0)
	noRewards := false
	res, err := c.rpc.GetBlockWithOpts(ctx, slot, &rpc.GetBlockOpts{
		TransactionDetails:             rpc.TransactionDetailsNone,
		Rewards:                        &noRewards,
		Commitment:                     c.commitment,
		MaxSupportedTransactionVersion: &maxVersion,
	})
	if err != nil {
		if hasRPCCode(err, skippedSlotCodes...) {
			return BlockRef{}, fmt.Errorf("%w: %d", ErrBlockSkipped, slot)
		}
		if hasRPCCode(err, blockNotAvailableCode) {
			return BlockRef{}, fmt.Errorf("%w: %d", ErrBlockNotReady, slot)
		}
		return BlockRef{}, fmt.Errorf("solana: get block %d: %w", slot, err)
	}
	return BlockRef{Slot: slot, Hash: res.Blockhash.String(), ParentSlot: res.ParentSlot, PreviousBlockhash: res.PreviousBlockhash.String()}, nil
}

// Signatures lists transactions touching an address, newest first, between two signatures when they are given.
func (c *Client) Signatures(ctx context.Context, address, before, until string, limit int) ([]SignatureRef, error) {
	key, err := sol.PublicKeyFromBase58(address)
	if err != nil {
		return nil, fmt.Errorf("solana: address %q: %w", address, err)
	}
	opts := &rpc.GetSignaturesForAddressOpts{Commitment: c.commitment}
	if limit > 0 {
		opts.Limit = &limit
	}
	if before != "" {
		if opts.Before, err = sol.SignatureFromBase58(before); err != nil {
			return nil, fmt.Errorf("solana: before signature: %w", err)
		}
	}
	if until != "" {
		if opts.Until, err = sol.SignatureFromBase58(until); err != nil {
			return nil, fmt.Errorf("solana: until signature: %w", err)
		}
	}
	res, err := c.rpc.GetSignaturesForAddressWithOpts(ctx, key, opts)
	if err != nil {
		return nil, fmt.Errorf("solana: signatures for %s: %w", address, err)
	}
	out := make([]SignatureRef, 0, len(res))
	for _, s := range res {
		out = append(out, SignatureRef{Signature: s.Signature.String(), Slot: s.Slot, Failed: s.Err != nil})
	}
	return out, nil
}

// Transaction fetches one confirmed transaction with its metadata, or ErrNotFound if the node does not have it.
func (c *Client) Transaction(ctx context.Context, signature string) (*rpc.GetTransactionResult, error) {
	sig, err := sol.SignatureFromBase58(signature)
	if err != nil {
		return nil, fmt.Errorf("solana: signature %q: %w", signature, err)
	}
	maxVersion := uint64(0)
	res, err := c.rpc.GetTransaction(ctx, sig, &rpc.GetTransactionOpts{
		Encoding:                       sol.EncodingBase64,
		Commitment:                     c.commitment,
		MaxSupportedTransactionVersion: &maxVersion,
	})
	if errors.Is(err, rpc.ErrNotFound) {
		return nil, fmt.Errorf("%w: transaction %s", ErrNotFound, signature)
	}
	if err != nil {
		return nil, fmt.Errorf("solana: get transaction %s: %w", signature, err)
	}
	return res, nil
}

// FeePayerSpent returns the lamports a confirmed transaction took from its fee payer: the fee plus the rent of any
// account it created, read from the transaction's balances before and after.
func (c *Client) FeePayerSpent(ctx context.Context, signature string) (uint64, error) {
	res, err := c.Transaction(ctx, signature)
	if err != nil {
		return 0, err
	}
	if res.Meta == nil || len(res.Meta.PreBalances) == 0 || len(res.Meta.PostBalances) == 0 {
		return 0, fmt.Errorf("solana: transaction %s has no balances", signature)
	}
	pre, post := res.Meta.PreBalances[0], res.Meta.PostBalances[0]
	if post > pre {
		return 0, nil
	}
	return pre - post, nil
}

// Transfers fetches one transaction and returns the transfers of the given mints inside it.
func (c *Client) Transfers(ctx context.Context, signature string, mints []string) ([]TokenTransfer, error) {
	res, err := c.Transaction(ctx, signature)
	if err != nil {
		return nil, err
	}
	return TokenTransfers(signature, res, mints)
}

// TokenBalance returns the raw balance of one token account, or zero if the account does not exist.
func (c *Client) TokenBalance(ctx context.Context, tokenAccount string) (*big.Int, uint64, error) {
	key, err := sol.PublicKeyFromBase58(tokenAccount)
	if err != nil {
		return nil, 0, fmt.Errorf("solana: token account %q: %w", tokenAccount, err)
	}
	res, err := c.rpc.GetTokenAccountBalance(ctx, key, c.commitment)
	if err != nil {
		if hasRPCCode(err, invalidParamsCode) {
			return new(big.Int), 0, nil
		}
		return nil, 0, fmt.Errorf("solana: token balance %s: %w", tokenAccount, err)
	}
	amount, ok := new(big.Int).SetString(res.Value.Amount, 10)
	if !ok {
		return nil, 0, fmt.Errorf("solana: token balance %s: bad amount %q", tokenAccount, res.Value.Amount)
	}
	return amount, res.Context.Slot, nil
}

// Lamports returns the SOL an address holds, in lamports; an address never funded holds zero.
func (c *Client) Lamports(ctx context.Context, address string) (uint64, error) {
	key, err := sol.PublicKeyFromBase58(address)
	if err != nil {
		return 0, fmt.Errorf("solana: address %q: %w", address, err)
	}
	res, err := c.rpc.GetBalance(ctx, key, c.commitment)
	if err != nil {
		return 0, fmt.Errorf("solana: balance %s: %w", address, err)
	}
	return res.Value, nil
}

// AccountData returns the raw data of an account, or nil if it does not exist.
func (c *Client) AccountData(ctx context.Context, address string) ([]byte, error) {
	key, err := sol.PublicKeyFromBase58(address)
	if err != nil {
		return nil, fmt.Errorf("solana: address %q: %w", address, err)
	}
	res, err := c.rpc.GetAccountInfoWithOpts(ctx, key, &rpc.GetAccountInfoOpts{Encoding: sol.EncodingBase64, Commitment: c.commitment})
	if errors.Is(err, rpc.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("solana: account %s: %w", address, err)
	}
	return res.Value.Data.GetBinary(), nil
}

// LatestBlockhash returns the newest block hash to build a transaction with.
func (c *Client) LatestBlockhash(ctx context.Context) (Blockhash, error) {
	res, err := c.rpc.GetLatestBlockhash(ctx, c.commitment)
	if err != nil {
		return Blockhash{}, fmt.Errorf("solana: latest block hash: %w", err)
	}
	return Blockhash{Hash: res.Value.Blockhash.String(), LastValidBlockHeight: res.Value.LastValidBlockHeight}, nil
}

// Send broadcasts a signed transaction with the node's pre-send checks and returns its signature.
func (c *Client) Send(ctx context.Context, signed *sol.Transaction) (string, error) {
	sig, err := c.rpc.SendTransactionWithOpts(ctx, signed, rpc.TransactionOpts{PreflightCommitment: c.commitment})
	if err != nil {
		return "", fmt.Errorf("solana: send transaction: %w", err)
	}
	return sig.String(), nil
}

// Confirm waits until a sent transaction is confirmed, fails, its block hash expires or the timeout passes.
func (c *Client) Confirm(ctx context.Context, signature string, lastValidBlockHeight uint64) error {
	sig, err := sol.SignatureFromBase58(signature)
	if err != nil {
		return fmt.Errorf("solana: signature %q: %w", signature, err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.confirmTimeout)
	defer cancel()
	tick := time.NewTicker(c.pollInterval)
	defer tick.Stop()
	for {
		done, err := c.settled(ctx, sig)
		if done || err != nil {
			return err
		}
		height, err := c.rpc.GetBlockHeight(ctx, c.commitment)
		if err == nil && height > lastValidBlockHeight {
			if done, err := c.settled(ctx, sig); done || err != nil {
				return err
			}
			return fmt.Errorf("%w: %s", ErrBlockhashExpired, signature)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("solana: %s not confirmed: %w", signature, ctx.Err())
		case <-tick.C:
		}
	}
}

// settled checks once whether a transaction has landed, returning an error if it failed on chain.
func (c *Client) settled(ctx context.Context, sig sol.Signature) (bool, error) {
	res, err := c.rpc.GetSignatureStatuses(ctx, true, sig)
	if err != nil || res == nil || len(res.Value) == 0 || res.Value[0] == nil {
		return false, nil
	}
	st := res.Value[0]
	if st.Err != nil {
		return true, fmt.Errorf("%w: %s: %v", ErrTxFailed, sig, st.Err)
	}
	switch st.ConfirmationStatus {
	case rpc.ConfirmationStatusConfirmed, rpc.ConfirmationStatusFinalized:
		return true, nil
	}
	return false, nil
}

// hasRPCCode reports whether an error is a JSON-RPC error with one of the given codes.
func hasRPCCode(err error, codes ...int) bool {
	var rerr *jsonrpc.RPCError
	if !errors.As(err, &rerr) {
		return false
	}
	return slices.Contains(codes, rerr.Code)
}
