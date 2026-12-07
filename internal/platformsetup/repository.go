// Database queries for platform wallets, reserve signers, spending limits and float rules. Inserts skip rows
// that already exist and report whether they wrote one, so a retried request finds the first row. Status moves
// only apply while the row is still in the status they expect. Database errors become the store's shared errors.
// Only status and bookkeeping columns are ever updated: addresses are written once, as the grants require.

package platformsetup

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the platform wallet statuses and roles the setup routes use.
const (
	statusProvisioning = "provisioning"
	statusActive       = "active"
	statusPaused       = "paused"
	statusProposed     = "proposed"
	statusRemoved      = "removed"
	statusRevoked      = "revoked"
	roleReserve        = "reserve"
	roleTill           = "till"
	roleGas            = "gas"
	roleBuilder        = "builder"
)

// walletFilter narrows the wallet list by role and chain.
type walletFilter struct {
	Role    string
	ChainID string
}

// repository holds every database query the setup routes run.
type repository struct{}

// chain loads one chain row.
func (repository) chain(ctx context.Context, db bun.IDB, id string) (model.Chain, error) {
	var c model.Chain
	err := db.NewSelect().Model(&c).Where("id = ?", id).Scan(ctx)
	return c, store.Wrap(err)
}

// asset loads one asset row.
func (repository) asset(ctx context.Context, db bun.IDB, id int) (model.Asset, error) {
	var a model.Asset
	err := db.NewSelect().Model(&a).Where("id = ?", id).Scan(ctx)
	return a, store.Wrap(err)
}

