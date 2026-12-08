// Prices a business movement's fees in USDC base units before it is sent. Gas is the chain's current fee per
// unit of gas times a configured gas limit (or a configured lamport cost on Solana), converted from the native
// coin to USDC through Prices; Circle's fee comes from an Iris quote. A margin in basis points is added on top.

package fees

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
)

var ErrEstimateUnavailable = errors.New("fees: the fee for this movement cannot be estimated right now, so it is refused")

var ErrPriceUnavailable = errors.New("fees: no price source can price this coin yet")

// These are the on-chain actions a business movement can pay gas for.
const (
	ActionUSDCTransfer = "usdc_transfer"
	ActionCCTPBurn     = "cctp_burn"
)

// Unit is the unit every fee is held and charged in.
const Unit = "USDC"

// unitDecimals is how many decimals a USDC ledger amount carries.
const unitDecimals int32 = 6

// Prices gives the price of one whole coin of one unit in another and names its source; docs/IMPLEMENTATION.md states the contract.
type Prices interface {
	Rate(ctx context.Context, fromUnit, toUnit string) (decimal.Decimal, string, error)
}

// NoPrices is the Prices to wire until the fiat-value service exists: it prices nothing, so gas is recorded and charged later.
type NoPrices struct{}

// Rate always answers ErrPriceUnavailable.
func (NoPrices) Rate(context.Context, string, string) (decimal.Decimal, string, error) {
	return decimal.Decimal{}, "", ErrPriceUnavailable
}

// EVMFees gives an EVM chain's current fee per unit of gas; *evm.Client is one.
type EVMFees interface {
	SuggestFees(ctx context.Context) (evm.FeeQuote, error)
}

// CCTPQuoter gives Circle's current fees for a route; *cctp.Client is one.
type CCTPQuoter interface {
	Fees(ctx context.Context, q cctp.FeeQuery) ([]cctp.RouteFee, error)
}

// EstimatorConfig is the gas each action uses and the margin added to every estimate.
type EstimatorConfig struct {
	MarginBps      int64
	EVMGasLimits   map[string]uint64
	SolanaLamports map[string]uint64
}

// DefaultEstimatorConfig is a 50% margin, gas limits above what a USDC transfer or CCTP burn uses, and on Solana
// the signature fee plus the rent for creating the receiver's token account.
func DefaultEstimatorConfig() EstimatorConfig {
	return EstimatorConfig{
		MarginBps:      5000,
		EVMGasLimits:   map[string]uint64{ActionUSDCTransfer: 100_000, ActionCCTPBurn: 250_000},
		SolanaLamports: map[string]uint64{ActionUSDCTransfer: 2_044_280, ActionCCTPBurn: 3_000_000},
	}
}

// Estimator prices fees before a movement is sent.
type Estimator struct {
	db     bun.IDB
	prices Prices
	evm    map[string]EVMFees
	cctp   CCTPQuoter
	cfg    EstimatorConfig
}

// NewEstimator returns an estimator; evm is keyed by chain id and cctp may be nil when no CCTP route is quoted.
func NewEstimator(db bun.IDB, prices Prices, evm map[string]EVMFees, quoter CCTPQuoter, cfg EstimatorConfig) *Estimator {
	return &Estimator{db: db, prices: prices, evm: evm, cctp: quoter, cfg: cfg}
}

// Gas returns the estimated gas, in USDC base units with the margin, for one action on one chain; HyperCore actions cost no gas.
// It prices the coin before asking the chain for fees, so an unpriced coin fails fast with ErrPriceUnavailable.
func (e *Estimator) Gas(ctx context.Context, chainID, action string) (model.Amount, error) {
	var chain model.Chain
	if err := e.db.NewSelect().Model(&chain).Where("id = ?", chainID).Scan(ctx); err != nil {
		return model.Amount{}, fmt.Errorf("fees: read chain %s: %w", chainID, err)
	}
	if chain.Family == "hypercore" {
		return model.NewAmount(0), nil
	}
	var asset model.Asset
	err := e.db.NewSelect().Model(&asset).Where("chain_id = ?", chainID).Where("is_native").Where("status = 'active'").Scan(ctx)
	if err != nil {
		return model.Amount{}, fmt.Errorf("fees: read native coin of %s: %w", chainID, err)
	}
	rate, err := PriceOf(ctx, e.prices, asset.Unit)
	if err != nil {
		return model.Amount{}, fmt.Errorf("%w: %w", ErrEstimateUnavailable, err)
	}
	native, err := e.nativeCost(ctx, chain, action)
	if err != nil || native.IsZero() {
		return native, err
	}
	return e.withMargin(Convert(native, int32(asset.Decimals), rate.Rate, unitDecimals)), nil
}

