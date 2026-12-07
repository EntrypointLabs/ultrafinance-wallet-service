// Deterministic deployment of a Safe proxy through SafeProxyFactory.createProxyWithNonce.
// The address is CREATE2(factory, keccak(keccak(initializer) ++ saltNonce), keccak(proxyCreationCode ++ singleton)),
// so fixed owners, threshold and deploy_salt always predict, and deploy, the same Safe.

package safe

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	ErrNoOwners       = errors.New("safe: at least one owner is required")
	ErrBadThreshold   = errors.New("safe: threshold must be between 1 and the number of owners")
	ErrZeroOwner      = errors.New("safe: owner address is zero")
	ErrDuplicateOwner = errors.New("safe: owner listed twice")
	ErrEmptySalt      = errors.New("safe: deploy salt is empty")
)

// proxyCreationCode is SafeProxyFactory v1.4.1 proxyCreationCode(), read from Base and Base Sepolia on 2026-12-04.
var proxyCreationCode = common.FromHex("0x608060405234801561001057600080fd5b506040516101e63803806101e68339818101604052602081101561003357600080fd5b8101908080519060200190929190505050600073ffffffffffffffffffffffffffffffffffffffff168173ffffffffffffffffffffffffffffffffffffffff1614156100ca576040517f08c379a00000000000000000000000000000000000000000000000000000000081526004018080602001828103825260228152602001806101c46022913960400191505060405180910390fd5b806000806101000a81548173ffffffffffffffffffffffffffffffffffffffff021916908373ffffffffffffffffffffffffffffffffffffffff1602179055505060ab806101196000396000f3fe608060405273ffffffffffffffffffffffffffffffffffffffff600054167fa619486e0000000000000000000000000000000000000000000000000000000060003514156050578060005260206000f35b3660008037600080366000845af43d6000803e60008114156070573d6000fd5b3d6000f3fea264697066735822122003d1488ee65e08fa41e58e888a9865554c535f2c77126a82cb4c0f917f31441364736f6c63430007060033496e76616c69642073696e676c65746f6e20616464726573732070726f7669646564")

// SortedOwners checks an owner list and returns it sorted by address, so the same set always encodes the same way.
func SortedOwners(owners []common.Address, threshold uint64) ([]common.Address, error) {
	if len(owners) == 0 {
		return nil, ErrNoOwners
	}
	if threshold == 0 || threshold > uint64(len(owners)) {
		return nil, ErrBadThreshold
	}
	out := slices.Clone(owners)
	slices.SortFunc(out, func(a, b common.Address) int { return bytes.Compare(a.Bytes(), b.Bytes()) })
	for i, o := range out {
		if o == (common.Address{}) {
			return nil, ErrZeroOwner
		}
		if i > 0 && out[i-1] == o {
			return nil, ErrDuplicateOwner
		}
	}
	return out, nil
}

// SetupData encodes the Safe setup call for the given owners and threshold, with the deployment's fallback handler and no payment.
func SetupData(d Deployment, owners []common.Address, threshold uint64) ([]byte, error) {
	sorted, err := SortedOwners(owners, threshold)
	if err != nil {
		return nil, err
	}
	zero := common.Address{}
	data, err := safeABI.Pack("setup", sorted, new(big.Int).SetUint64(threshold), zero, []byte{}, d.FallbackHandler, zero, new(big.Int), zero)
	if err != nil {
		return nil, fmt.Errorf("safe: pack setup: %w", err)
	}
	return data, nil
}

// SaltNonce turns platform_wallet.deploy_salt into the uint256 salt nonce passed to the factory.
func SaltNonce(deploySalt string) (*big.Int, error) {
	if deploySalt == "" {
		return nil, ErrEmptySalt
	}
	return new(big.Int).SetBytes(crypto.Keccak256([]byte(deploySalt))), nil
}

// PredictAddress returns the address createProxyWithNonce will deploy for an initializer and salt nonce.
func PredictAddress(d Deployment, initializer []byte, saltNonce *big.Int) common.Address {
	salt := crypto.Keccak256Hash(crypto.Keccak256(initializer), common.LeftPadBytes(saltNonce.Bytes(), 32))
	initCode := append(slices.Clone(proxyCreationCode), common.LeftPadBytes(d.Singleton.Bytes(), 32)...)
	return crypto.CreateAddress2(d.ProxyFactory, salt, crypto.Keccak256(initCode))
}

// CreateProxyData encodes the factory call that deploys the Safe; send it to d.ProxyFactory from any funded address.
func CreateProxyData(d Deployment, initializer []byte, saltNonce *big.Int) ([]byte, error) {
	data, err := factoryABI.Pack("createProxyWithNonce", d.Singleton, initializer, saltNonce)
	if err != nil {
		return nil, fmt.Errorf("safe: pack createProxyWithNonce: %w", err)
	}
	return data, nil
}

// Plan is a ready-to-send deployment: its predicted address and the factory calldata.
type Plan struct {
	Address  common.Address
	Factory  common.Address
	Calldata []byte
}

// PlanDeployment builds the deployment of a Safe with the given owners, threshold and deploy salt.
func PlanDeployment(d Deployment, owners []common.Address, threshold uint64, deploySalt string) (Plan, error) {
	initializer, err := SetupData(d, owners, threshold)
	if err != nil {
		return Plan{}, err
	}
	nonce, err := SaltNonce(deploySalt)
	if err != nil {
		return Plan{}, err
	}
	calldata, err := CreateProxyData(d, initializer, nonce)
	if err != nil {
		return Plan{}, err
	}
	return Plan{Address: PredictAddress(d, initializer, nonce), Factory: d.ProxyFactory, Calldata: calldata}, nil
}
