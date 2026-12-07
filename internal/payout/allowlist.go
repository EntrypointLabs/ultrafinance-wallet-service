// Keeps each Base and Solana till's Privy allowlist in step with business payout destinations. A USDC destination
// whose 24-hour wait is over is added to its chain's till condition set (a lowercase EVM address, or on Solana the
// owner's USDC token account); a removed one is taken out. Each change writes its intent row first, runs under a
// per-address advisory lock so replicas and destinations sharing an address queue, and counts as done only once
// Privy has answered, so a crash is retried without adding or removing twice. The signing gate holds a till payout
// until its destination's add has succeeded.

package payout

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These name the allowlist intents and what a removal records when another destination still needs the address.
const (
	opAllowlistAdd    = "till_allowlist.add"
	opAllowlistRemove = "till_allowlist.remove"
	refStillNeeded    = "kept:still_needed"
	unlistPrefix      = "till_allowlist:remove:"
	allowlistBatch    = 50
)

// ConditionSets is the part of the Privy client that reads and edits a condition set; *privy.Client is one.
type ConditionSets interface {
	FindConditionSetItem(ctx context.Context, conditionSetID, value string) (privy.ConditionSetItem, error)
	AddConditionSetItems(ctx context.Context, conditionSetID string, items []privy.ConditionSetItemInput) ([]privy.ConditionSetItem, error)
	RemoveConditionSetItem(ctx context.Context, conditionSetID, itemID string) error
}

// Allowlist adds matured payout destinations to their till's Privy allowlist and takes removed ones out.
type Allowlist struct {
	db     *bun.DB
	sets   ConditionSets
	setIDs map[string]string
	log    *zap.Logger
}

// NewAllowlist returns an allowlist worker writing through db, with one Privy condition set id per chain id.
func NewAllowlist(db *bun.DB, sets ConditionSets, setIDs map[string]string, log *zap.Logger) *Allowlist {
	if log == nil {
		log = zap.NewNop()
	}
	return &Allowlist{db: db, sets: sets, setIDs: setIDs, log: log}
}

// allowlistRequest is what an allowlist intent asks Privy to do.
type allowlistRequest struct {
	ConditionSetID string `json:"condition_set_id"`
	Value          string `json:"value"`
}

// removeKey is the idempotency key of the intent that takes a destination off its till's allowlist.
func removeKey(destinationID uuid.UUID) string {
	return unlistPrefix + destinationID.String()
}

// RunOnce activates destinations whose wait is over, adds them to their till's allowlist, takes removed ones off, and
// returns how many it finished.
func (a *Allowlist) RunOnce(ctx context.Context) (int, error) {
	chains := make([]string, 0, len(a.setIDs))
	for chain := range a.setIDs {
		chains = append(chains, chain)
	}
	if len(chains) == 0 {
		return 0, nil
	}
	if err := activateDue(ctx, a.db, nil); err != nil {
		return 0, err
	}
	adds, err := toAllowlist(ctx, a.db, chains, allowlistBatch)
	if err != nil {
		return 0, err
	}
	removes, err := toUnlist(ctx, a.db, chains, allowlistBatch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, d := range adds {
		if a.step(ctx, d, a.add) {
			done++
		}
	}
	for _, d := range removes {
		if a.step(ctx, d, a.remove) {
			done++
		}
	}
	return done, nil
}

// step runs one add or remove under the address's lock and reports whether it finished; a busy address waits a round.
func (a *Allowlist) step(ctx context.Context, d model.PayoutDestination, fn func(context.Context, model.PayoutDestination, string, string) error) bool {
	setID := a.setIDs[*d.ChainID]
	value, err := allowlistValue(ctx, a.db, d)
	if err != nil {
		a.log.Warn("payout: allowlist value", zap.Stringer("destination_id", d.ID), zap.Error(err))
		return false
	}
	ran, err := lock.TryAdvisory(ctx, a.db, "till_allowlist:"+*d.ChainID+":"+value, func(ctx context.Context) error {
		return fn(ctx, d, setID, value)
	})
	if err != nil {
		a.log.Warn("payout: allowlist step", zap.Stringer("destination_id", d.ID), zap.Error(err))
		return false
	}
	return ran
}

// add puts the destination's value on the till's allowlist, reusing an item Privy already holds for it.
func (a *Allowlist) add(ctx context.Context, d model.PayoutDestination, setID, value string) error {
	current, err := getDestination(ctx, a.db, d.AppID, d.ID)
	if err != nil {
		return err
	}
	if current.Status != "active" {
		return nil
	}
	call, err := providercall.Begin(ctx, a.db, allowlistIntent(d, opAllowlistAdd, signing.TillAllowlistKey(d.ID), setID, value))
	if err != nil || call.Status == providercall.StatusSucceeded {
		return err
	}
	item, err := a.ensureItem(ctx, setID, value)
	if err != nil {
		return a.unknown(ctx, call, err)
	}
	return providercall.MarkSucceeded(ctx, a.db, call, item.ID)
}

// ensureItem returns the condition set's item for value, adding it when Privy does not hold it yet.
func (a *Allowlist) ensureItem(ctx context.Context, setID, value string) (privy.ConditionSetItem, error) {
	item, err := a.sets.FindConditionSetItem(ctx, setID, value)
	if !errors.Is(err, privy.ErrNotFound) {
		return item, err
	}
	items, err := a.sets.AddConditionSetItems(ctx, setID, []privy.ConditionSetItemInput{{Value: value}})
	var apiErr *privy.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		return a.sets.FindConditionSetItem(ctx, setID, value)
	}
	if err != nil {
		return privy.ConditionSetItem{}, err
	}
	for _, it := range items {
		if it.Value == value {
			return it, nil
		}
	}
	return privy.ConditionSetItem{}, fmt.Errorf("payout: privy did not return the added allowlist item")
}

