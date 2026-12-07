// The SafeTxs that change a Safe's owners: add one, remove one, or swap one for another. Each is a call from
// the Safe to itself, so the current owners must sign it. Safe keeps owners as a linked list, so removing or
// swapping names the owner before the one that changes, taken from getOwners in the order it returns them.

package safe

import (
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrNotOwner     = errors.New("safe: address is not an owner")
	ErrAlreadyOwner = errors.New("safe: address is already an owner")
)

// sentinelOwners is the head of the Safe's owner list, which comes before the first owner.
var sentinelOwners = common.HexToAddress("0x0000000000000000000000000000000000000001")

// ownerABI is the part of the Safe ABI that manages owners.
var ownerABI = mustABI(`[
{"type":"function","name":"addOwnerWithThreshold","inputs":[{"name":"owner","type":"address"},{"name":"_threshold","type":"uint256"}],"outputs":[]},
{"type":"function","name":"removeOwner","inputs":[{"name":"prevOwner","type":"address"},{"name":"owner","type":"address"},{"name":"_threshold","type":"uint256"}],"outputs":[]},
{"type":"function","name":"swapOwner","inputs":[{"name":"prevOwner","type":"address"},{"name":"oldOwner","type":"address"},{"name":"newOwner","type":"address"}],"outputs":[]}
]`)

// AddOwnerTx builds the SafeTx that adds owner to the Safe, whose current owners are owners, and keeps threshold.
func AddOwnerTx(safe common.Address, nonce *big.Int, owners []common.Address, owner common.Address, threshold uint64) (Transaction, error) {
	if slices.Index(owners, owner) >= 0 {
		return Transaction{}, ErrAlreadyOwner
	}
	if threshold == 0 || threshold > uint64(len(owners)+1) {
		return Transaction{}, ErrBadThreshold
	}
	return selfCall(safe, nonce, "addOwnerWithThreshold", owner, new(big.Int).SetUint64(threshold))
}

// RemoveOwnerTx builds the SafeTx that removes owner from the Safe, whose current owners are owners in getOwners order.
func RemoveOwnerTx(safe common.Address, nonce *big.Int, owners []common.Address, owner common.Address, threshold uint64) (Transaction, error) {
	prev, err := prevOwner(owners, owner)
	if err != nil {
		return Transaction{}, err
	}
	if threshold == 0 || threshold > uint64(len(owners)-1) {
		return Transaction{}, ErrBadThreshold
	}
	return selfCall(safe, nonce, "removeOwner", prev, owner, new(big.Int).SetUint64(threshold))
}

// SwapOwnerTx builds the SafeTx that replaces oldOwner with newOwner, given the current owners in getOwners order.
func SwapOwnerTx(safe common.Address, nonce *big.Int, owners []common.Address, oldOwner, newOwner common.Address) (Transaction, error) {
	prev, err := prevOwner(owners, oldOwner)
	if err != nil {
		return Transaction{}, err
	}
	if slices.Index(owners, newOwner) >= 0 {
		return Transaction{}, ErrAlreadyOwner
	}
	return selfCall(safe, nonce, "swapOwner", prev, oldOwner, newOwner)
}

// selfCall packs one owner-management call as a SafeTx from the Safe to itself.
func selfCall(safe common.Address, nonce *big.Int, method string, args ...any) (Transaction, error) {
	data, err := ownerABI.Pack(method, args...)
	if err != nil {
		return Transaction{}, fmt.Errorf("safe: pack %s: %w", method, err)
	}
	return Transaction{To: safe, Value: new(big.Int), Data: data, Operation: Call, Nonce: nonce}, nil
}

// prevOwner returns the owner that comes before owner in the Safe's list.
func prevOwner(owners []common.Address, owner common.Address) (common.Address, error) {
	i := slices.Index(owners, owner)
	switch {
	case i < 0:
		return common.Address{}, ErrNotOwner
	case i == 0:
		return sentinelOwners, nil
	}
	return owners[i-1], nil
}
