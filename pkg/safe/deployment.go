// Contract addresses for Safe v1.4.1 and the Allowance Module v0.1.1, verified on 2026-12-04 against
// safe-global/safe-deployments and safe-global/safe-modules-deployments, and by eth_getCode on Base
// mainnet (8453) and Base Sepolia (84532). The Allowance Module is not listed for 84532 in the
// deployments repo but the same bytecode is deployed at the same address there.

package safe

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

var ErrUnknownChain = errors.New("safe: no deployment for this chain")

// Deployment is the set of Safe contracts on one chain.
type Deployment struct {
	ChainID           int64
	Singleton         common.Address
	ProxyFactory      common.Address
	FallbackHandler   common.Address
	MultiSendCallOnly common.Address
	AllowanceModule   common.Address
}

// canonical141 is the Safe v1.4.1 canonical deployment shared by Base and Base Sepolia.
var canonical141 = Deployment{
	Singleton:         common.HexToAddress("0x29fcB43b46531BcA003ddC8FCB67FFE91900C762"),
	ProxyFactory:      common.HexToAddress("0x4e1DCf7AD4e460CfD30791CCC4F9c8a4f820ec67"),
	FallbackHandler:   common.HexToAddress("0xfd0732Dc9E303f09fCEf3a7388Ad10A83459Ec99"),
	MultiSendCallOnly: common.HexToAddress("0x9641d764fc13c8B624c04430C7356C1C7C8102e2"),
	AllowanceModule:   common.HexToAddress("0xAA46724893dedD72658219405185Fb0Fc91e091C"),
}

// Base is the deployment on Base mainnet.
var Base = withChain(canonical141, 8453)

// BaseSepolia is the deployment on Base Sepolia.
var BaseSepolia = withChain(canonical141, 84532)

// withChain returns a copy of d for the given chain id.
func withChain(d Deployment, chainID int64) Deployment {
	d.ChainID = chainID
	return d
}

// DeploymentFor returns the deployment for a chain id.
func DeploymentFor(chainID *big.Int) (Deployment, error) {
	switch {
	case chainID == nil:
		return Deployment{}, ErrUnknownChain
	case chainID.Cmp(big.NewInt(Base.ChainID)) == 0:
		return Base, nil
	case chainID.Cmp(big.NewInt(BaseSepolia.ChainID)) == 0:
		return BaseSepolia, nil
	}
	return Deployment{}, ErrUnknownChain
}
