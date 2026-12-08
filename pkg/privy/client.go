// Package privy is the HTTP client for Privy. Every call goes through do, which adds basic auth, the privy-app-id and
// idempotency headers, signs the request with our authorization keys when Privy needs the owner's approval, and turns
// non-2xx answers into APIError values.
package privy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// DefaultBaseURL is the address of Privy's production REST API.
const DefaultBaseURL = "https://api.privy.io"

// Header names Privy reads on every request.
const (
	headerAppID          = "privy-app-id"
	headerIdempotencyKey = "privy-idempotency-key"
	headerAuthSignature  = "privy-authorization-signature"
	headerRequestExpiry  = "privy-request-expiry"
)

// Config holds what the client needs to reach Privy and sign for our wallets.
type Config struct {
	AppID             string
	AppSecret         string
	BaseURL           string
	HTTPClient        *http.Client
	AuthorizationKeys []Signer
	RequestExpiry     time.Duration
	Now               func() time.Time
}

// Client sends requests to Privy's server wallet API.
type Client struct {
	appID     string
	appSecret string
	baseURL   string
	http      *http.Client
	keys      []Signer
	expiry    time.Duration
	now       func() time.Time
}

// New checks the config and returns a client ready to call Privy.
func New(cfg Config) (*Client, error) {
	if cfg.AppID == "" || cfg.AppSecret == "" {
		return nil, fmt.Errorf("%w: app id and app secret are required", ErrInvalidConfig)
	}
	c := &Client{
		appID:     cfg.AppID,
		appSecret: cfg.AppSecret,
		baseURL:   strings.TrimRight(cfg.BaseURL, "/"),
		http:      cfg.HTTPClient,
		keys:      cfg.AuthorizationKeys,
		expiry:    cfg.RequestExpiry,
		now:       cfg.Now,
	}
	if c.baseURL == "" {
		c.baseURL = DefaultBaseURL
	}
	if c.http == nil {
		c.http = pqtls.Client(30 * time.Second)
	}
	if c.expiry == 0 {
		c.expiry = 5 * time.Minute
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// request describes one call to Privy before it is sent.
type request struct {
	method         string
	path           string
	query          url.Values
	body           any
	idempotencyKey string
	signed         bool
}

// do sends one request to Privy and decodes a successful answer into out.
func (c *Client) do(ctx context.Context, r request, out any) error {
	fullURL := c.baseURL + r.path
	if len(r.query) > 0 {
		fullURL += "?" + r.query.Encode()
	}
	var raw []byte
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return fmt.Errorf("privy: encode request: %w", err)
		}
		raw = b
	}
	req, err := http.NewRequestWithContext(ctx, r.method, fullURL, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("privy: build request: %w", err)
	}
	privyHeaders := map[string]string{headerAppID: c.appID}
	if r.idempotencyKey != "" {
		privyHeaders[headerIdempotencyKey] = r.idempotencyKey
	}
	if r.signed && len(c.keys) > 0 {
		privyHeaders[headerRequestExpiry] = strconv.FormatInt(c.now().Add(c.expiry).UnixMilli(), 10)
		sig, err := c.sign(ctx, r.method, fullURL, raw, privyHeaders)
		if err != nil {
			return err
		}
		req.Header.Set(headerAuthSignature, sig)
	}
	for k, v := range privyHeaders {
		req.Header.Set(k, v)
	}
	req.SetBasicAuth(c.appID, c.appSecret)
	req.Header.Set("Accept", "application/json")
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("privy: %s %s: %w", r.method, r.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("privy: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(resp.StatusCode, body)
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("privy: decode response: %w", err)
	}
	return nil
}

// sign builds the signature payload for a request and signs it with every configured key.
func (c *Client) sign(ctx context.Context, method, fullURL string, body []byte, headers map[string]string) (string, error) {
	payload, err := SignaturePayload(method, fullURL, body, headers)
	if err != nil {
		return "", err
	}
	sigs := make([]string, 0, len(c.keys))
	for _, k := range c.keys {
		s, err := k.Sign(ctx, payload)
		if err != nil {
			return "", fmt.Errorf("privy: sign request: %w", err)
		}
		sigs = append(sigs, s)
	}
	return strings.Join(sigs, ","), nil
}

// parseAPIError turns a failed answer into an APIError, reading Privy's code and message when present.
func parseAPIError(status int, body []byte) error {
	e := &APIError{StatusCode: status, Body: strings.TrimSpace(string(body))}
	var shape struct {
		Error   any    `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &shape) == nil {
		e.Code = shape.Code
		e.Message = shape.Message
		switch v := shape.Error.(type) {
		case string:
			if e.Message == "" {
				e.Message = v
			}
		case map[string]any:
			if s, ok := v["code"].(string); ok && e.Code == "" {
				e.Code = s
			}
			if s, ok := v["message"].(string); ok && e.Message == "" {
				e.Message = s
			}
		}
	}
	return e
}

// requireKey fails when an idempotency key is missing.
func requireKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return ErrMissingIdempotencyKey
	}
	return nil
}
