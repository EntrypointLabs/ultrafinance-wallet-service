// Key quorum calls. A key quorum is a set of P-256 keys or users with a
// threshold; it can own wallets and policies. Kept for completeness: our tills
// and customer wallets are owned by a single server key.

package privy

import (
	"context"
	"net/http"
	"net/url"
)

// KeyQuorumInput is the body of a key quorum create call.
type KeyQuorumInput struct {
	DisplayName            string   `json:"display_name,omitempty"`
	PublicKeys             []string `json:"public_keys,omitempty"`
	UserIDs                []string `json:"user_ids,omitempty"`
	KeyQuorumIDs           []string `json:"key_quorum_ids,omitempty"`
	AuthorizationThreshold int      `json:"authorization_threshold,omitempty"`
}

// AuthorizationKey is one public key that belongs to a key quorum.
type AuthorizationKey struct {
	PublicKey   string  `json:"public_key"`
	DisplayName *string `json:"display_name"`
}

// KeyQuorum is a key quorum as Privy returns it.
type KeyQuorum struct {
	ID                     string             `json:"id"`
	DisplayName            *string            `json:"display_name"`
	AuthorizationThreshold *int               `json:"authorization_threshold"`
	AuthorizationKeys      []AuthorizationKey `json:"authorization_keys"`
	UserIDs                []string           `json:"user_ids"`
	KeyQuorumIDs           []string           `json:"key_quorum_ids,omitempty"`
}

// CreateKeyQuorum creates a key quorum from public keys, users or other quorums.
func (c *Client) CreateKeyQuorum(ctx context.Context, in KeyQuorumInput) (*KeyQuorum, error) {
	var q KeyQuorum
	if err := c.do(ctx, request{method: http.MethodPost, path: "/v1/key_quorums", body: in}, &q); err != nil {
		return nil, err
	}
	return &q, nil
}

// GetKeyQuorum reads one key quorum by its id.
func (c *Client) GetKeyQuorum(ctx context.Context, keyQuorumID string) (*KeyQuorum, error) {
	var q KeyQuorum
	if err := c.do(ctx, request{method: http.MethodGet, path: "/v1/key_quorums/" + url.PathEscape(keyQuorumID)}, &q); err != nil {
		return nil, err
	}
	return &q, nil
}
