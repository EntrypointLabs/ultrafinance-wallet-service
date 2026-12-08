// The venue rules beyond programs: the pinned co-signers World and Jupiter prediction orders may carry, and Phoenix's
// exceptions: a withdrawal may approve the Ember state to take exactly its amount from the customer's canonical-token
// account, and a registration of the customer's own trader account may carry Phoenix's onboarder (PHOENIX_ONBOARDER)
// as one more signer. Program ids, tags and seeds are pkg/solana's copies of rise-public's.

package signing

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	sol "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the kinds of collateral move a Phoenix sign request can carry.
const (
	collateralDeposit  = "deposit"
	collateralWithdraw = "withdraw"
)

// These are the account counts and data lengths of the instructions these rules read, from rise-public's builders.
const (
	emberAccounts         = 8
	emberWithdrawLen      = 17
	registerTraderLen     = 18
	registerTraderAccount = 7
	grantAccountsMin      = 8
)

// SolanaCollateral is routing's account of a collateral move behind a Phoenix transaction: deposit or withdraw, in base units.
type SolanaCollateral struct {
	Kind   string
	Amount uint64
}

// venueRules is what a venue transaction is checked against beyond its programs and compute price.
type venueRules struct {
	venue      string
	onboarder  sol.PublicKey
	collateral *SolanaCollateral
	coSigners  []sol.PublicKey
}

// emberApproval is the one SPL approval a Phoenix withdrawal may give: amount from source to the Ember state, owned by the customer.
type emberApproval struct {
	source sol.PublicKey
	mint   sol.PublicKey
	amount uint64
}

// coSigned reports whether a transaction's second required signer is Phoenix's onboarder on a Phoenix request.
func (r venueRules) coSigned(msg *sol.Message) bool {
	return r.venue == venuePhoenix && !r.onboarder.IsZero() && msg.Header.NumRequiredSignatures == 2 &&
		len(msg.AccountKeys) > 1 && msg.AccountKeys[1].Equals(r.onboarder)
}

// checkCoSigners refuses a signer besides the customer unless it is one of the venue's pinned co-signers.
func (r venueRules) checkCoSigners(msg *sol.Message) error {
	others := msg.AccountKeys[1:msg.Header.NumRequiredSignatures]
	switch {
	case len(others) == 0:
		return nil
	case len(r.coSigners) == 0:
		return fmt.Errorf("%w: the customer's account must be the only signer of a %s transaction while no co-signer is pinned, it needs %d", ErrSolanaTxRefused, r.venue, len(others)+1)
	}
	for _, key := range others {
		if !slices.ContainsFunc(r.coSigners, key.Equals) {
			return fmt.Errorf("%w: %s is not one of %s's co-signers", ErrSolanaTxRefused, key, r.venue)
		}
	}
	return nil
}

// withdrawApproval returns the approval a Phoenix withdrawal may carry, derived from its own Ember withdraw instruction,
// which must convert exactly the withdrawal's amount into the customer's own USDC account, or nil when the request is
// not a Phoenix withdrawal or the transaction converts nothing back through Ember.
func (r venueRules) withdrawApproval(msg *sol.Message, programs []sol.PublicKey, account sol.PublicKey) (*emberApproval, error) {
	if r.venue != venuePhoenix || r.collateral == nil || r.collateral.Kind != collateralWithdraw {
		return nil, nil
	}
	var found *emberApproval
	for i, ix := range msg.Instructions {
		data := []byte(ix.Data)
		if !programs[i].Equals(solana.EmberProgram) || len(data) < 8 || [8]byte(data[:8]) != solana.TagEmberWithdraw {
			continue
		}
		metas, err := ix.ResolveInstructionAccounts(msg)
		if err != nil || len(metas) != emberAccounts || found != nil {
			return nil, fmt.Errorf("%w: instruction %d is a malformed or second Ember withdraw", ErrSolanaTxRefused, i)
		}
		mint := metas[3].PublicKey
		ata, _, err := sol.FindAssociatedTokenAddress(account, mint)
		if err != nil || !metas[0].PublicKey.Equals(account) || !metas[5].PublicKey.Equals(ata) {
			return nil, fmt.Errorf("%w: instruction %d converts another wallet's tokens through Ember", ErrSolanaTxRefused, i)
		}
		usdc, _, err := sol.FindAssociatedTokenAddress(account, metas[2].PublicKey)
		if err != nil || !metas[4].PublicKey.Equals(usdc) {
			return nil, fmt.Errorf("%w: instruction %d pays Ember's USDC to another wallet", ErrSolanaTxRefused, i)
		}
		if len(data) != emberWithdrawLen || data[8] != 1 || binary.LittleEndian.Uint64(data[9:]) != r.collateral.Amount {
			return nil, fmt.Errorf("%w: instruction %d converts another amount than the withdrawal's", ErrSolanaTxRefused, i)
		}
		found = &emberApproval{source: ata, mint: mint, amount: r.collateral.Amount}
	}
	return found, nil
}

