// Builds the intent row each transit leg writes before it is signed and sent: Safe or Squads for a spending-limit
// pull, Circle for a CCTP burn or mint, Privy for a plain transfer. A business's movement records it in provider_call,
// our own in platform_provider_call; the key is the leg id, so a retry of the same attempt finds the same row.

package transit

import (
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
)

// legIntent describes the outside call a leg is about to make.
func legIntent(mv model.Movement, plan legPlan, leg model.MovementLeg) providercall.Intent {
	return providercall.Intent{
		AppID:          mv.AppID,
		Provider:       legProvider(plan),
		Operation:      plan.Action,
		IdempotencyKey: "leg:" + leg.ID.String(),
		Request:        map[string]any{"movement_id": mv.ID, "seq": leg.Seq, "attempt": leg.Attempt, "chain_id": plan.ChainID},
		TargetType:     "movement_leg",
		TargetID:       &leg.ID,
	}
}

// legProvider names who a leg's call is made to.
func legProvider(plan legPlan) string {
	switch plan.Action {
	case ActionCCTPBurn, ActionCCTPMint:
		return providercall.ProviderCCTP
	case ActionSpendingLimitPull:
		if plan.ChainID == "solana" {
			return providercall.ProviderSquads
		}
		return providercall.ProviderSafe
	}
	return providercall.ProviderPrivy
}
