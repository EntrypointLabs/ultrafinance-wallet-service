// Package seed holds the chain and asset rows for mainnet and testnet, and Apply, which inserts the chosen network's
// missing rows and returns the asset ids. The migrate command runs it after the SQL migrations, and so does the test
// database helper, so tests and deployments use the same rows.
package seed

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
)

var ErrDecimalsMismatch = errors.New("seed: asset already exists with different decimals")

// These are the chain ids every deployment uses; 002's checks name solana and hypercore directly.
const (
	ChainBase      = "base"
	ChainSolana    = "solana"
	ChainHyperEVM  = "hyperevm"
	ChainHyperCore = "hypercore"
)

// These are the network names Apply accepts.
const (
	Mainnet = string(cctp.Mainnet)
	Testnet = string(cctp.Testnet)
)

// hyperCoreUSDCIndex is USDC's token index on HyperCore, kept in contract_address as the schema says.
const hyperCoreUSDCIndex = "0"

// Assets holds the id of every seeded asset.
type Assets struct {
	USDCBase      int
	USDCSolana    int
	USDCHyperEVM  int
	USDCHyperCore int
	ETHBase       int
	SOLSolana     int
	HYPEHyperEVM  int
}

// network holds what differs between mainnet and testnet.
type network struct {
	baseChainID     int64
	hyperEVMChainID int64
	baseConfirm     int
	solanaConfirm   int
}

// networks lists the chain ids and confirmation counts per network.
var networks = map[cctp.Network]network{
	cctp.Mainnet: {baseChainID: 8453, hyperEVMChainID: 999, baseConfirm: 12, solanaConfirm: 32},
	cctp.Testnet: {baseChainID: 84532, hyperEVMChainID: 998, baseConfirm: 1, solanaConfirm: 1},
}

// Apply inserts the named network's chains and assets when missing and returns the asset ids.
func Apply(ctx context.Context, db bun.IDB, name string) (Assets, error) {
	n, ok := networks[cctp.Network(name)]
	addrs, known := cctp.AddressesFor(cctp.Network(name))
	if !ok || !known {
		return Assets{}, fmt.Errorf("seed: unknown network %q", name)
	}
	chains := []model.Chain{
		{ID: ChainBase, Family: "evm", Network: name, EVMChainID: &n.baseChainID, CCTPDomain: domain(cctp.DomainBase), ConfirmationsRequired: n.baseConfirm},
		{ID: ChainSolana, Family: "solana", Network: name, CCTPDomain: domain(cctp.DomainSolana), ConfirmationsRequired: n.solanaConfirm},
		{ID: ChainHyperEVM, Family: "evm", Network: name, EVMChainID: &n.hyperEVMChainID, CCTPDomain: domain(cctp.DomainHyperEVM), ConfirmationsRequired: 1},
		{ID: ChainHyperCore, Family: "hypercore", Network: name, ConfirmationsRequired: 0},
	}
	for i := range chains {
		if _, err := db.NewInsert().Model(&chains[i]).On("conflict (id) do nothing").Exec(ctx); err != nil {
			return Assets{}, fmt.Errorf("seed: chain %s: %w", chains[i].ID, err)
		}
	}
	var out Assets
	steps := []struct {
		dst      *int
		chain    string
		symbol   string
		contract string
		decimals int16
	}{
		{&out.USDCBase, ChainBase, "USDC", strings.ToLower(addrs.BaseUSDC.Hex()), 6},
		{&out.USDCSolana, ChainSolana, "USDC", addrs.SolanaUSDC.String(), 6},
		{&out.USDCHyperEVM, ChainHyperEVM, "USDC", strings.ToLower(addrs.HyperEVMUSDC.Hex()), 6},
		{&out.USDCHyperCore, ChainHyperCore, "USDC", hyperCoreUSDCIndex, 6},
		{&out.ETHBase, ChainBase, "ETH", "", 18},
		{&out.SOLSolana, ChainSolana, "SOL", "", 9},
		{&out.HYPEHyperEVM, ChainHyperEVM, "HYPE", "", 18},
	}
	for _, s := range steps {
		id, err := asset(ctx, db, s.chain, s.symbol, s.contract, s.decimals)
		if err != nil {
			return Assets{}, err
		}
		*s.dst = id
	}
	return out, nil
}

// asset inserts one asset when missing and returns its id; an existing row with other decimals is refused, never silently kept.
func asset(ctx context.Context, db bun.IDB, chain, symbol, contract string, decimals int16) (int, error) {
	row := model.Asset{ChainID: chain, Symbol: symbol, Unit: symbol, Decimals: decimals, IsNative: contract == ""}
	if contract != "" {
		row.ContractAddress = &contract
	}
	_, err := db.NewInsert().Model(&row).On("conflict (chain_id, contract_address) do nothing").Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("seed: asset %s on %s: %w", symbol, chain, err)
	}
	var got model.Asset
	q := db.NewSelect().Model(&got).Column("id", "decimals").Where("chain_id = ?", chain)
	if contract == "" {
		q = q.Where("contract_address is null")
	} else {
		q = q.Where("contract_address = ?", contract)
	}
	if err := q.Scan(ctx); err != nil {
		return 0, fmt.Errorf("seed: read asset %s on %s: %w", symbol, chain, err)
	}
	if got.Decimals != decimals {
		return 0, fmt.Errorf("%w: %s on %s has %d decimals, want %d", ErrDecimalsMismatch, symbol, chain, got.Decimals, decimals)
	}
	return got.ID, nil
}

// domain returns a CCTP domain as the int the chain row stores.
func domain(d cctp.Domain) *int {
	v := int(d)
	return &v
}
