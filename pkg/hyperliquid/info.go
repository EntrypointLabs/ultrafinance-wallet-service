// Reads what Hyperliquid records for an account: its withdrawable and spot balances, whether it
// exists, and its fills, funding payments and other ledger updates, each with the id the wallet
// service stores as ledger_transaction.external_ref so a reread never posts twice.

package hyperliquid

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Balances returns an account's perp withdrawable USDC, account value and spot balances, as Hyperliquid reports them.
func (c *Client) Balances(ctx context.Context, account string) (venue.AccountState, error) {
	return c.accounts.AccountState(ctx, account)
}

// Role is what Hyperliquid says an address is: "missing" for an address with no HyperCore account yet.
type Role string

// These are the roles Hyperliquid's userRole query returns.
const (
	RoleMissing    Role = "missing"
	RoleUser       Role = "user"
	RoleAgent      Role = "agent"
	RoleVault      Role = "vault"
	RoleSubAccount Role = "subAccount"
)

// AccountRole asks Hyperliquid whether an address has a HyperCore account and what kind it is.
func (c *Client) AccountRole(ctx context.Context, account string) (Role, error) {
	var reply struct {
		Role Role `json:"role"`
	}
	if err := c.info(ctx, map[string]any{"type": "userRole", "user": account}, &reply); err != nil {
		return "", err
	}
	return reply.Role, nil
}

// AccountExists reports whether an address already has a HyperCore account, so no activation fee is due on a transfer to it.
func (c *Client) AccountExists(ctx context.Context, account string) (bool, error) {
	role, err := c.AccountRole(ctx, account)
	if err != nil {
		return false, err
	}
	return role != RoleMissing, nil
}

// FillLiquidation is what Hyperliquid adds to a fill made by a liquidation: whose account was liquidated, the mark price and how.
type FillLiquidation struct {
	LiquidatedUser string `json:"liquidatedUser"`
	MarkPx         string `json:"markPx"`
	Method         string `json:"method"`
}

// Fill is one executed trade, with the realised profit or loss it closed and the fee charged; Fee includes BuilderFee, which is absent when zero, and Liquidation is set only on a liquidation fill.
type Fill struct {
	Coin          string           `json:"coin"`
	Px            string           `json:"px"`
	Sz            string           `json:"sz"`
	Side          string           `json:"side"`
	Time          int64            `json:"time"`
	StartPosition string           `json:"startPosition"`
	Dir           string           `json:"dir"`
	ClosedPnl     string           `json:"closedPnl"`
	Hash          string           `json:"hash"`
	Oid           int64            `json:"oid"`
	Crossed       bool             `json:"crossed"`
	Fee           string           `json:"fee"`
	FeeToken      string           `json:"feeToken"`
	BuilderFee    string           `json:"builderFee"`
	Tid           int64            `json:"tid"`
	Liquidation   *FillLiquidation `json:"liquidation"`
}

// ExternalRef is the id stored on the ledger for this fill: its trade id, unique per account.
func (f Fill) ExternalRef() string { return "hl:fill:" + strconv.FormatInt(f.Tid, 10) }

// Fills lists an account's trades from start up to end, oldest first; a zero end means up to now.
func (c *Client) Fills(ctx context.Context, account string, start, end time.Time) ([]Fill, error) {
	var out []Fill
	if err := c.info(ctx, timeRange("userFillsByTime", account, start, end), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Funding is one funding payment on one position.
type Funding struct {
	Time  int64  `json:"time"`
	Hash  string `json:"hash"`
	Delta struct {
		Type        string `json:"type"`
		Coin        string `json:"coin"`
		Usdc        string `json:"usdc"`
		Szi         string `json:"szi"`
		FundingRate string `json:"fundingRate"`
	} `json:"delta"`
}

// ExternalRef is the id stored on the ledger for this payment: funding carries no real hash, so it is keyed by time and coin.
func (f Funding) ExternalRef() string {
	return "hl:funding:" + strconv.FormatInt(f.Time, 10) + ":" + f.Delta.Coin
}

// FundingPayments lists an account's funding payments from start up to end; a zero end means up to now.
func (c *Client) FundingPayments(ctx context.Context, account string, start, end time.Time) ([]Funding, error) {
	var out []Funding
	if err := c.info(ctx, timeRange("userFunding", account, start, end), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LedgerUpdate is one non-funding change to an account's balance: a deposit, transfer, withdrawal, liquidation and so on.
type LedgerUpdate struct {
	Time  int64           `json:"time"`
	Hash  string          `json:"hash"`
	Delta json.RawMessage `json:"delta"`
}

// Type returns the kind of update, such as "send", "deposit", "withdraw", "spotTransfer" or "liquidation".
func (u LedgerUpdate) Type() string {
	var d struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(u.Delta, &d)
	return d.Type
}

// ExternalRef is the id stored on the ledger for this update: its transaction hash and kind.
func (u LedgerUpdate) ExternalRef() string { return "hl:ledger:" + u.Hash + ":" + u.Type() }

// ActionRef names a signed HyperCore action by its sender and nonce, which together are unique.
func ActionRef(sender string, nonce int64) string {
	return "hl:" + strings.ToLower(sender) + ":" + strconv.FormatInt(nonce, 10)
}

// ActionRef returns the sender-and-nonce name of the action behind this update when the update carries a nonce, else its lower-case hash.
func (u LedgerUpdate) ActionRef() string {
	var d struct {
		User  string      `json:"user"`
		Nonce json.Number `json:"nonce"`
	}
	if err := json.Unmarshal(u.Delta, &d); err == nil && d.User != "" {
		if n, err := d.Nonce.Int64(); err == nil {
			return ActionRef(d.User, n)
		}
	}
	return strings.ToLower(u.Hash)
}

// LedgerUpdates lists an account's non-funding balance changes from start up to end; a zero end means up to now.
func (c *Client) LedgerUpdates(ctx context.Context, account string, start, end time.Time) ([]LedgerUpdate, error) {
	var out []LedgerUpdate
	if err := c.info(ctx, timeRange("userNonFundingLedgerUpdates", account, start, end), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// timeRange builds an /info request body for a query that takes a user and a millisecond time window.
func timeRange(kind, account string, start, end time.Time) map[string]any {
	body := map[string]any{"type": kind, "user": account, "startTime": start.UnixMilli()}
	if !end.IsZero() {
		body["endTime"] = end.UnixMilli()
	}
	return body
}
