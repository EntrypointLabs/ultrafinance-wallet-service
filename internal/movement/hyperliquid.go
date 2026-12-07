// Mover backed by the wallet's Hyperliquid client: usdSend signed through the client's signer (Privy typed-data
// signing) then submitted, with a signing failure kept apart since nothing was sent; a landed check that finds the
// send in the sender's ledger updates by nonce, or by destination and amount only when exactly one update fits; and
// the account's withdrawable USDC. Amounts cross the boundary as decimal strings in the asset's decimals.

package movement

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

var ErrLandedAmbiguous = errors.New("movement: several ledger updates without a nonce fit this send")

// sendDelta is the part of a ledger update that identifies a usdSend.
type sendDelta struct {
	Type        string      `json:"type"`
	Destination string      `json:"destination"`
	Amount      string      `json:"amount"`
	USDC        string      `json:"usdc"`
	Nonce       json.Number `json:"nonce"`
}

// HyperliquidMover implements Mover with the wallet's Hyperliquid client.
type HyperliquidMover struct {
	hl *hyperliquid.Client
}

// NewHyperliquidMover returns a Mover that signs through the client's signer and submits to Hyperliquid.
func NewHyperliquidMover(hl *hyperliquid.Client) *HyperliquidMover {
	return &HyperliquidMover{hl: hl}
}

// UsdSend builds, signs and submits a usdSend with the given nonce; a signing failure comes back as a *SignError.
func (h *HyperliquidMover) UsdSend(ctx context.Context, from, to string, amount model.Amount, decimals int16, nonce int64) error {
	action, err := h.hl.UsdSend(from, to, model.FormatUnits(amount, decimals), nonce)
	if err != nil {
		return err
	}
	sig, err := h.hl.Sign(ctx, action)
	if err != nil {
		return &SignError{Err: err}
	}
	return h.hl.Submit(ctx, action, sig)
}

// Landed reports whether the sender's ledger updates since a time show this send, and the reference of the update that does.
func (h *HyperliquidMover) Landed(ctx context.Context, from, to string, amount model.Amount, decimals int16, nonce int64, since time.Time) (string, bool, error) {
	updates, err := h.hl.LedgerUpdates(ctx, from, since, time.Time{})
	if err != nil {
		return "", false, err
	}
	return findSend(updates, to, amount, decimals, nonce)
}

// findSend picks the update that is this send: the one with its nonce, or else the only nonce-less send of this amount to this destination.
func findSend(updates []hyperliquid.LedgerUpdate, to string, amount model.Amount, decimals int16, nonce int64) (string, bool, error) {
	var loose []hyperliquid.LedgerUpdate
	for _, u := range updates {
		var d sendDelta
		if err := json.Unmarshal(u.Delta, &d); err != nil || d.Type != "send" || !strings.EqualFold(d.Destination, to) {
			continue
		}
		if n, err := d.Nonce.Int64(); err == nil {
			if n == nonce {
				return u.ActionRef(), true, nil
			}
			continue
		}
		if sameAmount(d, amount, decimals) {
			loose = append(loose, u)
		}
	}
	switch len(loose) {
	case 0:
		return "", false, nil
	case 1:
		return loose[0].ActionRef(), true, nil
	}
	return "", false, ErrLandedAmbiguous
}

// sameAmount reports whether a send delta moved exactly this amount.
func sameAmount(d sendDelta, amount model.Amount, decimals int16) bool {
	got := d.Amount
	if got == "" {
		got = d.USDC
	}
	a, err := model.ParseUnits(got, decimals)
	return err == nil && a.Cmp(amount) == 0
}

// Withdrawable returns the account's withdrawable USDC in base units, rounded toward zero because Hyperliquid may report more digits.
func (h *HyperliquidMover) Withdrawable(ctx context.Context, account string, decimals int16) (model.Amount, error) {
	state, err := h.hl.Balances(ctx, account)
	if err != nil {
		return model.Amount{}, err
	}
	return model.ParseUnitsDown(state.Withdrawable, decimals)
}
