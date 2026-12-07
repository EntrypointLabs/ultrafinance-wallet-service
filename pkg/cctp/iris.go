// Talks to Circle's Iris API over plain HTTP: route fees, the remaining fast
// transfer allowance, the messages and attestation of a burn looked up by source
// domain and transaction hash, and re-attestation of an expired fast burn.

package cctp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// AttestationStatus is Iris's state for one message.
type AttestationStatus string

// DelayReason is why Iris has not yet attested a fast transfer.
type DelayReason string

const (
	StatusComplete             AttestationStatus = "complete"
	StatusPendingConfirmations AttestationStatus = "pending_confirmations"
	StatusNotFound             AttestationStatus = "not_found"
)

const (
	DelayInsufficientFee       DelayReason = "insufficient_fee"
	DelayAmountAboveMax        DelayReason = "amount_above_max"
	DelayInsufficientAllowance DelayReason = "insufficient_allowance_available"
)

// ForwardState is the Forwarding Service's progress on the destination mint; Circle documents PENDING and COMPLETE.
type ForwardState string

const (
	ForwardPending  ForwardState = "PENDING"
	ForwardComplete ForwardState = "COMPLETE"
)

// ErrNotFound means Iris has no record of the nonce or transaction asked about.
var ErrNotFound = errors.New("cctp: iris has no such message")

// ErrRateLimited means Iris answered 429; callers should back off before polling again.
var ErrRateLimited = errors.New("cctp: iris rate limit reached")

// Client calls the Iris API of one network.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// ForwardFee is the Circle forwarder's gas and service fee in USDC base units at three gas estimates.
type ForwardFee struct {
	Low    int64 `json:"low"`
	Medium int64 `json:"medium"`
	Med    int64 `json:"med"`
	High   int64 `json:"high"`
}

// RouteFee is the fee Iris quotes for one finality threshold on a route.
type RouteFee struct {
	FinalityThreshold Finality    `json:"finalityThreshold"`
	MinimumFeeBps     float64     `json:"minimumFee"`
	ForwardFee        *ForwardFee `json:"forwardFee"`
}

// FeeQuery says which route to quote and whether to include forwarding into HyperCore.
type FeeQuery struct {
	Source           Domain
	Destination      Domain
	Forward          bool
	HyperCoreDeposit bool
}

// IrisMessage is one message of a burn as Iris reports it.
type IrisMessage struct {
	Message               string            `json:"message"`
	EventNonce            string            `json:"eventNonce"`
	Attestation           string            `json:"attestation"`
	Status                AttestationStatus `json:"status"`
	DelayReason           DelayReason       `json:"delayReason"`
	CCTPVersion           int               `json:"cctpVersion"`
	ForwardState          ForwardState      `json:"forwardState"`
	ForwardTxHash         string            `json:"forwardTxHash"`
	DestinationMintTxHash string            `json:"destinationMintTxHash"`
}

// FastAllowance is how much USDC Circle can still fast transfer, in base units, and when Iris last updated it.
type FastAllowance struct {
	Amount      *big.Int
	LastUpdated time.Time
}

// allowanceResponse is the body of GET /v2/fastBurn/USDC/allowance; allowance is whole USDC with up to 6 decimals.
type allowanceResponse struct {
	Allowance   json.Number `json:"allowance"`
	LastUpdated time.Time   `json:"lastUpdated"`
}

// reattestResponse is the body of POST /v2/reattest/{nonce}.
type reattestResponse struct {
	Message string `json:"message"`
	Nonce   string `json:"nonce"`
}

// irisMessagesResponse is the body of GET /v2/messages/{sourceDomainId}.
type irisMessagesResponse struct {
	Messages []IrisMessage `json:"messages"`
}

// NewClient returns an Iris client for baseURL; apiKey may be empty and httpClient nil.
func NewClient(baseURL, apiKey string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = pqtls.Client(15 * time.Second)
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, http: httpClient}
}

// MediumUnits returns the medium forwarding estimate, whichever field name Iris used.
func (f *ForwardFee) MediumUnits() *big.Int {
	if f == nil {
		return big.NewInt(0)
	}
	if f.Medium != 0 {
		return big.NewInt(f.Medium)
	}
	return big.NewInt(f.Med)
}

