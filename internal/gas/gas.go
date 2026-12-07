// Records what each confirmed leg paid in gas and books it. RecordFee stamps the fee on the leg and posts gas_spend
// (our expense, out of the wallet that sent the leg, in native coin); Charge then settles gas_charge, the same cost
// in USDC at a recorded price, or parks the leg in gas_charge_pending while no price exists.

package gas

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

var ErrLegNotConfirmed = errors.New("gas: leg has not landed or reverted on chain yet")

var ErrFeeConflict = errors.New("gas: leg already has a different fee recorded")

var ErrPayerUnknown = errors.New("gas: the leg's signer is not one of our wallets")

var ErrNotNative = errors.New("gas: fee asset is not a native coin")

// chargeUnit is the unit gas is charged to businesses in.
const chargeUnit = "USDC"

// Prices gives the price of one whole coin of one unit in another; it is the fee package's, shared so both price alike.
type Prices = fees.Prices

// Recorder books gas paid by our wallets and charges it to businesses.
type Recorder struct {
	db             *bun.DB
	prices         Prices
	fees           *fees.Service
	chargeDecimals int32
}

// NewRecorder returns a recorder that settles charges through settle; chargeDecimals is how many decimals a USDC ledger amount carries, 6 for USDC.
func NewRecorder(db *bun.DB, prices Prices, settle *fees.Service, chargeDecimals int32) *Recorder {
	return &Recorder{db: db, prices: prices, fees: settle, chargeDecimals: chargeDecimals}
}

// payer is the wallet that paid a leg's gas and the business it belongs to, if any.
type payer struct {
	key   ledger.AccountKey
	appID *int
}

// RecordFee stamps the fee on a leg that reached the chain, confirmed or reverted, and posts gas_spend under the leg's
// row lock, so any number of replicas post it once.
func (r *Recorder) RecordFee(ctx context.Context, legID uuid.UUID, feeAssetID int, fee model.Amount) error {
	return store.InTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		var leg model.MovementLeg
		if err := tx.NewSelect().Model(&leg).Where("id = ?", legID).For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("gas: lock leg: %w", err)
		}
		if !slices.Contains(settled, leg.Status) {
			return ErrLegNotConfirmed
		}
		if err := stampFee(ctx, tx, leg, feeAssetID, fee); err != nil {
			return err
		}
		if fee.IsZero() {
			return nil
		}
		var asset model.Asset
		if err := tx.NewSelect().Model(&asset).Where("id = ?", feeAssetID).Scan(ctx); err != nil {
			return fmt.Errorf("gas: read fee asset: %w", err)
		}
		if !asset.IsNative {
			return ErrNotNative
		}
		p, err := findPayer(ctx, tx, leg, asset)
		if err != nil {
			return err
		}
		return postSpend(ctx, tx, leg, asset, p, fee)
	})
}

// stampFee writes the fee on the leg once; the same fee again is accepted, a different one refused.
func stampFee(ctx context.Context, tx bun.Tx, leg model.MovementLeg, feeAssetID int, fee model.Amount) error {
	if leg.FeeAmount != nil {
		if leg.FeeAmount.Cmp(fee) != 0 || leg.FeeAssetID == nil || *leg.FeeAssetID != feeAssetID {
			return ErrFeeConflict
		}
		return nil
	}
	_, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
		Set("fee_amount = ?", fee).
		Set("fee_asset_id = ?", feeAssetID).
		Set("updated_at = now()").
		Where("id = ?", leg.ID).
		Where("fee_amount is null").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("gas: stamp fee: %w", err)
	}
	return nil
}

// findPayer finds which of our wallets signed the leg on its chain: a platform wallet, a deposit address or a customer wallet.
func findPayer(ctx context.Context, db bun.IDB, leg model.MovementLeg, asset model.Asset) (payer, error) {
	base := ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: asset.Unit, AssetID: &asset.ID}
	var pw model.PlatformWallet
	err := db.NewSelect().Model(&pw).Where("chain_id = ?", leg.ChainID).Where("address = ?", leg.SignerAddress).Scan(ctx)
	if err == nil {
		base.PlatformWalletID = &pw.ID
		return payer{key: base}, nil
	}
	var da model.BusinessDepositAddress
	err = db.NewSelect().Model(&da).Where("chain_id = ?", leg.ChainID).Where("address = ?", leg.SignerAddress).Scan(ctx)
	if err == nil {
		base.AppID, base.DepositAddressID = &da.AppID, &da.ID
		return payer{key: base, appID: &da.AppID}, nil
	}
	var cw model.CustomerWallet
	err = db.NewSelect().Model(&cw).Where("address = ?", leg.SignerAddress).Scan(ctx)
	if err == nil {
		base.AppID, base.CustomerWalletID = &cw.AppID, &cw.ID
		return payer{key: base, appID: &cw.AppID}, nil
	}
	return payer{}, ErrPayerUnknown
}