// insertWallet adds a platform wallet unless one with the same unique values exists, and reports whether it did.
func (repository) insertWallet(ctx context.Context, db bun.IDB, w *model.PlatformWallet) (bool, error) {
	res, err := db.NewInsert().Model(w).On("conflict do nothing").Exec(ctx)
	if err != nil {
		return false, store.Wrap(err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// wallet loads one platform wallet, locking it for the rest of the transaction when lock is true.
func (repository) wallet(ctx context.Context, db bun.IDB, id uuid.UUID, lock bool) (model.PlatformWallet, error) {
	var w model.PlatformWallet
	q := db.NewSelect().Model(&w).Where("id = ?", id)
	if lock {
		q = q.For("update")
	}
	return w, store.Wrap(q.Scan(ctx))
}

// walletByPrivyID loads the platform wallet that holds one Privy wallet.
func (repository) walletByPrivyID(ctx context.Context, db bun.IDB, privyWalletID string) (model.PlatformWallet, error) {
	var w model.PlatformWallet
	err := db.NewSelect().Model(&w).Where("privy_wallet_id = ?", privyWalletID).Scan(ctx)
	return w, store.Wrap(err)
}

// liveReserve loads the reserve of one chain that is not retired.
func (repository) liveReserve(ctx context.Context, db bun.IDB, chainID string) (model.PlatformWallet, error) {
	var w model.PlatformWallet
	err := db.NewSelect().Model(&w).Where("chain_id = ?", chainID).Where("role = 'reserve'").Where("status <> 'retired'").Scan(ctx)
	return w, store.Wrap(err)
}

// liveTill loads the till on one chain at one address that is not retired.
func (repository) liveTill(ctx context.Context, db bun.IDB, chainID, address string) (model.PlatformWallet, error) {
	var w model.PlatformWallet
	err := db.NewSelect().Model(&w).
		Where("chain_id = ?", chainID).Where("address = ?", address).Where("role = 'till'").Where("status <> 'retired'").
		Scan(ctx)
	return w, store.Wrap(err)
}

// listWallets returns one page of platform wallets, oldest first, with one extra row to detect a next page.
func (repository) listWallets(ctx context.Context, db bun.IDB, f walletFilter, page store.Page) ([]model.PlatformWallet, error) {
	var rows []model.PlatformWallet
	q := db.NewSelect().Model(&rows).OrderExpr("id asc").Limit(int64(page.Limit) + 1)
	if f.Role != "" {
		q = q.Where("role = ?", f.Role)
	}
	if f.ChainID != "" {
		q = q.Where("chain_id = ?", f.ChainID)
	}
	if page.After != uuid.Nil {
		q = q.Where("id > ?", page.After)
	}
	return rows, store.Wrap(q.Scan(ctx))
}

// activateWallet moves a wallet from provisioning to active; an active wallet is left as it is.
func (repository) activateWallet(ctx context.Context, db bun.IDB, id uuid.UUID, now time.Time) error {
	_, err := db.NewUpdate().Model((*model.PlatformWallet)(nil)).
		Set("status = 'active'").Set("activated_at = ?", now).Set("updated_at = ?", now).
		Where("id = ?", id).Where("status = 'provisioning'").Exec(ctx)
	return store.Wrap(err)
}

// pauseWallet moves an active wallet to paused with a reason.
func (repository) pauseWallet(ctx context.Context, db bun.IDB, id uuid.UUID, reason string, now time.Time) error {
	return store.Affected(db.NewUpdate().Model((*model.PlatformWallet)(nil)).
		Set("status = 'paused'").Set("paused_reason = ?", reason).Set("updated_at = ?", now).
		Where("id = ?", id).Where("status = 'active'").Exec(ctx))
}

// resumeWallet moves a paused wallet back to active and clears the reason.
func (repository) resumeWallet(ctx context.Context, db bun.IDB, id uuid.UUID, now time.Time) error {
	return store.Affected(db.NewUpdate().Model((*model.PlatformWallet)(nil)).
		Set("status = 'active'").Set("paused_reason = null").Set("updated_at = ?", now).
		Where("id = ?", id).Where("status = 'paused'").Exec(ctx))
}

// insertSigner adds a proposed signer unless the same address is already live on the reserve, and reports whether it did.
func (repository) insertSigner(ctx context.Context, db bun.IDB, s *model.PlatformWalletSigner) (bool, error) {
	res, err := db.NewInsert().Model(s).On("conflict do nothing").Exec(ctx)
	if err != nil {
		return false, store.Wrap(err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// signer loads one signer of a reserve.
func (repository) signer(ctx context.Context, db bun.IDB, walletID, signerID uuid.UUID) (model.PlatformWalletSigner, error) {
	var row model.PlatformWalletSigner
	err := db.NewSelect().Model(&row).Where("id = ?", signerID).Where("platform_wallet_id = ?", walletID).Scan(ctx)
	return row, store.Wrap(err)
}

// liveSignerByAddress loads the signer of a reserve with this address that has not been removed.
func (repository) liveSignerByAddress(ctx context.Context, db bun.IDB, walletID uuid.UUID, address string) (model.PlatformWalletSigner, error) {
	var row model.PlatformWalletSigner
	err := db.NewSelect().Model(&row).Where("platform_wallet_id = ?", walletID).
		Where("signer_address = ?", address).Where("status <> 'removed'").Scan(ctx)
	return row, store.Wrap(err)
}

// activateSignerAddresses marks the proposed signers of a reserve with these addresses as active.
func (repository) activateSignerAddresses(ctx context.Context, db bun.IDB, walletID uuid.UUID, addresses []string, now time.Time) error {
	if len(addresses) == 0 {
		return nil
	}
	_, err := db.NewUpdate().Model((*model.PlatformWalletSigner)(nil)).
		Set("status = 'active'").Set("added_at = ?", now).Set("updated_at = ?", now).
		Where("platform_wallet_id = ?", walletID).Where("signer_address in (?)", bun.In(addresses)).
		Where("status = 'proposed'").Exec(ctx)
	return store.Wrap(err)
}

// retireSignerAddresses marks the active signers of a reserve with these addresses as removed.
func (repository) retireSignerAddresses(ctx context.Context, db bun.IDB, walletID uuid.UUID, addresses []string, by uuid.UUID, now time.Time) error {
	if len(addresses) == 0 {
		return nil
	}
	_, err := db.NewUpdate().Model((*model.PlatformWalletSigner)(nil)).
		Set("status = 'removed'").Set("removed_at = ?", now).Set("changed_by = ?", by).Set("updated_at = ?", now).
		Where("platform_wallet_id = ?", walletID).Where("signer_address in (?)", bun.In(addresses)).
		Where("status = 'active'").Exec(ctx)
	return store.Wrap(err)
}

// liveSigners returns the signers of a reserve that have not been removed, oldest first.
func (repository) liveSigners(ctx context.Context, db bun.IDB, walletID uuid.UUID) ([]model.PlatformWalletSigner, error) {
	var rows []model.PlatformWalletSigner
	err := db.NewSelect().Model(&rows).Where("platform_wallet_id = ?", walletID).Where("status <> 'removed'").OrderExpr("id asc").Scan(ctx)
	return rows, store.Wrap(err)
}

// activateSigners marks every proposed signer of a reserve as active.
func (repository) activateSigners(ctx context.Context, db bun.IDB, walletID uuid.UUID, now time.Time) error {
	_, err := db.NewUpdate().Model((*model.PlatformWalletSigner)(nil)).
		Set("status = 'active'").Set("added_at = ?", now).Set("updated_at = ?", now).
		Where("platform_wallet_id = ?", walletID).Where("status = 'proposed'").Exec(ctx)
	return store.Wrap(err)
}

// removeSigner marks one proposed signer of a reserve as removed.
func (repository) removeSigner(ctx context.Context, db bun.IDB, walletID, signerID, by uuid.UUID, now time.Time) error {
	return store.Affected(db.NewUpdate().Model((*model.PlatformWalletSigner)(nil)).
		Set("status = 'removed'").Set("removed_at = ?", now).Set("changed_by = ?", by).Set("updated_at = ?", now).
		Where("id = ?", signerID).Where("platform_wallet_id = ?", walletID).Where("status = 'proposed'").Exec(ctx))
}

// insertLimit adds a proposed spending limit unless a live one exists for the same reserve, till and asset.
func (repository) insertLimit(ctx context.Context, db bun.IDB, l *model.ReserveSpendingLimit) error {
	_, err := db.NewInsert().Model(l).On("conflict do nothing").Exec(ctx)
	return store.Wrap(err)
}

// liveLimit loads the live spending limit of one reserve, till and asset.
func (repository) liveLimit(ctx context.Context, db bun.IDB, reserveID, tillID uuid.UUID, assetID int) (model.ReserveSpendingLimit, error) {
	var l model.ReserveSpendingLimit
	err := db.NewSelect().Model(&l).
		Where("reserve_wallet_id = ?", reserveID).Where("till_wallet_id = ?", tillID).
		Where("asset_id = ?", assetID).Where("status <> 'revoked'").Scan(ctx)
	return l, store.Wrap(err)
}

// limit loads one spending limit, locking it for the rest of the transaction when lock is true.
func (repository) limit(ctx context.Context, db bun.IDB, id uuid.UUID, lock bool) (model.ReserveSpendingLimit, error) {
	var l model.ReserveSpendingLimit
	q := db.NewSelect().Model(&l).Where("id = ?", id)
	if lock {
		q = q.For("update")
	}
	return l, store.Wrap(q.Scan(ctx))
}

// listLimits returns the spending limits that are not revoked, oldest first.
func (repository) listLimits(ctx context.Context, db bun.IDB) ([]model.ReserveSpendingLimit, error) {
	var rows []model.ReserveSpendingLimit
	err := db.NewSelect().Model(&rows).Where("status <> 'revoked'").OrderExpr("id asc").Scan(ctx)
	return rows, store.Wrap(err)
}

// markLimitSynced records that the chain holds the limit exactly as stored, and makes it active.
func (repository) markLimitSynced(ctx context.Context, db bun.IDB, id uuid.UUID, onchainRef string, now time.Time) error {
	_, err := db.NewUpdate().Model((*model.ReserveSpendingLimit)(nil)).
		Set("status = 'active'").Set("onchain_ref = ?", onchainRef).Set("synced_at = ?", now).
		Set("drift_detected_at = null").Set("updated_at = ?", now).
		Where("id = ?", id).Where("status <> 'revoked'").Exec(ctx)
	return store.Wrap(err)
}

// markLimitRevoked records that the chain no longer holds a limit.
func (repository) markLimitRevoked(ctx context.Context, db bun.IDB, id uuid.UUID, now time.Time) error {
	_, err := db.NewUpdate().Model((*model.ReserveSpendingLimit)(nil)).
		Set("status = 'revoked'").Set("revoked_at = ?", now).Set("updated_at = ?", now).
		Where("id = ?", id).Where("status <> 'revoked'").Exec(ctx)
	return store.Wrap(err)
}

// markLimitDrift stamps the first time an active limit was found to differ from the chain.
func (repository) markLimitDrift(ctx context.Context, db bun.IDB, id uuid.UUID, now time.Time) error {
	_, err := db.NewUpdate().Model((*model.ReserveSpendingLimit)(nil)).
		Set("drift_detected_at = coalesce(drift_detected_at, ?)", now).Set("updated_at = ?", now).
		Where("id = ?", id).Where("status = 'active'").Exec(ctx)
	return store.Wrap(err)
}

// upsertFloatRule writes a till's float rule for one asset, replacing the one already there.
func (repository) upsertFloatRule(ctx context.Context, db bun.IDB, r *model.TillFloatRule) error {
	_, err := db.NewInsert().Model(r).
		On("conflict (till_wallet_id, asset_id) do update").
		Set("source_wallet_id = excluded.source_wallet_id").
		Set("low_water = excluded.low_water").
		Set("target = excluded.target").
		Set("high_water = excluded.high_water").
		Set("max_per_transfer = excluded.max_per_transfer").
		Set("max_per_day = excluded.max_per_day").
		Set("changed_by = excluded.changed_by").
		Set("updated_at = excluded.updated_at").
		Returning("*").Exec(ctx)
	return store.Wrap(err)
}

// floatRules returns every float rule of one till.
func (repository) floatRules(ctx context.Context, db bun.IDB, tillID uuid.UUID) ([]model.TillFloatRule, error) {
	var rows []model.TillFloatRule
	err := db.NewSelect().Model(&rows).Where("till_wallet_id = ?", tillID).OrderExpr("asset_id asc").Scan(ctx)
	return rows, store.Wrap(err)
}

// floatRule loads a till's float rule for one asset.
func (repository) floatRule(ctx context.Context, db bun.IDB, tillID uuid.UUID, assetID int) (model.TillFloatRule, error) {
	var r model.TillFloatRule
	err := db.NewSelect().Model(&r).Where("till_wallet_id = ?", tillID).Where("asset_id = ?", assetID).Scan(ctx)
	return r, store.Wrap(err)
}
