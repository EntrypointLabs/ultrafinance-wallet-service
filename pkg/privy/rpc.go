// Signing calls. Each one posts to /v1/wallets/{id}/rpc with a method name and
// its params, always with an idempotency key and our authorization signature.
// EVM transactions are signed here and broadcast by the caller, so the nonce
// stays under our control; Hyperliquid actions are EIP-712 typed data.

package privy

import (
	"context"
	"net/http"
	"net/url"
)

// CAIP-2 chain ids for the networks the wallet service signs on.
const (
	CAIP2BaseMainnet     = "eip155:8453"
	CAIP2BaseSepolia     = "eip155:84532"
	CAIP2HyperEVMMainnet = "eip155:999"
	CAIP2HyperEVMTestnet = "eip155:998"
	CAIP2SolanaMainnet   = "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"
	CAIP2SolanaDevnet    = "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1"
)

// RPC method names Privy accepts.
const (
	MethodEthSignTransaction           = "eth_signTransaction"
	MethodEthSendTransaction           = "eth_sendTransaction"
	MethodEthSignTypedDataV4           = "eth_signTypedData_v4"
	MethodSolanaSignTransaction        = "signTransaction"
	MethodSolanaSignAndSendTransaction = "signAndSendTransaction"
)

// EthTransaction is an EVM transaction for Privy to sign; numbers are hex strings or decimal strings.
type EthTransaction struct {
	From                 string `json:"from,omitempty"`
	To                   string `json:"to,omitempty"`
	ChainID              int64  `json:"chain_id,omitempty"`
	Nonce                string `json:"nonce,omitempty"`
	Type                 int    `json:"type,omitempty"`
	GasLimit             string `json:"gas_limit,omitempty"`
	MaxFeePerGas         string `json:"max_fee_per_gas,omitempty"`
	MaxPriorityFeePerGas string `json:"max_priority_fee_per_gas,omitempty"`
	GasPrice             string `json:"gas_price,omitempty"`
	Data                 string `json:"data,omitempty"`
	Value                string `json:"value,omitempty"`
}

// TypedDataField is one named, typed field of an EIP-712 struct.
type TypedDataField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// TypedData is an EIP-712 message for Privy to sign.
type TypedData struct {
	Types       map[string][]TypedDataField `json:"types"`
	PrimaryType string                      `json:"primary_type"`
	Domain      map[string]any              `json:"domain"`
	Message     map[string]any              `json:"message"`
}

// SendResult is what Privy returns after it signs and broadcasts a transaction.
type SendResult struct {
	Hash              string `json:"hash"`
	CAIP2             string `json:"caip2"`
	TransactionID     string `json:"transaction_id,omitempty"`
	ReferenceID       string `json:"reference_id,omitempty"`
	SignedTransaction string `json:"signed_transaction,omitempty"`
}

// rpcBody is the body of every RPC call.
type rpcBody struct {
	Method      string `json:"method"`
	CAIP2       string `json:"caip2,omitempty"`
	Params      any    `json:"params"`
	ReferenceID string `json:"reference_id,omitempty"`
}

// rpcResponse is the envelope Privy wraps every RPC answer in.
type rpcResponse[T any] struct {
	Method string `json:"method"`
	Data   T      `json:"data"`
}

// signedPayload is the data of an answer that returns a signed transaction.
type signedPayload struct {
	SignedTransaction string `json:"signed_transaction"`
	Encoding          string `json:"encoding"`
}

// signaturePayload is the data of an answer that returns a signature.
type signaturePayload struct {
	Signature string `json:"signature"`
	Encoding  string `json:"encoding"`
}

// rpc posts one signing request for a wallet and decodes its data.
func rpc[T any](ctx context.Context, c *Client, walletID, idempotencyKey string, body rpcBody) (T, error) {
	var out rpcResponse[T]
	if err := requireKey(idempotencyKey); err != nil {
		return out.Data, err
	}
	path := "/v1/wallets/" + url.PathEscape(walletID) + "/rpc"
	err := c.do(ctx, request{method: http.MethodPost, path: path, body: body, idempotencyKey: idempotencyKey, signed: true}, &out)
	return out.Data, err
}

// EthSignTransaction signs an EVM transaction and returns it RLP encoded as hex, without sending it.
func (c *Client) EthSignTransaction(ctx context.Context, walletID, idempotencyKey string, tx EthTransaction) (string, error) {
	params := map[string]any{"transaction": tx}
	d, err := rpc[signedPayload](ctx, c, walletID, idempotencyKey, rpcBody{Method: MethodEthSignTransaction, Params: params})
	return d.SignedTransaction, err
}

// EthSendTransaction signs an EVM transaction and has Privy broadcast it on the given chain.
func (c *Client) EthSendTransaction(ctx context.Context, walletID, idempotencyKey, caip2 string, tx EthTransaction) (*SendResult, error) {
	params := map[string]any{"transaction": tx}
	d, err := rpc[SendResult](ctx, c, walletID, idempotencyKey, rpcBody{Method: MethodEthSendTransaction, CAIP2: caip2, Params: params})
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// EthSignTypedDataV4 signs an EIP-712 message, such as a Hyperliquid usdSend, and returns the hex signature.
func (c *Client) EthSignTypedDataV4(ctx context.Context, walletID, idempotencyKey string, td TypedData) (string, error) {
	params := map[string]any{"typed_data": td}
	d, err := rpc[signaturePayload](ctx, c, walletID, idempotencyKey, rpcBody{Method: MethodEthSignTypedDataV4, Params: params})
	return d.Signature, err
}

// SolanaSignTransaction signs a base64 Solana transaction and returns it signed, without sending it.
func (c *Client) SolanaSignTransaction(ctx context.Context, walletID, idempotencyKey, txBase64 string) (string, error) {
	params := map[string]any{"transaction": txBase64, "encoding": "base64"}
	d, err := rpc[signedPayload](ctx, c, walletID, idempotencyKey, rpcBody{Method: MethodSolanaSignTransaction, Params: params})
	return d.SignedTransaction, err
}

// SolanaSignAndSendTransaction signs a base64 Solana transaction and has Privy broadcast it.
func (c *Client) SolanaSignAndSendTransaction(ctx context.Context, walletID, idempotencyKey, caip2, txBase64, referenceID string) (*SendResult, error) {
	params := map[string]any{"transaction": txBase64, "encoding": "base64"}
	body := rpcBody{Method: MethodSolanaSignAndSendTransaction, CAIP2: caip2, Params: params, ReferenceID: referenceID}
	d, err := rpc[SendResult](ctx, c, walletID, idempotencyKey, body)
	if err != nil {
		return nil, err
	}
	return &d, nil
}
