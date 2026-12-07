// Loads a leg with its movement, chain and asset and resolves both ends of the movement to addresses. The sender
// is the one wallet the movement leaves from: a platform wallet, a customer wallet, a customer's venue account
// (signed for by the customer's own EVM wallet, which shares its address) or a business deposit address. The
// receiver is whichever single destination column the movement has set.

package signing

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// load reads the leg, its movement, chain and asset, and resolves the sender and the receiving address.
func load(ctx context.Context, db bun.IDB, legID uuid.UUID) (Prepared, error) {
	var p Prepared
	if err := db.NewSelect().Model(&p.Leg).Where("id = ?", legID).Scan(ctx); err != nil {
		return p, fmt.Errorf("signing: read leg: %w", err)
	}
	if err := db.NewSelect().Model(&p.Movement).Where("id = ?", p.Leg.MovementID).Scan(ctx); err != nil {
		return p, fmt.Errorf("signing: read movement: %w", err)
	}
	if err := db.NewSelect().Model(&p.Chain).Where("id = ?", p.Leg.ChainID).Scan(ctx); err != nil {
		return p, fmt.Errorf("signing: read chain: %w", err)
	}
	if err := db.NewSelect().Model(&p.Asset).Where("id = ?", p.Movement.AssetID).Scan(ctx); err != nil {
		return p, fmt.Errorf("signing: read asset: %w", err)
	}
	from, err := sender(ctx, db, p.Movement)
	if err != nil {
		return p, err
	}
	p.From = from
	if p.To, err = receiver(ctx, db, p.Movement); err != nil {
		return p, err
	}
	return p, nil
}

// Sender resolves the wallet the movement leaves from, for callers that run the gate themselves.
func Sender(ctx context.Context, db bun.IDB, mv model.Movement) (Party, error) {
	return sender(ctx, db, mv)
}

// sender resolves the wallet the movement leaves from.
func sender(ctx context.Context, db bun.IDB, mv model.Movement) (Party, error) {
	switch {
	case mv.FromPlatformWalletID != nil:
		var w model.PlatformWallet
		if err := db.NewSelect().Model(&w).Where("id = ?", *mv.FromPlatformWalletID).Scan(ctx); err != nil {
			return Party{}, fmt.Errorf("signing: read platform wallet: %w", err)
		}
		return Party{Address: ledger.Value(w.Address), PrivyWalletID: ledger.Value(w.PrivyWalletID), PlatformWalletID: &w.ID, PlatformRole: w.Role, Status: w.Status, Kind: kindPlatform}, nil
	case mv.FromCustomerWalletID != nil:
		var w model.CustomerWallet
		if err := db.NewSelect().Model(&w).Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.FromCustomerWalletID).Scan(ctx); err != nil {
			return Party{}, fmt.Errorf("signing: read customer wallet: %w", err)
		}
		return Party{Address: w.Address, PrivyWalletID: w.PrivyWalletID, Status: w.Status, Kind: ownerCustomer}, nil
	case mv.FromVenueAccountID != nil:
		return venueSender(ctx, db, mv)
	case mv.FromDepositAddressID != nil:
		var d model.BusinessDepositAddress
		if err := db.NewSelect().Model(&d).Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.FromDepositAddressID).Scan(ctx); err != nil {
			return Party{}, fmt.Errorf("signing: read deposit address: %w", err)
		}
		return Party{Address: d.Address, PrivyWalletID: d.PrivyWalletID, Status: "active", Kind: kindDeposit}, nil
	}
	return Party{}, fmt.Errorf("signing: movement %s has no source", mv.ID)
}

// venueSender resolves a customer's venue account to the customer's EVM wallet that signs for it.
func venueSender(ctx context.Context, db bun.IDB, mv model.Movement) (Party, error) {
	var va model.VenueAccount
	if err := db.NewSelect().Model(&va).Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.FromVenueAccountID).Scan(ctx); err != nil {
		return Party{}, fmt.Errorf("signing: read venue account: %w", err)
	}
	var w model.CustomerWallet
	err := db.NewSelect().Model(&w).
		Where("app_id = ?", va.AppID).
		Where("customer_id = ?", va.CustomerID).
		Where("chain_family = 'evm'").
		Where("address = ?", strings.ToLower(va.AccountAddress)).
		Scan(ctx)
	if err != nil {
		return Party{}, fmt.Errorf("signing: find wallet for venue account: %w", err)
	}
	return Party{Address: va.AccountAddress, PrivyWalletID: w.PrivyWalletID, Status: w.Status, Kind: ownerCustomer}, nil
}

// receiver resolves the one destination the movement names to an address.
func receiver(ctx context.Context, db bun.IDB, mv model.Movement) (string, error) {
	var address string
	var err error
	switch {
	case mv.ToPlatformWalletID != nil:
		err = db.NewSelect().Table("platform_wallet").Column("address").Where("id = ?", *mv.ToPlatformWalletID).Scan(ctx, &address)
	case mv.ToCustomerWalletID != nil:
		err = db.NewSelect().Table("customer_wallet").Column("address").Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.ToCustomerWalletID).Scan(ctx, &address)
	case mv.ToVenueAccountID != nil:
		err = db.NewSelect().Table("venue_account").Column("account_address").Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.ToVenueAccountID).Scan(ctx, &address)
	case mv.ToPayoutDestinationID != nil:
		err = db.NewSelect().Table("payout_destination").Column("address").Where("app_id = ?", *mv.AppID).Where("id = ?", *mv.ToPayoutDestinationID).Scan(ctx, &address)
	case mv.ToExternalAddress != nil:
		address = *mv.ToExternalAddress
	}
	if err != nil {
		return "", fmt.Errorf("signing: read destination: %w", err)
	}
	if address == "" {
		return "", fmt.Errorf("signing: movement %s has no destination address", mv.ID)
	}
	return address, nil
}
