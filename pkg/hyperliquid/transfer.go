// Builds Hyperliquid's user-signed actions (usdSend, spotSend, withdraw3, sendAsset, sendToEvmWithData)
// as EIP-712 typed data, has the sending account sign them, and submits them to /exchange.
// Build and Submit are separate so the caller can store the nonce before anything is sent.

package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	sol "github.com/gagliardetto/solana-go"
)

// These are the EIP-712 domain values and signing chain ids Hyperliquid accepts for user-signed actions.
const (
	signDomainName        = "HyperliquidSignTransaction"
	signDomainVersion     = "1"
	MainnetSignatureChain = "0xa4b1"
	TestnetSignatureChain = "0x66eee"
)

// field is one named, typed field of an EIP-712 struct.
type field struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// domainFields lists the fields of the EIP-712 domain Hyperliquid signs under.
var domainFields = []field{
	{Name: "name", Type: "string"},
	{Name: "version", Type: "string"},
	{Name: "chainId", Type: "uint256"},
	{Name: "verifyingContract", Type: "address"},
}

// actionSpec describes one user-signed action: its type name, its EIP-712 primary type and its signed fields.
type actionSpec struct {
	actionType  string
	primaryType string
	fields      []field
	nonceField  string
}

// The specs below match the field lists in Hyperliquid's own SDK for each user-signed action.
var (
	usdSendSpec = actionSpec{"usdSend", "HyperliquidTransaction:UsdSend", []field{
		{"hyperliquidChain", "string"}, {"destination", "string"}, {"amount", "string"}, {"time", "uint64"},
	}, "time"}
	spotSendSpec = actionSpec{"spotSend", "HyperliquidTransaction:SpotSend", []field{
		{"hyperliquidChain", "string"}, {"destination", "string"}, {"token", "string"}, {"amount", "string"}, {"time", "uint64"},
	}, "time"}
	withdrawSpec = actionSpec{"withdraw3", "HyperliquidTransaction:Withdraw", []field{
		{"hyperliquidChain", "string"}, {"destination", "string"}, {"amount", "string"}, {"time", "uint64"},
	}, "time"}
	sendAssetSpec = actionSpec{"sendAsset", "HyperliquidTransaction:SendAsset", []field{
		{"hyperliquidChain", "string"},
		{"destination", "string"},
		{"sourceDex", "string"},
		{"destinationDex", "string"},
		{"token", "string"},
		{"amount", "string"},
		{"fromSubAccount", "string"},
		{"nonce", "uint64"},
	}, "nonce"}
	sendToEvmSpec = actionSpec{"sendToEvmWithData", "HyperliquidTransaction:SendToEvmWithData", []field{
		{"hyperliquidChain", "string"},
		{"token", "string"},
		{"amount", "string"},
		{"sourceDex", "string"},
		{"destinationRecipient", "string"},
		{"addressEncoding", "string"},
		{"destinationChainId", "uint32"},
		{"gasLimit", "uint64"},
		{"data", "bytes"},
		{"nonce", "uint64"},
	}, "nonce"}
)

// Action is a user-signed Hyperliquid action ready to be signed by Signer and then submitted.
type Action struct {
	Signer  string
	Nonce   int64
	spec    actionSpec
	values  map[string]any
	chainID string
}

// Signature is a signature split into the r, s and v parts Hyperliquid expects.
type Signature struct {
	R string `json:"r"`
	S string `json:"s"`
	V int    `json:"v"`
}

// UsdSend builds a transfer of perp-side USDC from one HyperCore account to another; amount is in whole USDC, such as "12.5".
func (c *Client) UsdSend(from, destination, amount string, nonce int64) (Action, error) {
	return c.build(usdSendSpec, from, nonce, map[string]any{"destination": destination, "amount": amount})
}

// SpotSend builds a transfer of a spot token, named as "USDC:0x<token id>", from one HyperCore account to another.
func (c *Client) SpotSend(from, destination, token, amount string, nonce int64) (Action, error) {
	if token == "" {
		return Action{}, fmt.Errorf("%w: spot token is required", venue.ErrInvalidOrder)
	}
	return c.build(spotSendSpec, from, nonce, map[string]any{"destination": destination, "token": token, "amount": amount})
}

