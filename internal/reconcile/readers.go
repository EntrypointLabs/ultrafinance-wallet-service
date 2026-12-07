// Balance readers for each chain family, built on the wallet's chain clients. EVM reads the token or native
// balance at the current head block; Solana reads the owner's associated USDC token account, adds the tokens it
// holds at cost and reports the slot it was read at; HyperCore reads the account's withdrawable USDC (unified
// account) and reports the time Hyperliquid answered, in milliseconds, since HyperCore has no block number to give.
// Phoenix reads a trader's settled collateral less the funding settled into it, which the ledger does not book, and
// refuses while Phoenix shows trades or collateral moves the settlement worker has not booked yet.

package reconcile

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
)

// These are the chain families readers are keyed by, as chain.family stores them; a reader keyed by a chain id
// is used first, so each EVM chain can have its own.
const (
	FamilyEVM       = "evm"
	FamilySolana    = "solana"
	FamilyHyperCore = "hypercore"
)

// tokenPrograms are the SPL Token program, which owns USDC token accounts on Solana, and Token-2022, which some traded tokens use.
var tokenPrograms = []string{sol.TokenProgramID.String(), sol.Token2022ProgramID.String()}

// EVMChain is the part of the EVM client an EVM reader needs.
type EVMChain interface {
	Head(ctx context.Context) (evm.BlockRef, error)
	TokenBalance(ctx context.Context, token, owner common.Address, block *big.Int) (*big.Int, error)
	NativeBalance(ctx context.Context, owner common.Address, block *big.Int) (*big.Int, error)
}

// SolanaChain is the part of the Solana client a Solana reader needs.
type SolanaChain interface {
	TokenBalance(ctx context.Context, tokenAccount string) (*big.Int, uint64, error)
}

// HyperCoreVenue is the part of the Hyperliquid client a HyperCore reader needs.
type HyperCoreVenue interface {
	Balances(ctx context.Context, account string) (venue.AccountState, error)
}

// FindATA returns the associated token account of an owner for a mint under a token program.
type FindATA func(owner, mint, tokenProgram string) (string, error)

// EVMReader reads token and native balances on one EVM chain.
type EVMReader struct {
	Chain EVMChain
}

// Read returns the holding's balance at the chain's current head block.
func (r EVMReader) Read(ctx context.Context, h Holding) (Reading, error) {
	head, err := r.Chain.Head(ctx)
	if err != nil {
		return Reading{}, err
	}
	block := new(big.Int).SetUint64(head.Number)
	owner := common.HexToAddress(*h.Address)
	var bal *big.Int
	if h.Asset.IsNative {
		bal, err = r.Chain.NativeBalance(ctx, owner, block)
	} else {
		bal, err = r.Chain.TokenBalance(ctx, common.HexToAddress(*h.Asset.ContractAddress), owner, block)
	}
	if err != nil {
		return Reading{}, err
	}
	return Reading{Amount: fromBig(bal), Block: int64(head.Number)}, nil
}

// SolanaReader reads USDC token account balances on Solana.
type SolanaReader struct {
	Chain   SolanaChain
	FindATA FindATA
}

// Read returns the owner's USDC plus each position's cost scaled by the share of its quantity the chain shows, and the slot the USDC was read at.
func (r SolanaReader) Read(ctx context.Context, h Holding) (Reading, error) {
	if h.Asset.IsNative {
		return Reading{}, ErrUnsupported
	}
	account, err := r.FindATA(*h.Address, *h.Asset.ContractAddress, tokenPrograms[0])
	if err != nil {
		return Reading{}, err
	}
	bal, slot, err := r.Chain.TokenBalance(ctx, account)
	if err != nil {
		return Reading{}, err
	}
	total := new(big.Int).Set(bal)
	for _, p := range h.Positions {
		held, err := r.tokenHeld(ctx, *h.Address, p.Mint)
		if err != nil {
			return Reading{}, err
		}
		atCost := new(big.Int).Mul(p.Cost.BigInt(), held)
		total.Add(total, atCost.Quo(atCost, p.Quantity.BigInt()))
	}
	return Reading{Amount: fromBig(total), Block: int64(slot)}, nil
}

// tokenHeld returns how much of a mint the owner's associated token accounts hold, under either token program.
func (r SolanaReader) tokenHeld(ctx context.Context, owner, mint string) (*big.Int, error) {
	total := new(big.Int)
	for _, program := range tokenPrograms {
		account, err := r.FindATA(owner, mint, program)
		if err != nil {
			return nil, err
		}
		bal, _, err := r.Chain.TokenBalance(ctx, account)
		if err != nil {
			return nil, err
		}
		total.Add(total, bal)
	}
	return total, nil
}

// RewardsVenue reads the rewards an account has earned on Hyperliquid and not yet claimed.
type RewardsVenue interface {
	UnclaimedRewards(ctx context.Context, account string) (string, error)
}

