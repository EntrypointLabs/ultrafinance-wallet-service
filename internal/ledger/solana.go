// Where a customer's Solana USDC sits in the ledger. A customer has one Solana wallet shared by every Solana venue,
// so its USDC is one venue_holding: the one of their Jupiter venue account. Funding, returns and Jupiter and World
// trades all book against it. A venue that keeps USDC in an account of its own, such as a Phoenix trader account, has
// its own venue_holding, and PostVenueCollateral moves USDC between the two as a venue_transfer.

package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// SolanaWalletVenue is the venue whose account's venue_holding holds the USDC in a customer's Solana wallet; it is provisioning.VenueJupiter.
const SolanaWalletVenue = "jupiter"

var ErrNoSolanaWallet = errors.New("ledger: customer has no Solana wallet account")

var ErrBadCollateral = errors.New("ledger: venue collateral needs another venue's account, a reference and a positive amount")

// VenueCollateral is one move of a customer's USDC between their Solana wallet and a venue account of its own, such as a Phoenix trader account.
type VenueCollateral struct {
	Venue      model.VenueAccount
	AssetID    int
	Amount     model.Amount
	Withdraw   bool
	Ref        string
	MovementID *uuid.UUID
}

// SolanaWalletHolding returns the venue_holding of a customer's Solana wallet USDC, opening it if needed.
func SolanaWalletHolding(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, assetID int) (model.LedgerAccount, error) {
	var va model.VenueAccount
	err := db.NewSelect().Model(&va).Where("app_id = ?", appID).Where("customer_id = ?", customerID).
		Where("venue = ?", SolanaWalletVenue).Scan(ctx)
	if err != nil {
		return model.LedgerAccount{}, fmt.Errorf("%w: %v", ErrNoSolanaWallet, err)
	}
	return EnsureAccount(ctx, db, AccountKey{
		Kind: AccountVenueHolding, Unit: "USDC", AssetID: &assetID, AppID: &appID, VenueAccountID: &va.ID,
	})
}

// PostVenueCollateral posts a venue_transfer from the Solana wallet holding to the venue account's holding (back on Withdraw), keyed by Ref so a retry posts once.
func PostVenueCollateral(ctx context.Context, db bun.IDB, c VenueCollateral) (uuid.UUID, error) {
	if c.Venue.Venue == SolanaWalletVenue || c.Ref == "" || c.Amount.Sign() <= 0 {
		return uuid.Nil, ErrBadCollateral
	}
	wallet, err := SolanaWalletHolding(ctx, db, c.Venue.AppID, c.Venue.CustomerID, c.AssetID)
	if err != nil {
		return uuid.Nil, err
	}
	venue, err := EnsureAccount(ctx, db, AccountKey{
		Kind: AccountVenueHolding, Unit: "USDC", AssetID: &c.AssetID, AppID: &c.Venue.AppID, VenueAccountID: &c.Venue.ID,
	})
	if err != nil {
		return uuid.Nil, err
	}
	debit, credit, way := venue, wallet, "deposit"
	if c.Withdraw {
		debit, credit, way = wallet, venue, "withdraw"
	}
	return Post(ctx, db, PostRequest{
		Kind: KindVenueTransfer, AppID: &c.Venue.AppID, CustomerID: &c.Venue.CustomerID,
		IdempotencyKey: Key(KindVenueTransfer, c.Venue.ID, way, c.Ref), MovementID: c.MovementID, ExternalRef: c.Ref,
		Entries: []Entry{
			{AccountID: debit.ID, Direction: Debit, Amount: c.Amount},
			{AccountID: credit.ID, Direction: Credit, Amount: c.Amount},
		},
	})
}
