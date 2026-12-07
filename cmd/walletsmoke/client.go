// A small JSON client for the wallet service: it adds the API key or staff token, the Idempotency-Key on
// writes, and turns any reply that is not 2xx into an error carrying the status and body.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxReplyBytes caps how much of a reply body is read.
const maxReplyBytes = 4 << 20

// auth says which credential a request carries.
type auth int

// The two credentials the tool can send.
const (
	asBusiness auth = iota
	asStaff
)

// client sends requests to one wallet service.
type client struct {
	base       string
	apiKey     string
	staffToken string
	http       *http.Client
}

// statusError is a reply whose status was not 2xx.
type statusError struct {
	Method string
	Path   string
	Status int
	Body   string
}

// Error describes the failed request and what the service said.
func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s answered %d: %s", e.Method, e.Path, e.Status, strings.TrimSpace(e.Body))
}

// do sends one request and decodes a 2xx JSON reply into out, which may be nil.
func (c *client) do(ctx context.Context, who auth, method, path, idemKey string, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	switch who {
	case asStaff:
		req.Header.Set("Authorization", "Bearer "+c.staffToken)
	default:
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return fmt.Errorf("read %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &statusError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return nil
}
