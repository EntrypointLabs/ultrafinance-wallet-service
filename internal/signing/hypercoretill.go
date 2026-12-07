// The code check every HyperCore till action passes before Privy signs it. Privy pins where the till's usdSend and
// CCTP withdrawals may go but cannot cap their amounts, which are decimal strings, so this check holds the HyperCore
// till to the same per-transfer and 24-hour caps as the Base and Solana tills: only those two actions, only for a
// movement leaving the till, paid to that movement's destination, for exactly its amount, with the gate rerun under the till's cap lock.
// A CCTP withdrawal must also name, as destinationChainId, the CCTP domain of the chain the movement recorded when it
// was created (movement.destination_chain_id); a movement with no chain recorded is refused, since the same EVM
// address exists on every EVM chain and the recipient alone does not pin where the money lands.

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

var ErrHyperCoreTillAction = errors.New("signing: the HyperCore till signs only usdSend and CCTP withdrawals for a movement")

var ErrTillDestinationChain = errors.New("signing: a CCTP withdrawal lands on a chain other than its movement's recorded destination chain")

// checkHyperCoreTill refuses a HyperCore till action unless it is a usdSend or CCTP withdrawal of exactly the movement being signed, to its destination, within the till's caps.
func (a *AddressSigner) checkHyperCoreTill(ctx context.Context, till model.PlatformWallet, raw []byte) error {
	var in typedDataJSON
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("%w: %w", ErrHyperCoreTillAction, err)
	}
	if in.PrimaryType != privy.HyperliquidUsdSend && in.PrimaryType != privy.HyperliquidSendToEvm {
		return fmt.Errorf("%w: %s", ErrHyperCoreTillAction, in.PrimaryType)
	}
	amount, _ := in.Message["amount"].(string)
	usdc, err := store.USDC(ctx, a.db, till.ChainID)
	if err != nil {
		return fmt.Errorf("signing: USDC on %s: %w", till.ChainID, err)
	}
	out, err := model.ParseUnits(amount, usdc.Decimals)
	if err != nil || out.Sign() <= 0 {
		return fmt.Errorf("%w: amount %q", ErrHyperCoreTillAction, amount)
	}
	if in.PrimaryType == privy.HyperliquidUsdSend {
		dest, _ := in.Message["destination"].(string)
		return a.checkTillTransfer(ctx, till, dest, out.BigInt())
	}
	if err := a.checkWithdrawRecipient(ctx, in.Message); err != nil {
		return err
	}
	if err := checkWithdrawChain(ctx, in.Message); err != nil {
		return err
	}
	return a.checkTillMovement(ctx, till, out.BigInt())
}

// checkWithdrawRecipient refuses a CCTP withdrawal unless it lands with the movement's destination: the EVM address
// itself, or on Solana that owner's USDC account.
func (a *AddressSigner) checkWithdrawRecipient(ctx context.Context, msg map[string]any) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok {
		return ErrTillNoMovement
	}
	want, err := receiver(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	got, _ := msg["destinationRecipient"].(string)
	encoding, _ := msg["addressEncoding"].(string)
	if encoding == hyperliquid.EncodingBase58 {
		ata, err := solana.FindATA(want, a.tills.Addrs.SolanaUSDC.String(), sol.TokenProgramID.String())
		if err != nil || got != ata {
			return fmt.Errorf("%w: withdraws to %s, movement goes to %s's USDC account", ErrTillRecipient, got, want)
		}
		return nil
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("%w: withdraws to %s, movement goes to %s", ErrTillRecipient, strings.ToLower(got), want)
	}
	return nil
}

// checkWithdrawChain refuses a CCTP withdrawal unless its destinationChainId is the CCTP domain of the chain its
// movement recorded; a movement with no recorded chain, made before the column existed, is refused too.
func checkWithdrawChain(ctx context.Context, msg map[string]any) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok {
		return ErrTillNoMovement
	}
	if ml.mv.DestinationChainID == nil {
		return fmt.Errorf("%w: movement %s records no destination chain; create it again", ErrTillDestinationChain, ml.mv.ID)
	}
	want, ok := cctp.DomainForChain(*ml.mv.DestinationChainID)
	if !ok {
		return fmt.Errorf("%w: %s has no CCTP domain", ErrTillDestinationChain, *ml.mv.DestinationChainID)
	}
	got, ok := domainOf(msg["destinationChainId"])
	if !ok || got != uint32(want) {
		return fmt.Errorf("%w: withdraws to domain %v, movement goes to %s (domain %d)", ErrTillDestinationChain, msg["destinationChainId"], *ml.mv.DestinationChainID, want)
	}
	return nil
}

// domainOf reads a CCTP domain from typed-data JSON, where it arrives as a number or a decimal string.
func domainOf(v any) (uint32, bool) {
	switch d := v.(type) {
	case float64:
		if d < 0 || d > math.MaxUint32 || d != math.Trunc(d) {
			return 0, false
		}
		return uint32(d), true
	case string:
		n, err := strconv.ParseUint(d, 10, 32)
		return uint32(n), err == nil
	}
	return 0, false
}
