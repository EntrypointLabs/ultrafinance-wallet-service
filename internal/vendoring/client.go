// Package vendoring reads a business's prediction venue switches from vendoring's GET
// /internal/v1/apps/{app_id}/prediction-venues with this service's own token. Answers are kept briefly and failed reads
// never, so the caller refuses the buy and the next asks again. A venue the reply does not name is off.
package vendoring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxReplyBytes is the largest reply read from vendoring.
const maxReplyBytes = 1 << 20

var ErrUnexpectedReply = errors.New("vendoring: unexpected reply")

// Client reads prediction venue switches from the vendoring service and keeps each app's for the cache time.
type Client struct {
	base string
	http *http.Client
	ttl  time.Duration
	now  func() time.Time

	mu   sync.Mutex
	apps map[int]switches
}

// switches is one app's venue switches and when they were read.
type switches struct {
	on map[string]bool
	at time.Time
}

// venuesReply is vendoring's answer: every prediction venue it knows and whether the app has it on.
type venuesReply struct {
	Items []struct {
		Venue   string `json:"venue"`
		Enabled bool   `json:"enabled"`
	} `json:"items"`
}

// New returns a client for vendoring at baseURL that sends through h, which must add the service token, keeping answers for ttl.
func New(baseURL string, h *http.Client, ttl time.Duration) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), http: h, ttl: ttl, now: time.Now, apps: map[int]switches{}}
}

// Enabled reports whether the app has the prediction venue switched on.
func (c *Client) Enabled(ctx context.Context, appID int, venue string) (bool, error) {
	on, err := c.switchesOf(ctx, appID)
	if err != nil {
		return false, err
	}
	return on[venue], nil
}

// switchesOf returns the app's switches, reading them again once the kept ones are older than the cache time.
func (c *Client) switchesOf(ctx context.Context, appID int) (map[string]bool, error) {
	c.mu.Lock()
	kept, ok := c.apps[appID]
	c.mu.Unlock()
	if ok && c.now().Sub(kept.at) < c.ttl {
		return kept.on, nil
	}
	on, err := c.read(ctx, appID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.apps[appID] = switches{on: on, at: c.now()}
	c.mu.Unlock()
	return on, nil
}

// read asks vendoring for the app's switches.
func (c *Client) read(ctx context.Context, appID int) (map[string]bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/internal/v1/apps/"+strconv.Itoa(appID)+"/prediction-venues", nil)
	if err != nil {
		return nil, fmt.Errorf("vendoring: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vendoring: read prediction venues: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReplyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("vendoring: read prediction venues: %w", err)
	}
	if res.StatusCode != http.StatusOK || len(body) > maxReplyBytes {
		return nil, fmt.Errorf("%w: prediction venues answered %d", ErrUnexpectedReply, res.StatusCode)
	}
	var reply venuesReply
	if err := json.Unmarshal(body, &reply); err != nil || reply.Items == nil {
		return nil, fmt.Errorf("%w: prediction venues reply is not a list", ErrUnexpectedReply)
	}
	on := make(map[string]bool, len(reply.Items))
	for _, item := range reply.Items {
		on[item.Venue] = item.Enabled
	}
	return on, nil
}
