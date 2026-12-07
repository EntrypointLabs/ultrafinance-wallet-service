// Ledger statements for a business, read on the app's own connection and always filtered by its app id:
// treasury balances per unit, ledger transactions newest first with only the entries on the business's own
// accounts, and one of its accounts' entries newest first, paged by entry seq.

package staffledger

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// Statements reads a business's ledger.
type Statements struct {
	db bun.IDB
}

// NewStatements returns Statements reading through db, a uf_app connection.
func NewStatements(db bun.IDB) *Statements {
	return &Statements{db: db}
}

// ownerBalance is one owner account of a business and its balance.
type ownerBalance struct {
	Kind    string       `bun:"kind"`
	Unit    string       `bun:"unit"`
	Balance model.Amount `bun:"balance"`
}

// Treasury returns the business's treasury, fee revenue and held-for-payout balances per unit.
func (s *Statements) Treasury(ctx context.Context, appID int) ([]treasuryView, error) {
	var rows []ownerBalance
	err := s.db.NewSelect().
		TableExpr("ledger_account AS a").
		ColumnExpr("a.kind, a.unit, coalesce(b.balance, 0) AS balance").
		Join("LEFT JOIN account_balance AS b ON b.ledger_account_id = a.id").
		Where("a.app_id = ?", appID).
		Where("a.kind IN (?, ?, ?)", ledger.AccountBusinessTreasury, ledger.AccountBusinessFeeRevenue, ledger.AccountBusinessPayoutHeld).
		OrderExpr("a.unit").
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	index := map[string]int{}
	out := []treasuryView{}
	for _, r := range rows {
		i, ok := index[r.Unit]
		if !ok {
			out = append(out, treasuryView{Unit: r.Unit, Treasury: model.NewAmount(0), FeeRevenue: model.NewAmount(0), HeldForPayouts: model.NewAmount(0)})
			i = len(out) - 1
			index[r.Unit] = i
		}
		v := &out[i]
		switch r.Kind {
		case ledger.AccountBusinessTreasury:
			v.Treasury = v.Treasury.Add(r.Balance)
		case ledger.AccountBusinessFeeRevenue:
			v.FeeRevenue = v.FeeRevenue.Add(r.Balance)
		default:
			v.HeldForPayouts = v.HeldForPayouts.Add(r.Balance)
		}
	}
	return out, nil
}

// Transactions returns one page of the business's ledger transactions, newest first, fetching one extra row for the cursor.
func (s *Statements) Transactions(ctx context.Context, appID int, page store.Page) ([]transactionView, error) {
	var txs []model.LedgerTransaction
	q := s.db.NewSelect().Model(&txs).Where("app_id = ?", appID).OrderExpr("id DESC").Limit(int64(page.Limit + 1))
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	if len(txs) == 0 {
		return []transactionView{}, nil
	}
	ids := make([]uuid.UUID, 0, len(txs))
	for _, t := range txs {
		ids = append(ids, t.ID)
	}
	var entries []model.LedgerEntry
	err := s.db.NewSelect().Model(&entries).
		Join("JOIN ledger_account AS a ON a.id = ledger_entry.ledger_account_id").
		Where("ledger_entry.ledger_transaction_id IN (?)", bun.In(ids)).
		Where("a.app_id = ?", appID).
		OrderExpr("ledger_entry.seq").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	byTx := map[uuid.UUID][]entryView{}
	for _, e := range entries {
		byTx[e.LedgerTransactionID] = append(byTx[e.LedgerTransactionID], toEntryView(e))
	}
	out := make([]transactionView, 0, len(txs))
	for _, t := range txs {
		items := byTx[t.ID]
		if items == nil {
			items = []entryView{}
		}
		out = append(out, transactionView{
			ID: t.ID, Kind: t.Kind, CustomerID: t.CustomerID, MovementID: t.MovementID, PayoutID: t.PayoutID,
			ExternalRef: t.ExternalRef, EffectiveAt: t.EffectiveAt, Entries: items,
		})
	}
	return out, nil
}

// Entries returns up to limit+1 entries of one of the business's accounts with seq below beforeSeq (0 for the newest), newest first.
func (s *Statements) Entries(ctx context.Context, appID int, accountID uuid.UUID, limit int, beforeSeq int64) ([]model.LedgerEntry, error) {
	owned, err := s.db.NewSelect().Model((*model.LedgerAccount)(nil)).Where("id = ?", accountID).Where("app_id = ?", appID).Exists(ctx)
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, store.ErrNotFound
	}
	var rows []model.LedgerEntry
	q := s.db.NewSelect().Model(&rows).Where("ledger_account_id = ?", accountID).OrderExpr("seq DESC").Limit(int64(limit + 1))
	if beforeSeq > 0 {
		q = q.Where("seq < ?", beforeSeq)
	}
	return rows, q.Scan(ctx)
}