// HyperCoreReader reads withdrawable USDC of HyperCore accounts, and for the builder wallet its unclaimed fees too.
type HyperCoreReader struct {
	Venue   HyperCoreVenue
	Rewards RewardsVenue
}

// builderRole is the platform wallet role whose fees wait as unclaimed rewards until it claims them.
const builderRole = "builder"

// Read returns the account's withdrawable USDC in the asset's base units and the time it was read; the builder
// wallet's unclaimed rewards are added, since the ledger books its fees when the fills happen.
func (r HyperCoreReader) Read(ctx context.Context, h Holding) (Reading, error) {
	st, err := r.Venue.Balances(ctx, *h.Address)
	if err != nil {
		return Reading{}, err
	}
	amount, err := model.ParseUnitsDown(st.Withdrawable, h.Asset.Decimals)
	if err != nil {
		return Reading{}, fmt.Errorf("reconcile: withdrawable %q: %w", st.Withdrawable, err)
	}
	if h.WalletRole != nil && *h.WalletRole == builderRole && r.Rewards != nil {
		raw, err := r.Rewards.UnclaimedRewards(ctx, *h.Address)
		if err != nil {
			return Reading{}, err
		}
		unclaimed, err := model.ParseUnitsDown(raw, h.Asset.Decimals)
		if err != nil {
			return Reading{}, fmt.Errorf("reconcile: unclaimed rewards %q: %w", raw, err)
		}
		amount = amount.Add(unclaimed)
	}
	return Reading{Amount: amount, Block: st.Time.UnixMilli()}, nil
}

// PhoenixVenue is the part of Phoenix's API the Phoenix reader uses; settlement.PhoenixAPI is one.
type PhoenixVenue interface {
	settlement.PhoenixVenue
	Balance(ctx context.Context, account string) (settlement.PhoenixBalance, error)
}

// PhoenixReader reads what the ledger should hold for a customer's Phoenix trader account.
type PhoenixReader struct {
	Venue PhoenixVenue
}

// phoenixStreams are the settlement streams that book a Phoenix account; an event newer than a stream's cursor is not booked yet.
var phoenixStreams = []string{settlement.StreamPhoenixTrades, settlement.StreamPhoenixCollateral, settlement.StreamPhoenixFunding}

// Read returns the trader's settled collateral over all subaccounts, in the asset's base units, at the slot Phoenix
// read it. That collateral holds deposits less withdrawals, realised pnl less fees and settled funding, which the
// phoenix_collateral, phoenix_trades and phoenix_funding streams book, so it is compared with the ledger as it is.
// It refuses with ErrInFlight while Phoenix shows a trade, collateral move or funding payment newer than its
// stream's cursor, or a stream is stalled, since the ledger has not booked that yet.
func (r PhoenixReader) Read(ctx context.Context, h Holding) (Reading, error) {
	balance, err := r.Venue.Balance(ctx, *h.Address)
	if err != nil {
		return Reading{}, err
	}
	if err := r.unbooked(ctx, h); err != nil {
		return Reading{}, err
	}
	amount, err := model.ParseUnitsDown(balance.Collateral.String(), h.Asset.Decimals)
	if err != nil {
		return Reading{}, fmt.Errorf("reconcile: phoenix collateral %s: %w", balance.Collateral, err)
	}
	return Reading{Amount: amount, Block: int64(balance.Slot)}, nil
}

// unbooked refuses with ErrInFlight when a Phoenix stream is stalled or Phoenix has a trade, collateral move or funding payment newer than the stream's cursor.
func (r PhoenixReader) unbooked(ctx context.Context, h Holding) error {
	for _, stream := range phoenixStreams {
		c := h.cursor(stream)
		if c.Stalled {
			return fmt.Errorf("%w: settlement stream %s is stalled", ErrInFlight, stream)
		}
		since := time.UnixMilli(c.SyncedToMS)
		var times []time.Time
		switch stream {
		case settlement.StreamPhoenixTrades:
			trades, err := r.Venue.Trades(ctx, *h.Address, since)
			if err != nil {
				return err
			}
			for _, t := range trades {
				times = append(times, t.Time)
			}
		case settlement.StreamPhoenixCollateral:
			moves, err := r.Venue.Collateral(ctx, *h.Address, since)
			if err != nil {
				return err
			}
			for _, m := range moves {
				times = append(times, m.Time)
			}
		case settlement.StreamPhoenixFunding:
			payments, err := r.Venue.Funding(ctx, *h.Address, since)
			if err != nil {
				return err
			}
			for _, f := range payments {
				times = append(times, f.Time)
			}
		}
		for _, at := range times {
			if at.UnixMilli() > c.SyncedToMS {
				return fmt.Errorf("%w: Phoenix has %s events the ledger has not booked", ErrInFlight, stream)
			}
		}
	}
	return nil
}

// fromBig turns a chain balance into a ledger amount.
func fromBig(n *big.Int) model.Amount {
	return model.MustAmount(n.String())
}
