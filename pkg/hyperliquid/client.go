// Builds the wallet's Hyperliquid client on top of the routing service's client, and posts
// JSON bodies to Hyperliquid's /info and /exchange endpoints, telling apart failures that
// happened before the request was sent from those whose outcome is unknown.

package hyperliquid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/EntrypointLabs/ultrafinance-kit/upstream"
	rhl "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"go.uber.org/zap"
)

// Config is the routing service's Hyperliquid configuration, shared so both services read the same settings.
type Config = rhl.Config

// Client moves USDC inside HyperCore and reads account records for the wallet service.
type Client struct {
	base     string
	mainnet  bool
	http     *http.Client
	signer   signer.EVM
	accounts *rhl.Client
	maxBytes int
	log      *zap.Logger
}

// New builds a Client from the shared Hyperliquid settings, HTTP settings and a signer for the sending accounts.
func New(cfg Config, h venue.HTTP, s signer.EVM, log *zap.Logger) (*Client, error) {
	accounts, err := rhl.New(cfg, h, signer.Unconfigured{}, log)
	if err != nil {
		return nil, err
	}
	base, httpClient, err := h.Client("hyperliquid api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	mainnet, err := cfg.Mainnet()
	if err != nil {
		return nil, err
	}
	return &Client{
		base:     base,
		mainnet:  mainnet,
		http:     httpClient,
		signer:   s,
		accounts: accounts,
		maxBytes: cfg.MaxResponseBytes,
		log:      log.With(zap.String("venue", string(venue.Hyperliquid))),
	}, nil
}

// Mainnet reports whether the client talks to Hyperliquid mainnet rather than testnet.
func (c *Client) Mainnet() bool { return c.mainnet }

// post sends a JSON body to a Hyperliquid path and returns the raw reply, marking failures after sending with afterWrite.
func (c *Client) post(ctx context.Context, path string, body any, afterWrite error) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid %s: encode request: %w", path, err)
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) }})
	u, err := venue.RequestURL(c.base, path, nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid %s: build request", venue.ErrUpstream, path)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Warn("hyperliquid transport failure", zap.String("path", path), zap.Bool("written", wrote.Load()), zap.Error(venue.RedactURLError(err)))
		if wrote.Load() {
			return nil, fmt.Errorf("%w: hyperliquid %s: transport failure after send", afterWrite, path)
		}
		return nil, fmt.Errorf("%w: hyperliquid %s: transport failure", venue.ErrUpstream, path)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.maxBytes)))
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid %s: read response", afterWrite, path)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: hyperliquid %s: status %d: %s", afterWrite, path, resp.StatusCode, truncate(data))
	}
	return data, nil
}

// info asks Hyperliquid's read-only endpoint a question and decodes the answer into out.
func (c *Client) info(ctx context.Context, body map[string]any, out any) error {
	data, err := c.post(upstream.WithIdempotent(ctx), "/info", body, venue.ErrUpstream)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: hyperliquid /info %v: decode response", venue.ErrUpstream, body["type"])
	}
	return nil
}

// exchangeReply is Hyperliquid's answer to an /exchange request.
type exchangeReply struct {
	Status   string          `json:"status"`
	Response json.RawMessage `json:"response"`
}

// exchange posts a signed action and returns an error unless Hyperliquid answered ok.
func (c *Client) exchange(ctx context.Context, body any) error {
	data, err := c.post(ctx, "/exchange", body, venue.ErrUnconfirmed)
	if err != nil {
		return err
	}
	var reply exchangeReply
	if err := json.Unmarshal(data, &reply); err != nil {
		return fmt.Errorf("%w: hyperliquid /exchange: decode response", venue.ErrUnconfirmed)
	}
	if reply.Status != "ok" {
		var msg string
		if json.Unmarshal(reply.Response, &msg) != nil {
			msg = truncate(reply.Response)
		}
		return fmt.Errorf("%w: %s", venue.ErrRejected, msg)
	}
	return nil
}

// truncate shortens a reply body to a size that is safe to put in an error message.
func truncate(b []byte) string {
	const limit = 256
	if len(b) > limit {
		return string(b[:limit]) + "..."
	}
	return string(b)
}
