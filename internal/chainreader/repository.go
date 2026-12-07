// The reader's database reads and writes. Each does one job: load the chain, its cursor, its assets and the
// addresses we own on it; insert or revive a transfer; find the movement leg behind a transfer, by its reference or
// else by sender, receiver and amount; mark rows reorged or confirmed; list rows to confirm, leaving out ones
// waiting out a failure; and move the cursor only when it still holds the value we read.

package chainreader

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the three kinds of address of ours a transfer can touch.
const (
	ownerPlatform = "platform"
	ownerDeposit  = "deposit"
	ownerCustomer = "customer"
)

// owned is one address of ours on a chain and the row it belongs to.
type owned struct {
	kind  string
	id    uuid.UUID
	appID *int
}

// loadChain reads one chain row.
func loadChain(ctx context.Context, db bun.IDB, id string) (model.Chain, error) {
	var c model.Chain
	if err := db.NewSelect().Model(&c).Where("id = ?", id).Scan(ctx); err != nil {
		return c, fmt.Errorf("chainreader: load chain %s: %w", id, err)
	}
	return c, nil
}

// loadCursor reads how far the reader has got on a chain, and whether it has started at all.
func loadCursor(ctx context.Context, db bun.IDB, chainID string) (model.ChainCursor, bool, error) {
	var c model.ChainCursor
	err := db.NewSelect().Model(&c).Where("chain_id = ?", chainID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, fmt.Errorf("chainreader: load cursor %s: %w", chainID, err)
	}
	return c, true, nil
}

// startCursor creates the chain's cursor if it does not exist yet.
func startCursor(ctx context.Context, db bun.IDB, chainID string, at Block) error {
	c := model.ChainCursor{ChainID: chainID, LastBlock: at.Number, LastBlockHash: at.Hash}
	if _, err := db.NewInsert().Model(&c).On("conflict (chain_id) do nothing").Exec(ctx); err != nil {
		return fmt.Errorf("chainreader: start cursor %s: %w", chainID, err)
	}
	return nil
}

// moveCursor moves the cursor from old to next and reports false when another reader moved it first.
func moveCursor(ctx context.Context, db bun.IDB, old model.ChainCursor, next Block) (bool, error) {
	res, err := db.NewUpdate().Model((*model.ChainCursor)(nil)).
		Set("last_block = ?", next.Number).
		Set("last_block_hash = ?", next.Hash).
		Set("updated_at = now()").
		Where("chain_id = ?", old.ChainID).
		Where("last_block = ?", old.LastBlock).
		Where("last_block_hash = ?", old.LastBlockHash).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("chainreader: move cursor %s: %w", old.ChainID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// loadAssets maps each asset's contract address on the chain to its id, lower case for EVM chains.
func loadAssets(ctx context.Context, db bun.IDB, chain model.Chain) (map[string]int, error) {
	var rows []model.Asset
	if err := db.NewSelect().Model(&rows).Where("chain_id = ?", chain.ID).Where("contract_address is not null").Scan(ctx); err != nil {
		return nil, fmt.Errorf("chainreader: load assets %s: %w", chain.ID, err)
	}
	out := make(map[string]int, len(rows))
	for _, a := range rows {
		out[normalize(chain, *a.ContractAddress)] = a.ID
	}
	return out, nil
}

// loadOwned reads every address of ours on the chain: platform wallets, business deposit addresses and customer wallets.
func loadOwned(ctx context.Context, db bun.IDB, chain model.Chain) (map[string]owned, error) {
	out := map[string]owned{}
	var platform []model.PlatformWallet
	if err := db.NewSelect().Model(&platform).Where("chain_id = ?", chain.ID).Where("address is not null").Scan(ctx); err != nil {
		return nil, fmt.Errorf("chainreader: load platform wallets: %w", err)
	}
	for _, w := range platform {
		out[normalize(chain, *w.Address)] = owned{kind: ownerPlatform, id: w.ID}
	}
	var deposits []model.BusinessDepositAddress
	if err := db.NewSelect().Model(&deposits).Where("chain_id = ?", chain.ID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("chainreader: load deposit addresses: %w", err)
	}
	for _, d := range deposits {
		out[normalize(chain, d.Address)] = owned{kind: ownerDeposit, id: d.ID, appID: &d.AppID}
	}
	var customers []model.CustomerWallet
	if err := db.NewSelect().Model(&customers).Where("chain_family = ?", customerFamily(chain)).Scan(ctx); err != nil {
		return nil, fmt.Errorf("chainreader: load customer wallets: %w", err)
	}
	for _, w := range customers {
		out[normalize(chain, w.Address)] = owned{kind: ownerCustomer, id: w.ID, appID: &w.AppID}
	}
	return out, nil
}

// legByTx returns the id of our movement leg that sent this transaction, if there is one.
func legByTx(ctx context.Context, db bun.IDB, chainID, txHash string) (*uuid.UUID, error) {
	var id uuid.UUID
	err := db.NewSelect().Model((*model.MovementLeg)(nil)).Column("id").
		Where("chain_id = ?", chainID).Where("tx_hash = ?", txHash).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("chainreader: find leg %s: %w", txHash, err)
	}
	return &id, nil
}

// legLookBack is how long before a transfer was seen the leg that sent it may have been opened.
const legLookBack = "24 hours"

// legByTransfer finds the one open or recent leg of ours that sent this amount from this sender to this receiver and has no transfer yet; with none or several it returns nil.
func legByTransfer(ctx context.Context, db bun.IDB, t model.OnchainTransfer) (*uuid.UUID, error) {
	var ids []uuid.UUID
	err := db.NewSelect().
		TableExpr("movement_leg AS l").
		ColumnExpr("l.id").
		Join("JOIN movement AS m ON m.id = l.movement_id").
		Join("LEFT JOIN venue_account AS va ON va.id = m.to_venue_account_id").
		Join("LEFT JOIN platform_wallet AS pw ON pw.id = m.to_platform_wallet_id").
		Where("l.chain_id = ?", t.ChainID).
		Where("lower(l.signer_address) = lower(?)", t.FromAddress).
		Where("lower(coalesce(va.account_address, pw.address)) = lower(?)", t.ToAddress).
		Where("m.amount = ?", t.Amount).
		Where("l.status in ('signing', 'broadcast', 'confirmed')").
		Where("l.created_at > ?::timestamptz - ?::interval", t.SeenAt, legLookBack).
		Where("not exists (select 1 from onchain_transfer o where o.movement_leg_id = l.id)").
		Limit(2).
		Scan(ctx, &ids)
	if err != nil {
		return nil, fmt.Errorf("chainreader: find leg for transfer %s: %w", t.ID, err)
	}
	if len(ids) != 1 {
		return nil, nil
	}
	return &ids[0], nil
}

// saveTransfer inserts a transfer once; seen again after a reorg, an unconfirmed row takes the new block.
func saveTransfer(ctx context.Context, db bun.IDB, row *model.OnchainTransfer) error {
	_, err := db.NewInsert().Model(row).
		On("conflict (chain_id, tx_hash, event_index) do update").
		Set("block_number = excluded.block_number").
		Set("block_hash = excluded.block_hash").
		Set("status = 'seen'").
		Set("updated_at = now()").
		Where("onchain_transfer.status <> 'confirmed'").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("chainreader: save transfer %s/%d: %w", row.TxHash, row.EventIndex, err)
	}
	return nil
}

