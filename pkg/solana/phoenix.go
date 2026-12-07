// Phoenix and Ember constants the wallet checks Phoenix transactions against, copied from Ellipsis-Labs/rise-public at
// eee611d22791bf56f88d9ec23f83815f387658fe (rust/ix/src/constants.rs, discriminants.rs and onboard_trader_delegated.rs),
// the same bytes the routing service's pkg/phoenix ports; the tests pin the two copies together.

package solana

import (
	"crypto/sha256"

	sol "github.com/gagliardetto/solana-go"
)

// These are Phoenix's mainnet program and the Ember program that turns USDC into Phoenix's canonical token and back.
var (
	PhoenixProgram = sol.MustPublicKeyFromBase58("EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih")
	EmberProgram   = sol.MustPublicKeyFromBase58("EMBERpYNE6ehWmXymZZS2skiFmCa9V5dp14e1iduM5qy")
)

// These are the instruction tags the wallet reads in Phoenix and Ember transactions.
var (
	TagRegisterTrader           = AnchorTag("register_trader")
	TagSetCapabilitiesDelegated = AnchorTag("set_trader_capabilities_delegated")
	TagEmberWithdraw            = AnchorTag("withdraw")
)

// AnchorTag returns the 8-byte instruction tag sha256("global:"+name)[:8] that Phoenix and Ember both use.
func AnchorTag(name string) [8]byte {
	sum := sha256.Sum256([]byte("global:" + name))
	return [8]byte(sum[:8])
}

// EmberState returns the Ember state account for a Phoenix program: seeds [program, "state"] under Ember.
func EmberState(phoenix sol.PublicKey) sol.PublicKey {
	return programAddress(EmberProgram, phoenix[:], []byte("state"))
}

// PhoenixTrader returns a wallet's Phoenix trader account: seeds ["trader", authority, pda index, subaccount].
func PhoenixTrader(phoenix, authority sol.PublicKey, pdaIndex, subaccount byte) sol.PublicKey {
	return programAddress(phoenix, []byte("trader"), authority[:], []byte{pdaIndex, subaccount})
}

// programAddress works out a program-derived address, or the zero key in the practically impossible case none exists.
func programAddress(program sol.PublicKey, seeds ...[]byte) sol.PublicKey {
	key, _, err := sol.FindProgramAddress(seeds, program)
	if err != nil {
		return sol.PublicKey{}
	}
	return key
}
