// Books finished legs in the ledger: a same-chain sweep or refill when its only leg confirms, transit_send when a
// burn confirms, and transit_receive plus Circle's fee when the mint lands. Every key is built from the movement id,
// so a retry after a crash reposts nothing.

package transit

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
)

// RateSourceCCTP names where the USDC-for-USDC rate of a recharged Circle fee comes from.
const RateSourceCCTP = "cctp_attested_message"

// account creates or finds the ledger account for one end of a movement, for a given asset.
func account(ctx context.Context, db bun.IDB, end End, asset model.Asset) (model.LedgerAccount, error) {
	key := end.Account
	key.Unit = asset.Unit
	key.AssetID = &asset.ID
	return ledger.EnsureAccount(ctx, db, key)
}

// postSameChain books a confirmed sweep, till return or refill: the destination wallet gains what the source wallet lost.
func postSameChain(ctx context.Context, db bun.IDB, r route) error {
	kind := ledger.KindDepositSweep
	switch r.Movement.Kind {
	case KindReserveToTill:
		kind = ledger.KindReserveRefill
	case KindTillToReserve:
		kind = ledger.KindTillReturn
	}
	from, err := account(ctx, db, r.From, r.Asset)
	if err != nil {
		return err
	}
	to, err := account(ctx, db, r.To, r.Asset)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, db, ledger.PostRequest{
		Kind: kind, AppID: r.Movement.AppID, IdempotencyKey: ledger.Key(kind, r.Movement.ID), MovementID: &r.Movement.ID,
		Entries: []ledger.Entry{
			{AccountID: to.ID, Direction: ledger.Debit, Amount: r.Movement.Amount},
			{AccountID: from.ID, Direction: ledger.Credit, Amount: r.Movement.Amount},
		},
	})
	return err
}

// transitAccount is the CCTP in-transit account for the movement's source asset.
func transitAccount(ctx context.Context, db bun.IDB, asset model.Asset) (model.LedgerAccount, error) {
	return ledger.EnsureAccount(ctx, db, ledger.AccountKey{
		Kind: ledger.AccountInTransit, Unit: asset.Unit, AssetID: &asset.ID, TransitRoute: ledger.Ptr(ledger.TransitCCTP),
	})
}

// postBurn books a confirmed burn: the coins leave the source wallet and are in transit through CCTP.
func postBurn(ctx context.Context, db bun.IDB, r route) error {
	from, err := account(ctx, db, r.From, r.Asset)
	if err != nil {
		return err
	}
	transit, err := transitAccount(ctx, db, r.Asset)
	if err != nil {
		return err
	}
	_, err = ledger.Post(ctx, db, ledger.PostRequest{
		Kind: ledger.KindTransitSend, AppID: r.Movement.AppID, IdempotencyKey: ledger.Key(ledger.KindTransitSend, r.Movement.ID),
		MovementID: &r.Movement.ID,
		Entries: []ledger.Entry{
			{AccountID: transit.ID, Direction: ledger.Debit, Amount: r.Movement.Amount},
			{AccountID: from.ID, Direction: ledger.Credit, Amount: r.Movement.Amount},
		},
	})
	return err
}

// postMint books a landed mint: the destination gains what was minted and Circle's fee is our expense; it returns that fee.
func postMint(ctx context.Context, db bun.IDB, r route, msg cctp.Message) (model.Amount, error) {
	if msg.Amount == nil || msg.Amount.Cmp(r.Movement.Amount.BigInt()) != 0 {
		return model.Amount{}, ErrAmountMismatch
	}
	fee := model.NewAmount(0)
	if msg.FeeExecuted != nil {
		fee = model.MustAmount(msg.FeeExecuted.String())
	}
	minted := r.Movement.Amount.Sub(fee)
	destAsset, err := sameUnitAsset(ctx, db, r.To.ChainID, r.Asset.Unit)
	if err != nil {
		return model.Amount{}, err
	}
	to, err := account(ctx, db, r.To, destAsset)
	if err != nil {
		return model.Amount{}, err
	}
	transit, err := transitAccount(ctx, db, r.Asset)
	if err != nil {
		return model.Amount{}, err
	}
	entries := []ledger.Entry{
		{AccountID: transit.ID, Direction: ledger.Credit, Amount: r.Movement.Amount},
		{AccountID: to.ID, Direction: ledger.Debit, Amount: minted},
	}
	if fee.Sign() > 0 {
		expense, err := ledger.EnsureAccount(ctx, db, ledger.AccountKey{Kind: ledger.AccountPlatformExpense, Unit: r.Asset.Unit})
		if err != nil {
			return model.Amount{}, err
		}
		entries = append(entries, ledger.Entry{AccountID: expense.ID, Direction: ledger.Debit, Amount: fee})
	}
	if _, err := ledger.Post(ctx, db, ledger.PostRequest{
		Kind: ledger.KindTransitReceive, AppID: r.Movement.AppID, IdempotencyKey: ledger.Key(ledger.KindTransitReceive, r.Movement.ID),
		MovementID: &r.Movement.ID, Entries: entries,
	}); err != nil {
		return model.Amount{}, err
	}
	return fee, nil
}