// unconfirmed lists rows still waiting for confirmations up to and including block, leaving out rows waiting out a failure.
func unconfirmed(ctx context.Context, db bun.IDB, chainID string, upTo int64, limit int64) ([]model.OnchainTransfer, error) {
	var rows []model.OnchainTransfer
	q := db.NewSelect().Model(&rows).
		Where("chain_id = ?", chainID).
		Where("status = 'seen'").
		Where("block_number <= ?", upTo)
	err := backoff.Ready(q, confirmBackoff, "onchain_transfer.id").
		Order("block_number", "id").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("chainreader: list unconfirmed: %w", err)
	}
	return rows, nil
}

// recentRows lists rows not yet reorged in blocks after floor, for checking their block hashes.
func recentRows(ctx context.Context, db bun.IDB, chainID string, floor int64) ([]model.OnchainTransfer, error) {
	var rows []model.OnchainTransfer
	err := db.NewSelect().Model(&rows).
		Where("chain_id = ?", chainID).
		Where("status <> 'reorged'").
		Where("block_number > ?", floor).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("chainreader: list recent rows: %w", err)
	}
	return rows, nil
}

// markReorged marks the unconfirmed rows of one block, as it was hashed, as dropped by a reorg.
func markReorged(ctx context.Context, db bun.IDB, chainID string, block int64, hash string) error {
	_, err := db.NewUpdate().Model((*model.OnchainTransfer)(nil)).
		Set("status = 'reorged'").
		Set("updated_at = now()").
		Where("chain_id = ?", chainID).
		Where("block_number = ?", block).
		Where("block_hash = ?", hash).
		Where("status = 'seen'").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("chainreader: mark block %d reorged: %w", block, err)
	}
	return nil
}

// lockTransfer reads one transfer and holds its row until the transaction ends.
func lockTransfer(ctx context.Context, tx bun.Tx, id uuid.UUID) (model.OnchainTransfer, error) {
	var row model.OnchainTransfer
	if err := tx.NewSelect().Model(&row).Where("id = ?", id).For("update").Scan(ctx); err != nil {
		return row, fmt.Errorf("chainreader: lock transfer %s: %w", id, err)
	}
	return row, nil
}

// confirmTransfer stamps a transfer confirmed, with its leg and attribution when it matched one of our legs.
func confirmTransfer(ctx context.Context, tx bun.Tx, row *model.OnchainTransfer) error {
	_, err := tx.NewUpdate().Model(row).
		Column("status", "confirmed_at", "movement_leg_id", "attribution").
		Set("updated_at = now()").
		WherePK().
		Returning("*").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("chainreader: confirm transfer %s: %w", row.ID, err)
	}
	return nil
}

// normalize returns an address in the form the database stores: lower case everywhere except Solana, whose base58 is case sensitive.
func normalize(chain model.Chain, s string) string {
	if chain.Family == "solana" {
		return s
	}
	return strings.ToLower(s)
}

// customerFamily returns the customer_wallet chain family whose addresses live on this chain; HyperCore accounts are EVM addresses.
func customerFamily(chain model.Chain) string {
	if chain.Family == "solana" {
		return "solana"
	}
	return "evm"
}
