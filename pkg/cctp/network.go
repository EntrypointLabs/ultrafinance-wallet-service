// Holds the CCTP domain ids and every address this service needs on each network.
// The values were checked against Circle's contract, HyperCore and USDC address
// pages on 2026-12-04; Addresses picks the set for mainnet or testnet.

package cctp

import (
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
)

// Domain is a CCTP domain id, Circle's own number for a chain.
type Domain uint32

// Finality is the minimum finality threshold a burn asks Iris to attest at.
type Finality uint32

// Network names a deployment: mainnet or testnet.
type Network string

const (
	DomainEthereum Domain = 0
	DomainSolana   Domain = 5
	DomainBase     Domain = 6
	DomainHyperEVM Domain = 19
)

const (
	FinalityFast     Finality = 1000
	FinalityStandard Finality = 2000
)

const (
	Mainnet Network = "mainnet"
	Testnet Network = "testnet"
)

// HyperCoreDexPerp and HyperCoreDexSpot pick which HyperCore balance a forwarded deposit credits.
const (
	HyperCoreDexPerp uint32 = 0
	HyperCoreDexSpot uint32 = 0xFFFFFFFF
)

// Addresses is every contract, program and token address used on one network.
type Addresses struct {
	Network                  Network
	TokenMessengerV2         common.Address
	MessageTransmitterV2     common.Address
	TokenMinterV2            common.Address
	BaseUSDC                 common.Address
	HyperEVMUSDC             common.Address
	CctpForwarder            common.Address
	CoreDepositWallet        common.Address
	SolanaUSDC               sol.PublicKey
	SolanaMessageTransmitter sol.PublicKey
	SolanaTokenMessenger     sol.PublicKey
	IrisBaseURL              string
}

// mainnetAddresses is the production set; EVM CCTP contracts share one address on every chain.
var mainnetAddresses = Addresses{
	Network:                  Mainnet,
	TokenMessengerV2:         common.HexToAddress("0x28b5a0e9C621a5BadaA536219b3a228C8168cf5d"),
	MessageTransmitterV2:     common.HexToAddress("0x81D40F21F12A8F0E3252Bccb954D722d4c464B64"),
	TokenMinterV2:            common.HexToAddress("0xfd78EE919681417d192449715b2594ab58f5D002"),
	BaseUSDC:                 common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"),
	HyperEVMUSDC:             common.HexToAddress("0xb88339CB7199b77E23DB6E890353E22632Ba630f"),
	CctpForwarder:            common.HexToAddress("0xb21D281DEdb17AE5B501F6AA8256fe38C4e45757"),
	CoreDepositWallet:        common.HexToAddress("0x6B9E773128f453f5c2C60935Ee2DE2CBc5390A24"),
	SolanaUSDC:               sol.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"),
	SolanaMessageTransmitter: sol.MustPublicKeyFromBase58("CCTPV2Sm4AdWt5296sk4P66VBZ7bEhcARwFaaS9YPbeC"),
	SolanaTokenMessenger:     sol.MustPublicKeyFromBase58("CCTPV2vPZJS2u2BBsUoscuikbYjnpFmbFsvVuJdgUMQe"),
	IrisBaseURL:              "https://iris-api.circle.com",
}

// testnetAddresses is the sandbox set: Base Sepolia, Solana devnet and HyperEVM testnet.
var testnetAddresses = Addresses{
	Network:                  Testnet,
	TokenMessengerV2:         common.HexToAddress("0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA"),
	MessageTransmitterV2:     common.HexToAddress("0xE737e5cEBEEBa77EFE34D4aa090756590b1CE275"),
	TokenMinterV2:            common.HexToAddress("0xb43db544E2c27092c107639Ad201b3dEfAbcF192"),
	BaseUSDC:                 common.HexToAddress("0x036CbD53842c5426634e7929541eC2318f3dCF7e"),
	HyperEVMUSDC:             common.HexToAddress("0x2B3370eE501B4a559b57D449569354196457D8Ab"),
	CctpForwarder:            common.HexToAddress("0x02e39ECb8368b41bF68FF99ff351aC9864e5E2a2"),
	CoreDepositWallet:        common.HexToAddress("0x0B80659a4076E9E93C7DbE0f10675A16a3e5C206"),
	SolanaUSDC:               sol.MustPublicKeyFromBase58("4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"),
	SolanaMessageTransmitter: sol.MustPublicKeyFromBase58("CCTPV2Sm4AdWt5296sk4P66VBZ7bEhcARwFaaS9YPbeC"),
	SolanaTokenMessenger:     sol.MustPublicKeyFromBase58("CCTPV2vPZJS2u2BBsUoscuikbYjnpFmbFsvVuJdgUMQe"),
	IrisBaseURL:              "https://iris-api-sandbox.circle.com",
}

// AddressesFor returns the address set for a network and whether the network is known.
func AddressesFor(n Network) (Addresses, bool) {
	switch n {
	case Mainnet:
		return mainnetAddresses, true
	case Testnet:
		return testnetAddresses, true
	default:
		return Addresses{}, false
	}
}

// DomainForChain maps a chain.id from the wallet schema to its CCTP domain.
func DomainForChain(chainID string) (Domain, bool) {
	switch chainID {
	case "base", "base_sepolia":
		return DomainBase, true
	case "solana", "solana_devnet":
		return DomainSolana, true
	case "hyperevm", "hyperevm_testnet", "hypercore", "hypercore_testnet":
		return DomainHyperEVM, true
	default:
		return 0, false
	}
}
