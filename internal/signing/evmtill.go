// The code check every EVM till transaction passes before Privy signs it, the EVM counterpart of the Solana and
// HyperCore till checks. It decodes the call and allows only what we build for a till: a USDC transfer to the
// movement's destination, a CCTP burn to the movement's destination till, the one approval of Circle's
// TokenMessenger, receiving a CCTP mint, a pull from the reserve into the till, and a 0 ETH, no-data send to itself
// that fills a stuck nonce. Money leaving the till must equal its movement and pass the gate under the cap lock.

package signing

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
)

var ErrEVMTillCall = errors.New("signing: an EVM till's transaction is not a call it may sign")

var ErrTillRecipient = errors.New("signing: a till's transfer pays someone other than its movement's destination")

// checkEVMTill refuses an EVM till transaction unless it is a call we build, sends no ETH, and moves out exactly the signed movement to its destination within the caps.
func (a *AddressSigner) checkEVMTill(ctx context.Context, till model.PlatformWallet, tx *types.Transaction) error {
	if till.Address == nil || tx.To() == nil || (tx.Value() != nil && tx.Value().Sign() != 0) {
		return fmt.Errorf("%w: it creates a contract or sends ETH", ErrEVMTillCall)
	}
	self, to, data := common.HexToAddress(*till.Address), *tx.To(), tx.Data()
	if to == self {
		if len(data) == 0 {
			return nil
		}
		return fmt.Errorf("%w: a send to itself must carry no data", ErrEVMTillCall)
	}
	usdc, err := store.USDC(ctx, a.db, till.ChainID)
	if err != nil || usdc.ContractAddress == nil {
		return fmt.Errorf("signing: USDC on %s: %w", till.ChainID, err)
	}
	token, addrs := common.HexToAddress(*usdc.ContractAddress), a.tills.Addrs
	switch {
	case to == token:
		if rcpt, amount, ok := evm.DecodeERC20Transfer(data); ok {
			return a.checkTillTransfer(ctx, till, rcpt.Hex(), amount)
		}
		if spender, _, ok := evm.DecodeERC20Approve(data); ok && addrs.TokenMessengerV2 != (common.Address{}) && spender == addrs.TokenMessengerV2 {
			return nil
		}
	case addrs.TokenMessengerV2 != (common.Address{}) && to == addrs.TokenMessengerV2:
		return a.checkEVMBurn(ctx, till, token, data)
	case addrs.MessageTransmitterV2 != (common.Address{}) && to == addrs.MessageTransmitterV2:
		if cctp.IsReceiveMessage(data) {
			return nil
		}
	case isAllowanceModule(tx.ChainId(), to):
		pull, delegate, err := safe.DecodeExecuteAllowanceTransfer(data)
		if err == nil && pull.To == self && delegate == self && pull.Token == token && pull.Payment.Sign() == 0 {
			return nil
		}
	}
	return fmt.Errorf("%w: call to %s", ErrEVMTillCall, strings.ToLower(to.Hex()))
}

// checkEVMBurn refuses a till's CCTP burn unless it burns USDC to the movement's destination till for exactly the movement's amount.
func (a *AddressSigner) checkEVMBurn(ctx context.Context, till model.PlatformWallet, token common.Address, data []byte) error {
	burn, err := cctp.DecodeDepositForBurn(data)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEVMTillCall, err)
	}
	if burn.BurnToken != token {
		return fmt.Errorf("%w: burns a token other than USDC", ErrEVMTillCall)
	}
	if err := a.burnToMovementTill(ctx, till, burn.DestinationDomain, cctp.TillMint{
		MintRecipient: burn.MintRecipient, DestinationCaller: burn.DestinationCaller, HookData: burn.HookData,
	}); err != nil {
		return err
	}
	return a.checkTillMovement(ctx, till, burn.Amount)
}

// checkTillTransfer refuses a till's USDC transfer unless it pays the destination of the movement being signed.
func (a *AddressSigner) checkTillTransfer(ctx context.Context, till model.PlatformWallet, recipient string, amount *big.Int) error {
	ml, ok := ctx.Value(movementKey{}).(movementLeg)
	if !ok {
		return ErrTillNoMovement
	}
	want, err := receiver(ctx, a.db, ml.mv)
	if err != nil {
		return err
	}
	if !strings.EqualFold(want, recipient) {
		return fmt.Errorf("%w: pays %s, movement goes to %s", ErrTillRecipient, strings.ToLower(recipient), want)
	}
	return a.checkTillMovement(ctx, till, amount)
}

// isAllowanceModule reports whether to is the Safe Allowance Module on the transaction's chain.
func isAllowanceModule(chainID *big.Int, to common.Address) bool {
	d, err := safe.DeploymentFor(chainID)
	return err == nil && d.AllowanceModule == to
}