// allows reports whether a classic token instruction is exactly the approval: Approve or ApproveChecked of amount from
// source to the Ember state of Phoenix's program, owned and signed by the customer, the transaction's first account.
func (a *emberApproval) allows(msg *sol.Message, ix sol.CompiledInstruction) bool {
	data := []byte(ix.Data)
	if a == nil || len(data) < 9 {
		return false
	}
	metas, err := ix.ResolveInstructionAccounts(msg)
	if err != nil {
		return false
	}
	var source, delegate, owner *sol.AccountMeta
	switch {
	case data[0] == token.Instruction_Approve && len(data) == 9 && len(metas) == 3:
		source, delegate, owner = metas[0], metas[1], metas[2]
	case data[0] == token.Instruction_ApproveChecked && len(data) == 10 && len(metas) == 4 && metas[1].PublicKey.Equals(a.mint):
		source, delegate, owner = metas[0], metas[2], metas[3]
	default:
		return false
	}
	return source.PublicKey.Equals(a.source) && delegate.PublicKey.Equals(solana.EmberState(solana.PhoenixProgram)) &&
		owner.PublicKey.Equals(msg.AccountKeys[0]) && owner.IsSigner && binary.LittleEndian.Uint64(data[1:9]) == a.amount
}

// checkRegistration refuses a transaction the onboarder co-signs unless it is only compute budget settings, at most
// one register_trader of the customer's own trader account paid by the customer, and one capability grant to that
// account signed by the onboarder; the customer pays the fee and its own account's rent and nothing else.
func checkRegistration(msg *sol.Message, programs []sol.PublicKey, account, onboarder sol.PublicKey) error {
	var registered *sol.PublicKey
	var granted []sol.PublicKey
	for i, ix := range msg.Instructions {
		if programs[i].Equals(sol.ComputeBudget) {
			continue
		}
		data := []byte(ix.Data)
		metas, err := ix.ResolveInstructionAccounts(msg)
		if !programs[i].Equals(solana.PhoenixProgram) || err != nil || len(data) < 8 {
			return fmt.Errorf("%w: instruction %d is not part of a Phoenix registration", ErrSolanaTxRefused, i)
		}
		switch [8]byte(data[:8]) {
		case solana.TagRegisterTrader:
			if registered != nil || len(data) != registerTraderLen || len(metas) != registerTraderAccount || data[17] != 0 {
				return fmt.Errorf("%w: instruction %d is not one cross-margin registration", ErrSolanaTxRefused, i)
			}
			trader := solana.PhoenixTrader(solana.PhoenixProgram, account, data[16], 0)
			if !metas[3].PublicKey.Equals(account) || !metas[4].PublicKey.Equals(account) || !metas[5].PublicKey.Equals(trader) {
				return fmt.Errorf("%w: instruction %d registers another wallet's trader account", ErrSolanaTxRefused, i)
			}
			registered = &trader
		case solana.TagSetCapabilitiesDelegated:
			if len(metas) < grantAccountsMin || !metas[3].PublicKey.Equals(onboarder) || !metas[3].IsSigner {
				return fmt.Errorf("%w: instruction %d is not a capability grant signed by the onboarder", ErrSolanaTxRefused, i)
			}
			for _, m := range metas {
				if m.PublicKey.Equals(account) {
					return fmt.Errorf("%w: instruction %d names the customer's wallet in a capability grant", ErrSolanaTxRefused, i)
				}
			}
			granted = append(granted, metas[5].PublicKey)
		default:
			return fmt.Errorf("%w: instruction %d is not part of a Phoenix registration", ErrSolanaTxRefused, i)
		}
	}
	if len(granted) != 1 || !ownTrader(granted[0], registered, account) {
		return fmt.Errorf("%w: a co-signed registration must grant the customer's own trader account its capabilities once", ErrSolanaTxRefused)
	}
	return nil
}

// ownTrader reports whether trader is the customer's cross-margin trader account: the one registered alongside, or any pda index's.
func ownTrader(trader sol.PublicKey, registered *sol.PublicKey, account sol.PublicKey) bool {
	if registered != nil {
		return trader.Equals(*registered)
	}
	for idx := range 256 {
		if bytes.Equal(trader[:], solana.PhoenixTrader(solana.PhoenixProgram, account, byte(idx), 0).Bytes()) {
			return true
		}
	}
	return false
}