// Withdraw builds a withdrawal of USDC from HyperCore through Hyperliquid's own bridge to destination on Arbitrum.
func (c *Client) Withdraw(from, destination, amount string, nonce int64) (Action, error) {
	return c.build(withdrawSpec, from, nonce, map[string]any{"destination": destination, "amount": amount})
}

// SendAssetRequest says what to move with sendAsset, which can also cross between the spot and perp balances or out to HyperEVM.
type SendAssetRequest struct {
	From           string
	Destination    string
	SourceDex      string
	DestinationDex string
	Token          string
	Amount         string
	FromSubAccount string
	Nonce          int64
}

// SendAsset builds a sendAsset action, used to move USDC to a system address such as HyperEVM or CCTP.
func (c *Client) SendAsset(r SendAssetRequest) (Action, error) {
	if r.Token == "" {
		return Action{}, fmt.Errorf("%w: send asset token is required", venue.ErrInvalidOrder)
	}
	return c.build(sendAssetSpec, r.From, r.Nonce, map[string]any{
		"destination": r.Destination, "sourceDex": r.SourceDex, "destinationDex": r.DestinationDex,
		"token": r.Token, "amount": r.Amount, "fromSubAccount": r.FromSubAccount,
	})
}

// Address encodings sendToEvmWithData accepts for the destination recipient.
const (
	EncodingHex    = "hex"
	EncodingBase58 = "base58"
)

// SourceDexPerp and SourceDexSpot pick which HyperCore balance a sendToEvmWithData withdrawal is taken from.
const (
	SourceDexPerp = ""
	SourceDexSpot = "spot"
)

// SendToEvmRequest says what to withdraw out of HyperCore through Circle CCTP and where it should land.
type SendToEvmRequest struct {
	From              string
	Amount            string
	SourceDex         string
	Recipient         string
	Encoding          string
	DestinationDomain uint32
	GasLimit          uint64
	HookData          string
	Nonce             int64
}

// SendToEvmWithData builds the CCTP withdrawal out of HyperCore; an empty HookData sends "0x", which turns on Circle's forwarding.
func (c *Client) SendToEvmWithData(r SendToEvmRequest) (Action, error) {
	if r.SourceDex != SourceDexPerp && r.SourceDex != SourceDexSpot {
		return Action{}, fmt.Errorf("%w: source dex must be perp or spot", venue.ErrInvalidOrder)
	}
	if r.GasLimit == 0 {
		return Action{}, fmt.Errorf("%w: gas limit is required", venue.ErrInvalidOrder)
	}
	recipient, err := withdrawRecipient(r.Recipient, r.Encoding)
	if err != nil {
		return Action{}, err
	}
	data := r.HookData
	if data == "" {
		data = "0x"
	}
	if _, err := hexutil.Decode(data); err != nil && data != "0x" {
		return Action{}, fmt.Errorf("%w: hook data must be 0x-prefixed hex", venue.ErrInvalidOrder)
	}
	return c.build(sendToEvmSpec, r.From, r.Nonce, map[string]any{
		"token": "USDC", "amount": r.Amount, "sourceDex": r.SourceDex, "destinationRecipient": recipient,
		"addressEncoding": r.Encoding, "destinationChainId": r.DestinationDomain, "gasLimit": r.GasLimit, "data": data,
	})
}

// withdrawRecipient checks the recipient against its encoding and lowercases an EVM address.
func withdrawRecipient(recipient, encoding string) (string, error) {
	switch encoding {
	case EncodingHex:
		if !common.IsHexAddress(recipient) {
			return "", fmt.Errorf("%w: recipient is not an EVM address", venue.ErrInvalidOrder)
		}
		return strings.ToLower(recipient), nil
	case EncodingBase58:
		if _, err := sol.PublicKeyFromBase58(recipient); err != nil {
			return "", fmt.Errorf("%w: recipient is not a Solana address", venue.ErrInvalidOrder)
		}
		return recipient, nil
	default:
		return "", fmt.Errorf("%w: address encoding must be hex or base58", venue.ErrInvalidOrder)
	}
}