// postSpend posts gas_spend: our expense in native coin, out of the paying wallet's holding.
func postSpend(ctx context.Context, tx bun.Tx, leg model.MovementLeg, asset model.Asset, p payer, fee model.Amount) error {
	expense, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: asset.Unit})
	if err != nil {
		return err
	}
	holding, err := ledger.EnsureAccount(ctx, tx, p.key)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind:           ledger.KindGasSpend,
		AppID:          p.appID,
		IdempotencyKey: ledger.Key(ledger.KindGasSpend, leg.ID),
		MovementID:     &leg.MovementID,
		ActorType:      ledger.ActorSystem,
		Entries: []ledger.Entry{
			{AccountID: expense.ID, Direction: ledger.Debit, Amount: fee},
			{AccountID: holding.ID, Direction: ledger.Credit, Amount: fee},
		},
	})
	return err
}

// Charge settles gas_charge for a business's leg at the current price, from the fee held for it first; the key makes it once per leg
// across replicas. While the coin has no price it records the leg in gas_charge_pending and returns ErrPriceUnavailable.
func (r *Recorder) Charge(ctx context.Context, legID uuid.UUID) error {
	key := ledger.Key(ledger.KindGasCharge, legID)
	if done, err := posted(ctx, r.db, key); err != nil || done {
		if done {
			return markCharged(ctx, r.db, legID)
		}
		return err
	}
	var leg model.MovementLeg
	if err := r.db.NewSelect().Model(&leg).Where("id = ?", legID).Scan(ctx); err != nil {
		return fmt.Errorf("gas: read leg: %w", err)
	}
	if leg.FeeAmount == nil || leg.FeeAssetID == nil || leg.FeeAmount.IsZero() {
		return nil
	}
	var mv model.Movement
	if err := r.db.NewSelect().Model(&mv).Where("id = ?", leg.MovementID).Scan(ctx); err != nil {
		return fmt.Errorf("gas: read movement: %w", err)
	}
	if mv.AppID == nil {
		return nil
	}
	var asset model.Asset
	if err := r.db.NewSelect().Model(&asset).Where("id = ?", *leg.FeeAssetID).Scan(ctx); err != nil {
		return fmt.Errorf("gas: read fee asset: %w", err)
	}
	price, err := fees.PriceOf(ctx, r.prices, asset.Unit)
	if errors.Is(err, fees.ErrPriceUnavailable) {
		if err := park(ctx, r.db, leg, *mv.AppID); err != nil {
			return err
		}
		return fmt.Errorf("gas: %w", err)
	}
	if err != nil {
		return fmt.Errorf("gas: %w", err)
	}
	amount := fees.Convert(*leg.FeeAmount, int32(asset.Decimals), price.Rate, r.chargeDecimals)
	ref, _ := fees.RefOf(mv)
	return store.InTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		err := r.fees.Settle(ctx, tx, fees.Charge{
			Kind: ledger.KindGasCharge, Ref: ref, MovementID: &leg.MovementID, Key: key,
			Amount: amount, Rate: price.Rate, RateSource: price.Source,
		})
		if err != nil {
			return err
		}
		return markCharged(ctx, tx, legID)
	})
}

// park records a business leg's unpriced gas in gas_charge_pending once, however many replicas try.
func park(ctx context.Context, db bun.IDB, leg model.MovementLeg, appID int) error {
	row := model.GasChargePending{MovementLegID: leg.ID, AppID: appID, FeeAssetID: *leg.FeeAssetID, FeeAmount: *leg.FeeAmount}
	if _, err := db.NewInsert().Model(&row).On("conflict (movement_leg_id) do nothing").Exec(ctx); err != nil {
		return fmt.Errorf("gas: record pending charge: %w", err)
	}
	return nil
}

// markCharged stamps a waiting leg as charged; a leg that never waited is left alone.
func markCharged(ctx context.Context, db bun.IDB, legID uuid.UUID) error {
	_, err := db.NewUpdate().Model((*model.GasChargePending)(nil)).
		Set("charged_at = now()").
		Where("movement_leg_id = ?", legID).
		Where("charged_at is null").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("gas: mark pending charge: %w", err)
	}
	return nil
}

// posted reports whether a ledger transaction with this idempotency key already exists.
func posted(ctx context.Context, db bun.IDB, key string) (bool, error) {
	n, err := db.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", key).Count(ctx)
	if err != nil {
		return false, fmt.Errorf("gas: look up %s: %w", key, err)
	}
	return n > 0, nil
}
