// The deposit package's database reads and writes: one asset, the address of one wallet of ours, the
// attribution of one transfer, and the page of a business's unattributed transfers, newest first.

package deposit

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// loadAsset reads one asset.
func loadAsset(ctx context.Context, db bun.IDB, id int) (model.Asset, error) {
	var a model.Asset
	if err := db.NewSelect().Model(&a).Where("id = ?", id).Scan(ctx); err != nil {
		return a, fmt.Errorf("deposit: load asset %d: %w", id, err)
	}
	return a, nil
}

// depositAddress reads the address of a business deposit address.
func depositAddress(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (string, error) {
	var address string
	err := db.NewSelect().Model((*model.BusinessDepositAddress)(nil)).Column("address").
		Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx, &address)
	if err != nil {
		return "", fmt.Errorf("deposit: load deposit address %s: %w", id, err)
	}
	return address, nil
}

// customerAddress reads the address of a customer wallet.
func customerAddress(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (string, error) {
	var address string
	err := db.NewSelect().Model((*model.CustomerWallet)(nil)).Column("address").
		Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx, &address)
	if err != nil {
		return "", fmt.Errorf("deposit: load customer wallet %s: %w", id, err)
	}
	return address, nil
}

// platformAddress reads the address of one of our own wallets.
func platformAddress(ctx context.Context, db bun.IDB, id uuid.UUID) (string, error) {
	var address string
	err := db.NewSelect().Model((*model.PlatformWallet)(nil)).Column("address").
		Where("id = ?", id).Scan(ctx, &address)
	if err != nil {
		return "", fmt.Errorf("deposit: load platform wallet %s: %w", id, err)
	}
	return address, nil
}

// claimAttribution records whose a transfer is if nobody has yet, and reports whether this call did it; the row
// lock the update takes makes a second caller wait and then find the transfer already handled.
func claimAttribution(ctx context.Context, db bun.IDB, id uuid.UUID, attribution string) (bool, error) {
	res, err := db.NewUpdate().Model((*model.OnchainTransfer)(nil)).
		Set("attribution = ?", attribution).
		Set("updated_at = now()").
		Where("id = ?", id).
		Where("attribution = 'pending'").
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("deposit: set attribution of %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// listUnattributed returns one page of the app's unattributed transfers, newest first, with one extra row to tell if more follow.
func listUnattributed(ctx context.Context, db bun.IDB, appID int, page store.Page) ([]model.OnchainTransfer, error) {
	var rows []model.OnchainTransfer
	q := db.NewSelect().Model(&rows).
		Where("app_id = ?", appID).
		Where("attribution = 'unattributed'")
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	if err := q.Order("id desc").Limit(int64(page.Limit) + 1).Scan(ctx); err != nil {
		return nil, fmt.Errorf("deposit: list unattributed: %w", err)
	}
	return rows, nil
}
