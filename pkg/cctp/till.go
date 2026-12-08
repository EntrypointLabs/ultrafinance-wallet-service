// Package cctp works out CCTP burns and messages; this file finds what a burn to one of our own tills must carry, so
// the Privy policy that pins EVM burns and the code check that guards Solana burns agree on one answer.
package cctp

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
)

var ErrNoTillMint = errors.New("cctp: CCTP cannot mint to a till on this chain family")

// TillMint is where a burn to one of our tills mints and who may mint it.
type TillMint struct {
	MintRecipient     [32]byte
	DestinationCaller [32]byte
	HookData          []byte
}

// TillMintFor returns what a burn to our till at address on a chain of family must carry.
func TillMintFor(addrs Addresses, family, address string) (TillMint, error) {
	switch family {
	case "evm":
		if !common.IsHexAddress(address) {
			return TillMint{}, fmt.Errorf("%w: %q is not an EVM address", ErrNoTillMint, address)
		}
		till := AddressToBytes32(common.HexToAddress(address))
		return TillMint{MintRecipient: till, DestinationCaller: till}, nil
	case "solana":
		owner, err := sol.PublicKeyFromBase58(address)
		if err != nil {
			return TillMint{}, fmt.Errorf("%w: %q: %w", ErrNoTillMint, address, err)
		}
		ata, _, err := sol.FindAssociatedTokenAddress(owner, addrs.SolanaUSDC)
		if err != nil {
			return TillMint{}, err
		}
		return TillMint{MintRecipient: SolanaAddressToBytes32(ata), DestinationCaller: SolanaAddressToBytes32(owner)}, nil
	case "hypercore":
		if !common.IsHexAddress(address) {
			return TillMint{}, fmt.Errorf("%w: %q is not a HyperCore address", ErrNoTillMint, address)
		}
		forwarder := AddressToBytes32(addrs.CctpForwarder)
		return TillMint{MintRecipient: forwarder, DestinationCaller: forwarder, HookData: ForwardHookData(common.HexToAddress(address), HyperCoreDexPerp)}, nil
	}
	return TillMint{}, fmt.Errorf("%w: %s", ErrNoTillMint, family)
}
