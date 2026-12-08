// Package safe builds and reads Safe multisigs; this reader reads a deployed Safe and the Allowance Module through any
// Caller, to check a deployment landed where predicted, fetch the next SafeTx nonce and see how much spending limit is
// left before a till pulls.
package safe

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

var ErrBadResponse = errors.New("safe: unexpected contract response")

// Caller runs a read-only contract call at a block, nil meaning the latest.
type Caller interface {
	Call(ctx context.Context, to common.Address, data []byte, block *big.Int) ([]byte, error)
}

// Reader reads Safe and Allowance Module state on one chain.
type Reader struct {
	caller     Caller
	deployment Deployment
}

// NewReader returns a Reader for a deployment.
func NewReader(c Caller, d Deployment) *Reader {
	return &Reader{caller: c, deployment: d}
}

// call packs a Safe method, calls it on the Safe and unpacks its single result.
func (r *Reader) call(ctx context.Context, safe common.Address, method string, args ...any) (any, error) {
	data, err := safeABI.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("safe: pack %s: %w", method, err)
	}
	out, err := r.caller.Call(ctx, safe, data, nil)
	if err != nil {
		return nil, err
	}
	vals, err := safeABI.Unpack(method, out)
	if err != nil || len(vals) != 1 {
		return nil, ErrBadResponse
	}
	return vals[0], nil
}

// Nonce returns the Safe's next SafeTx nonce.
func (r *Reader) Nonce(ctx context.Context, safe common.Address) (*big.Int, error) {
	v, err := r.call(ctx, safe, "nonce")
	if err != nil {
		return nil, err
	}
	n, ok := v.(*big.Int)
	if !ok {
		return nil, ErrBadResponse
	}
	return n, nil
}

// Threshold returns how many owners must sign.
func (r *Reader) Threshold(ctx context.Context, safe common.Address) (uint64, error) {
	v, err := r.call(ctx, safe, "getThreshold")
	if err != nil {
		return 0, err
	}
	n, ok := v.(*big.Int)
	if !ok {
		return 0, ErrBadResponse
	}
	return n.Uint64(), nil
}

// Owners returns the Safe's owners.
func (r *Reader) Owners(ctx context.Context, safe common.Address) ([]common.Address, error) {
	v, err := r.call(ctx, safe, "getOwners")
	if err != nil {
		return nil, err
	}
	o, ok := v.([]common.Address)
	if !ok {
		return nil, ErrBadResponse
	}
	return o, nil
}

// ModuleEnabled reports whether the Allowance Module is enabled on the Safe.
func (r *Reader) ModuleEnabled(ctx context.Context, safe common.Address) (bool, error) {
	v, err := r.call(ctx, safe, "isModuleEnabled", r.deployment.AllowanceModule)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, ErrBadResponse
	}
	return b, nil
}

// Allowance returns a delegate's stored allowance for a token on the Safe.
func (r *Reader) Allowance(ctx context.Context, safe, delegate, token common.Address) (Allowance, error) {
	data, err := GetTokenAllowanceData(safe, delegate, token)
	if err != nil {
		return Allowance{}, err
	}
	out, err := r.caller.Call(ctx, r.deployment.AllowanceModule, data, nil)
	if err != nil {
		return Allowance{}, err
	}
	return DecodeAllowance(out)
}