// build checks the common inputs and assembles an Action from a spec and its values.
func (c *Client) build(spec actionSpec, from string, nonce int64, values map[string]any) (Action, error) {
	if !common.IsHexAddress(from) {
		return Action{}, fmt.Errorf("%w: sender is not an address", venue.ErrInvalidOrder)
	}
	if nonce <= 0 {
		return Action{}, fmt.Errorf("%w: nonce must be a positive millisecond time", venue.ErrInvalidOrder)
	}
	if d, ok := values["destination"].(string); ok {
		if !common.IsHexAddress(d) {
			return Action{}, fmt.Errorf("%w: destination is not an address", venue.ErrInvalidOrder)
		}
		values["destination"] = strings.ToLower(d)
	}
	if a, ok := values["amount"].(string); ok {
		if !positiveDecimal(a) {
			return Action{}, fmt.Errorf("%w: amount must be a plain positive number", venue.ErrInvalidOrder)
		}
	}
	chain := "Testnet"
	chainID := TestnetSignatureChain
	if c.mainnet {
		chain, chainID = "Mainnet", MainnetSignatureChain
	}
	values["hyperliquidChain"] = chain
	values[spec.nonceField] = nonce
	return Action{Signer: strings.ToLower(from), Nonce: nonce, spec: spec, values: values, chainID: chainID}, nil
}

// Body returns the action as Hyperliquid expects it inside an /exchange request.
func (a Action) Body() map[string]any {
	body := map[string]any{"type": a.spec.actionType, "signatureChainId": a.chainID}
	for k, v := range a.values {
		body[k] = v
	}
	return body
}

// TypedData returns the EIP-712 message the sending account must sign, in the JSON form eth_signTypedData_v4 takes.
func (a Action) TypedData() ([]byte, error) {
	chainID, ok := new(big.Int).SetString(strings.TrimPrefix(a.chainID, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("hyperliquid: bad signature chain id %s", a.chainID)
	}
	message := make(map[string]any, len(a.spec.fields))
	for _, f := range a.spec.fields {
		message[f.Name] = a.values[f.Name]
	}
	return json.Marshal(map[string]any{
		"types":       map[string][]field{"EIP712Domain": domainFields, a.spec.primaryType: a.spec.fields},
		"primaryType": a.spec.primaryType,
		"domain": map[string]any{
			"name":              signDomainName,
			"version":           signDomainVersion,
			"chainId":           chainID.Int64(),
			"verifyingContract": common.Address{}.Hex(),
		},
		"message": message,
	})
}

// SplitSignature breaks a 65-byte signature into the r, s and v parts Hyperliquid expects.
func SplitSignature(sig []byte) (Signature, error) {
	if len(sig) != 65 {
		return Signature{}, fmt.Errorf("hyperliquid: signature must be 65 bytes, got %d", len(sig))
	}
	v := int(sig[64])
	if v < 27 {
		v += 27
	}
	return Signature{R: hexutil.Encode(sig[:32]), S: hexutil.Encode(sig[32:64]), V: v}, nil
}

// Sign has the sending account sign the action through the client's signer.
func (c *Client) Sign(ctx context.Context, a Action) (Signature, error) {
	payload, err := a.TypedData()
	if err != nil {
		return Signature{}, err
	}
	sig, err := c.signer.SignTypedData(ctx, a.Signer, payload)
	if err != nil {
		return Signature{}, err
	}
	return SplitSignature(sig)
}

// Submit posts a signed action to /exchange; venue.ErrUnconfirmed means it may have gone through and must be checked before any retry with a new nonce.
func (c *Client) Submit(ctx context.Context, a Action, sig Signature) error {
	return c.exchange(ctx, map[string]any{"action": a.Body(), "nonce": a.Nonce, "signature": sig})
}

// SignAndSubmit signs an action through the client's signer and submits it.
func (c *Client) SignAndSubmit(ctx context.Context, a Action) error {
	sig, err := c.Sign(ctx, a)
	if err != nil {
		return err
	}
	return c.Submit(ctx, a, sig)
}

// positiveDecimal reports whether s is a plain decimal number, such as "12.5", that is above zero.
func positiveDecimal(s string) bool {
	if s == "" || strings.Trim(s, "0123456789.") != "" || strings.Count(s, ".") > 1 || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") {
		return false
	}
	r, ok := new(big.Rat).SetString(s)
	return ok && r.Sign() > 0
}
