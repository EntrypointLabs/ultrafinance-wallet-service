// The code check behind a staff sweep of the builder wallet. The builder may sign a usdSend only while the movement
// worker is sending a builder_sweep movement that starts at this builder, only to the active HyperCore till that
// movement names and only for exactly its amount; the gate then runs again before Privy signs. Privy's policy pins
// the destination to our HyperCore till as well, so neither check alone lets the builder pay anyone else.

package signing

import (
	"context"
	"fmt"
	"strings"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// checkBuilderSweep lets the builder wallet send only a staff sweep's exact amount to the active HyperCore till it names.
func (a *AddressSigner) checkBuilderSweep(ctx context.Context, w walletRef, in typedDataJSON) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok || ml.mv.Kind != ledger.KindBuilderSweep || ml.mv.FromPlatformWalletID == nil || ml.mv.ToPlatformWalletID == nil {
		return ErrBuilderAction
	}
	from, err := sender(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	if from.PlatformRole != RoleBuilder || !strings.EqualFold(from.Address, w.Address) {
		return fmt.Errorf("%w: the sweep does not start at this builder", ErrBuilderAction)
	}
	var till model.PlatformWallet
	err = a.db.NewSelect().Model(&till).
		Join("JOIN chain AS c ON c.id = platform_wallet.chain_id").
		Where("platform_wallet.id = ?", *ml.mv.ToPlatformWalletID).
		Where("platform_wallet.role = 'till'").Where("platform_wallet.status = 'active'").Where("c.family = 'hypercore'").
		Scan(ctx)
	if err != nil || till.Address == nil {
		return fmt.Errorf("%w: the sweep does not go to an active HyperCore till", ErrBuilderAction)
	}
	dest, _ := in.Message["destination"].(string)
	if !strings.EqualFold(dest, *till.Address) {
		return fmt.Errorf("%w: sends to %s, the sweep goes to %s", ErrBuilderAction, dest, *till.Address)
	}
	usdc, err := store.USDC(ctx, a.db, till.ChainID)
	if err != nil {
		return fmt.Errorf("signing: USDC on %s: %w", till.ChainID, err)
	}
	raw, _ := in.Message["amount"].(string)
	amount, err := model.ParseUnits(raw, usdc.Decimals)
	if err != nil || amount.Cmp(ml.mv.Amount) != 0 {
		return fmt.Errorf("%w: sends %q, the sweep is %s", ErrBuilderAction, raw, ml.mv.Amount)
	}
	return a.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return NewGate(nil).RecordTo(a.rec).Check(ctx, tx, ml.mv, ml.leg, from, true)
	})
}
