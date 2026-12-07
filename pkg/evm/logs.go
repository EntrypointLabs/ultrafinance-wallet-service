// Searching a chain's history for logs since a moment. FirstBlockSince finds the first block at or after a unix
// time by binary search over headers, never looking below a floor block; ScanLogs runs one log filter over a block
// range in fixed-size chunks so RPC range limits are respected.

package evm

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
)

// Headers reads block headers by number and the chain head; *Client is one.
type Headers interface {
	Head(ctx context.Context) (BlockRef, error)
	BlockAt(ctx context.Context, n uint64) (BlockRef, error)
}

// LogFilterer runs one eth_getLogs filter; *Client is one.
type LogFilterer interface {
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
}

// FilterLogs runs one eth_getLogs filter as given.
func (c *Client) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	logs, err := c.eth.FilterLogs(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("evm: get logs: %w", err)
	}
	return logs, nil
}

// FirstBlockSince returns the first block at or after unix time t, searching no lower than floor; covered is false
// when the floor block itself is already later than t, so blocks before the floor were not searched.
func FirstBlockSince(ctx context.Context, h Headers, t, floor uint64) (block uint64, covered bool, err error) {
	head, err := h.Head(ctx)
	if err != nil {
		return 0, false, err
	}
	if floor > head.Number {
		floor = head.Number
	}
	low, err := h.BlockAt(ctx, floor)
	if err != nil {
		return 0, false, err
	}
	if low.Time >= t {
		return floor, floor == 0, nil
	}
	lo, hi := floor, head.Number
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		b, err := h.BlockAt(ctx, mid)
		if err != nil {
			return 0, false, err
		}
		if b.Time >= t {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi, true, nil
}

// ScanLogs runs q over blocks from to to, inclusive, step blocks at a time, and returns every log that is not removed.
func ScanLogs(ctx context.Context, f LogFilterer, q ethereum.FilterQuery, from, to, step uint64) ([]types.Log, error) {
	if from > to {
		return nil, ErrBadRange
	}
	step = max(step, 1)
	var out []types.Log
	for start := from; start <= to; start += step {
		end := min(start+step-1, to)
		q.FromBlock, q.ToBlock = new(big.Int).SetUint64(start), new(big.Int).SetUint64(end)
		logs, err := f.FilterLogs(ctx, q)
		if err != nil {
			return nil, err
		}
		for _, l := range logs {
			if !l.Removed {
				out = append(out, l)
			}
		}
	}
	return out, nil
}