// remove takes the destination's value off the till's allowlist unless another live destination still needs it.
func (a *Allowlist) remove(ctx context.Context, d model.PayoutDestination, setID, value string) error {
	call, err := providercall.Begin(ctx, a.db, allowlistIntent(d, opAllowlistRemove, removeKey(d.ID), setID, value))
	if err != nil || call.Status == providercall.StatusSucceeded {
		return err
	}
	needed, err := stillAllowlisted(ctx, a.db, d)
	if err != nil {
		return err
	}
	if needed {
		return providercall.MarkSucceeded(ctx, a.db, call, refStillNeeded)
	}
	item, err := a.sets.FindConditionSetItem(ctx, setID, value)
	if errors.Is(err, privy.ErrNotFound) {
		return providercall.MarkSucceeded(ctx, a.db, call, "")
	}
	if err == nil {
		err = a.sets.RemoveConditionSetItem(ctx, setID, item.ID)
	}
	if err != nil {
		return a.unknown(ctx, call, err)
	}
	return providercall.MarkSucceeded(ctx, a.db, call, item.ID)
}

// unknown records that the Privy call did not finish, so the next round tries it again, and returns the cause.
func (a *Allowlist) unknown(ctx context.Context, call model.ProviderCall, cause error) error {
	if err := providercall.MarkUnknown(ctx, a.db, call, cause); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// allowlistIntent describes one allowlist change as a business intent on the destination.
func allowlistIntent(d model.PayoutDestination, op, key, setID, value string) providercall.Intent {
	return providercall.Intent{
		AppID: &d.AppID, Provider: providercall.ProviderPrivy, Operation: op, IdempotencyKey: key,
		Request: allowlistRequest{ConditionSetID: setID, Value: value}, TargetType: targetDestination, TargetID: &d.ID,
	}
}

// allowlistValue is what the till policy checks for a destination: its EVM address, stored lowercase, or on Solana the
// owner's USDC token account.
func allowlistValue(ctx context.Context, db bun.IDB, d model.PayoutDestination) (string, error) {
	if d.ChainID == nil || d.Address == nil {
		return "", fmt.Errorf("payout: destination %s has no chain address", d.ID)
	}
	family, err := chainFamily(ctx, db, *d.ChainID)
	if err != nil {
		return "", err
	}
	if family != familySolana {
		return *d.Address, nil
	}
	var usdc model.Asset
	err = db.NewSelect().Model(&usdc).Where("chain_id = ?", *d.ChainID).Where("unit = 'USDC'").Where("is_native = false").Limit(1).Scan(ctx)
	if err != nil {
		return "", store.Wrap(err)
	}
	if usdc.ContractAddress == nil {
		return "", fmt.Errorf("payout: USDC on %s has no mint", *d.ChainID)
	}
	return solana.FindATA(*d.Address, *usdc.ContractAddress, sol.TokenProgramID.String())
}
