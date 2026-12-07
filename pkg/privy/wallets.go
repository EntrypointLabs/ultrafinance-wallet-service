// Wallet calls: create a wallet with an idempotency key and our external id,
// read one back, list or search by external id, and change its policy or
// signers. Updating a wallet that has an owner is signed by our keys.

package privy

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
)

// ChainType is the family of chain a Privy wallet lives on.
type ChainType string

// Chain types UltraFinance uses. Base, HyperEVM and HyperCore wallets are all ethereum wallets.
const (
	ChainEthereum ChainType = "ethereum"
	ChainSolana   ChainType = "solana"
)

// externalIDPattern is the shape Privy accepts for a wallet's external id.
var externalIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Owner names who must approve changes to a resource: a Privy user or a P-256 public key.
type Owner struct {
	UserID    string `json:"user_id,omitempty"`
	PublicKey string `json:"public_key,omitempty"`
}

// AdditionalSigner is a key quorum allowed to sign for a wallet, optionally under its own policy.
type AdditionalSigner struct {
	SignerID          string   `json:"signer_id"`
	OverridePolicyIDs []string `json:"override_policy_ids,omitempty"`
}

// CreateWalletRequest is the body of a wallet create call.
type CreateWalletRequest struct {
	ChainType         ChainType          `json:"chain_type"`
	DisplayName       string             `json:"display_name,omitempty"`
	ExternalID        string             `json:"external_id,omitempty"`
	PolicyIDs         []string           `json:"policy_ids,omitempty"`
	Owner             *Owner             `json:"owner,omitempty"`
	OwnerID           string             `json:"owner_id,omitempty"`
	AdditionalSigners []AdditionalSigner `json:"additional_signers,omitempty"`
}

// Wallet is a wallet as Privy returns it.
type Wallet struct {
	ID                     string             `json:"id"`
	Address                string             `json:"address"`
	ChainType              ChainType          `json:"chain_type"`
	DisplayName            string             `json:"display_name,omitempty"`
	ExternalID             string             `json:"external_id,omitempty"`
	PublicKey              string             `json:"public_key,omitempty"`
	PolicyIDs              []string           `json:"policy_ids"`
	OwnerID                *string            `json:"owner_id"`
	AdditionalSigners      []AdditionalSigner `json:"additional_signers"`
	AuthorizationThreshold *int               `json:"authorization_threshold,omitempty"`
	CreatedAt              int64              `json:"created_at"`
	ExportedAt             *int64             `json:"exported_at"`
	ImportedAt             *int64             `json:"imported_at"`
	ArchivedAt             *int64             `json:"archived_at,omitempty"`
}

// ListWalletsParams filters and pages a wallet list.
type ListWalletsParams struct {
	Cursor     string
	Limit      int
	ChainType  ChainType
	Address    string
	ExternalID string
}

// WalletPage is one page of wallets and the cursor for the next one.
type WalletPage struct {
	Data       []Wallet `json:"data"`
	NextCursor *string  `json:"next_cursor"`
}

// UpdateWalletRequest is the body of a wallet update; nil fields are left unchanged.
type UpdateWalletRequest struct {
	DisplayName       *string             `json:"display_name,omitempty"`
	PolicyIDs         *[]string           `json:"policy_ids,omitempty"`
	OwnerID           *string             `json:"owner_id,omitempty"`
	AdditionalSigners *[]AdditionalSigner `json:"additional_signers,omitempty"`
}

// ValidExternalID reports whether Privy will accept the string as a wallet external id.
func ValidExternalID(id string) bool {
	return externalIDPattern.MatchString(id)
}

// CreateWallet creates a wallet; the same idempotency key and body always return the same wallet.
func (c *Client) CreateWallet(ctx context.Context, idempotencyKey string, req CreateWalletRequest) (*Wallet, error) {
	if err := requireKey(idempotencyKey); err != nil {
		return nil, err
	}
	if req.ChainType == "" {
		return nil, fmt.Errorf("%w: chain type is required", ErrBadRequest)
	}
	if req.ExternalID != "" && !ValidExternalID(req.ExternalID) {
		return nil, ErrInvalidExternalID
	}
	var w Wallet
	err := c.do(ctx, request{method: http.MethodPost, path: "/v1/wallets", body: req, idempotencyKey: idempotencyKey}, &w)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// GetWallet reads one wallet by its Privy id.
func (c *Client) GetWallet(ctx context.Context, walletID string) (*Wallet, error) {
	var w Wallet
	if err := c.do(ctx, request{method: http.MethodGet, path: "/v1/wallets/" + url.PathEscape(walletID)}, &w); err != nil {
		return nil, err
	}
	return &w, nil
}

// ListWallets returns one page of the app's wallets that match the filters.
func (c *Client) ListWallets(ctx context.Context, p ListWalletsParams) (*WalletPage, error) {
	q := url.Values{}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.ChainType != "" {
		q.Set("chain_type", string(p.ChainType))
	}
	if p.Address != "" {
		q.Set("address", p.Address)
	}
	if p.ExternalID != "" {
		q.Set("external_id", p.ExternalID)
	}
	var page WalletPage
	if err := c.do(ctx, request{method: http.MethodGet, path: "/v1/wallets", query: q}, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// FindWalletByExternalID returns the wallet of a chain type with our external id, or ErrNotFound.
func (c *Client) FindWalletByExternalID(ctx context.Context, chainType ChainType, externalID string) (*Wallet, error) {
	page, err := c.ListWallets(ctx, ListWalletsParams{ChainType: chainType, ExternalID: externalID, Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(page.Data) == 0 {
		return nil, ErrNotFound
	}
	return &page.Data[0], nil
}

// UpdateWallet changes a wallet's name, policy, owner or signers, signed by our keys.
func (c *Client) UpdateWallet(ctx context.Context, walletID string, req UpdateWalletRequest) (*Wallet, error) {
	var w Wallet
	err := c.do(ctx, request{method: http.MethodPatch, path: "/v1/wallets/" + url.PathEscape(walletID), body: req, signed: true}, &w)
	if err != nil {
		return nil, err
	}
	return &w, nil
}