// Price is one coin's price in USDC and the source it came from.
type Price struct {
	Rate   decimal.Decimal
	Source string
}

// PriceOf asks prices for one whole coin of unit in USDC and refuses an answer that is not positive or names no source.
func PriceOf(ctx context.Context, prices Prices, unit string) (Price, error) {
	if prices == nil {
		return Price{}, ErrPriceUnavailable
	}
	rate, source, err := prices.Rate(ctx, unit, Unit)
	if err != nil {
		return Price{}, fmt.Errorf("price %s: %w", unit, err)
	}
	if !rate.IsPositive() || source == "" {
		return Price{}, fmt.Errorf("price %s: source %q gave %s: %w", unit, source, rate, ErrPriceUnavailable)
	}
	return Price{Rate: rate, Source: source}, nil
}

// nativeCost is the action's cost in the chain's native coin base units.
func (e *Estimator) nativeCost(ctx context.Context, chain model.Chain, action string) (model.Amount, error) {
	switch chain.Family {
	case "solana":
		lamports, ok := e.cfg.SolanaLamports[action]
		if !ok {
			return model.Amount{}, fmt.Errorf("%w: no Solana cost set for %s", ErrEstimateUnavailable, action)
		}
		return model.MustAmount(new(big.Int).SetUint64(lamports).String()), nil
	case "evm":
		limit, ok := e.cfg.EVMGasLimits[action]
		client := e.evm[chain.ID]
		if !ok || client == nil {
			return model.Amount{}, fmt.Errorf("%w: no gas limit or RPC for %s on %s", ErrEstimateUnavailable, action, chain.ID)
		}
		quote, err := client.SuggestFees(ctx)
		if err != nil {
			return model.Amount{}, fmt.Errorf("%w: fees on %s: %w", ErrEstimateUnavailable, chain.ID, err)
		}
		cost := new(big.Int).Mul(quote.FeeCap, new(big.Int).SetUint64(limit))
		return model.MustAmount(cost.String()), nil
	}
	return model.Amount{}, fmt.Errorf("%w: unknown chain family %s", ErrEstimateUnavailable, chain.Family)
}

// Circle returns Circle's fee for burning amount on a route, with the margin; hyperCore adds the forwarding fee into HyperCore.
func (e *Estimator) Circle(ctx context.Context, src, dst cctp.Domain, amount model.Amount, fast, hyperCore bool) (model.Amount, error) {
	if e.cctp == nil {
		return model.Amount{}, fmt.Errorf("%w: no Circle fee source", ErrEstimateUnavailable)
	}
	quotes, err := e.cctp.Fees(ctx, cctp.FeeQuery{Source: src, Destination: dst, Forward: hyperCore, HyperCoreDeposit: hyperCore})
	if err != nil {
		return model.Amount{}, fmt.Errorf("%w: Circle fees: %w", ErrEstimateUnavailable, err)
	}
	finality := cctp.FinalityStandard
	if fast {
		finality = cctp.FinalityFast
	}
	quote, ok := cctp.FeeFor(quotes, finality)
	if !ok {
		return model.Amount{}, fmt.Errorf("%w: Circle has no quote for this speed", ErrEstimateUnavailable)
	}
	var forward *big.Int
	if quote.ForwardFee != nil {
		forward = big.NewInt(quote.ForwardFee.High)
	}
	fee := cctp.MaxFee(amount.BigInt(), quote.MinimumFeeBps, forward, e.cfg.MarginBps/100)
	return model.MustAmount(fee.String()), nil
}

// withMargin adds the configured margin, rounding up.
func (e *Estimator) withMargin(a model.Amount) model.Amount {
	v := new(big.Int).Mul(a.BigInt(), big.NewInt(10_000+e.cfg.MarginBps))
	v.Add(v, big.NewInt(9_999))
	return model.MustAmount(v.Quo(v, big.NewInt(10_000)).String())
}

// Convert turns base units of one coin into base units of another at a price per whole coin, rounding up so we never undercharge.
func Convert(amount model.Amount, fromDecimals int32, rate decimal.Decimal, toDecimals int32) model.Amount {
	v := decimal.NewFromBigInt(amount.BigInt(), -fromDecimals).Mul(rate).Shift(toDecimals).Ceil()
	return model.MustAmount(v.BigInt().String())
}