// Fees returns the fast and standard fees for a route.
func (c *Client) Fees(ctx context.Context, q FeeQuery) ([]RouteFee, error) {
	v := url.Values{}
	if q.Forward {
		v.Set("forward", "true")
	}
	if q.HyperCoreDeposit {
		v.Set("hyperCoreDeposit", "true")
	}
	path := fmt.Sprintf("/v2/burn/USDC/fees/%d/%d", q.Source, q.Destination)
	var out []RouteFee
	if _, err := c.do(ctx, http.MethodGet, path, v, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FeeFor picks the quote for one finality threshold out of a fee list.
func FeeFor(fees []RouteFee, f Finality) (RouteFee, bool) {
	for _, fee := range fees {
		if fee.FinalityThreshold == f {
			return fee, true
		}
	}
	return RouteFee{}, false
}

// FastBurnAllowance returns the fast transfer allowance Circle has left; a burn above it waits for standard finality.
func (c *Client) FastBurnAllowance(ctx context.Context) (FastAllowance, error) {
	var out allowanceResponse
	if _, err := c.do(ctx, http.MethodGet, "/v2/fastBurn/USDC/allowance", nil, &out); err != nil {
		return FastAllowance{}, err
	}
	amount, err := usdcUnits(out.Allowance.String())
	if err != nil {
		return FastAllowance{}, err
	}
	return FastAllowance{Amount: amount, LastUpdated: out.LastUpdated}, nil
}

// Reattest asks Iris to sign an expired or pre-finality message again; poll Messages for the new attestation afterwards.
func (c *Client) Reattest(ctx context.Context, eventNonce string) error {
	if eventNonce == "" {
		return errors.New("cctp: event nonce is required")
	}
	var out reattestResponse
	status, err := c.do(ctx, http.MethodPost, "/v2/reattest/"+url.PathEscape(eventNonce), nil, &out)
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	return err
}

// Forwarded reports whether Circle's Forwarding Service has completed the destination mint.
func (m IrisMessage) Forwarded() bool {
	return m.ForwardState == ForwardComplete
}

// Messages returns the messages of a burn transaction, or StatusNotFound when Iris has not seen it yet.
func (c *Client) Messages(ctx context.Context, source Domain, txHash string) ([]IrisMessage, AttestationStatus, error) {
	var out irisMessagesResponse
	status, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/v2/messages/%d", source), url.Values{"transactionHash": {txHash}}, &out)
	if status == http.StatusNotFound {
		return nil, StatusNotFound, nil
	}
	if err != nil {
		return nil, "", err
	}
	for _, m := range out.Messages {
		if m.Status != StatusComplete {
			return out.Messages, StatusPendingConfirmations, nil
		}
	}
	return out.Messages, StatusComplete, nil
}

// WaitForAttestation polls every interval until all messages of the burn are attested or ctx ends.
func (c *Client) WaitForAttestation(ctx context.Context, source Domain, txHash string, interval time.Duration) ([]IrisMessage, error) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		msgs, status, err := c.Messages(ctx, source, txHash)
		if err != nil && !errors.Is(err, ErrRateLimited) {
			return nil, err
		}
		if status == StatusComplete && len(msgs) > 0 {
			return msgs, nil
		}
		select {
		case <-ctx.Done():
			return msgs, ctx.Err()
		case <-t.C:
		}
	}
}

// Bytes returns the decoded message and attestation, failing while either is still pending.
func (m IrisMessage) Bytes() ([]byte, []byte, error) {
	if m.Status != StatusComplete {
		return nil, nil, fmt.Errorf("cctp: message not attested: %s", m.Status)
	}
	msg, err := hexutil.Decode(m.Message)
	if err != nil {
		return nil, nil, fmt.Errorf("cctp: message hex: %w", err)
	}
	att, err := hexutil.Decode(m.Attestation)
	if err != nil {
		return nil, nil, fmt.Errorf("cctp: attestation hex: %w", err)
	}
	return msg, att, nil
}

// usdcUnits turns a whole-USDC decimal string with up to 6 decimals into base units, without floats.
func usdcUnits(s string) (*big.Int, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 6 || strings.HasPrefix(whole, "-") {
		return nil, fmt.Errorf("cctp: bad USDC amount %q", s)
	}
	units, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", 6-len(frac)), 10)
	if !ok {
		return nil, fmt.Errorf("cctp: bad USDC amount %q", s)
	}
	return units, nil
}

// do sends one request with no body and decodes a JSON reply into out, returning the HTTP status.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, out any) (int, error) {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cctp: iris %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return resp.StatusCode, ErrRateLimited
	case resp.StatusCode != http.StatusOK:
		return resp.StatusCode, fmt.Errorf("cctp: iris %s: status %s: %s", path, strconv.Itoa(resp.StatusCode), strings.TrimSpace(string(body)))
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("cctp: iris %s: decode: %w", path, err)
	}
	return resp.StatusCode, nil
}
