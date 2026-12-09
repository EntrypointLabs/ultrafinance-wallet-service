// Adds a customer's address to the Privy condition set a till's policy allows sends to: the HyperCore till's set takes
// the customer's EVM address, the Solana till's set the customer's USDC token account. The intent row is written by
// the caller before this runs; a value Privy already holds answers 409, which counts as done, so a retry after a lost
// answer never fails. EVM addresses are lowercased because Privy compares them exactly; base58 is left as it is.

package provisioning

import (
	"context"
	"errors"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

var errNoConditionSet = errors.New("the till's Privy condition set id is not configured")

// ConditionSets is the part of the Privy client that adds values to a condition set.
type ConditionSets interface {
	AddConditionSetItems(ctx context.Context, conditionSetID string, items []privy.ConditionSetItemInput) ([]privy.ConditionSetItem, error)
}

// PrivyTillAllowlist adds customer addresses to a till's Privy condition set.
type PrivyTillAllowlist struct {
	sets           ConditionSets
	conditionSetID string
	family         string
}

// NewPrivyTillAllowlist returns an allowlist that writes lowercase EVM addresses to the HyperCore till's condition set.
func NewPrivyTillAllowlist(sets ConditionSets, conditionSetID string) *PrivyTillAllowlist {
	return &PrivyTillAllowlist{sets: sets, conditionSetID: conditionSetID, family: familyEVM}
}

// NewPrivySolanaTillAllowlist returns an allowlist that writes Solana token accounts, unchanged, to the Solana till's condition set.
func NewPrivySolanaTillAllowlist(sets ConditionSets, conditionSetID string) *PrivyTillAllowlist {
	return &PrivyTillAllowlist{sets: sets, conditionSetID: conditionSetID, family: familySolana}
}

// AllowRecipient adds the address to the condition set, treating an address Privy already holds as done.
func (a *PrivyTillAllowlist) AllowRecipient(ctx context.Context, idempotencyKey, address string) error {
	if a.conditionSetID == "" {
		return httpapi.NotConfigured(errNoConditionSet)
	}
	item := privy.ConditionSetItemInput{Value: normalize(a.family, address), Name: idempotencyKey}
	_, err := a.sets.AddConditionSetItems(ctx, a.conditionSetID, []privy.ConditionSetItemInput{item})
	var apiErr *privy.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		return nil
	}
	return err
}
