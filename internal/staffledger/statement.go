// Ledger statements for a business, read on the app's own connection and always filtered by its app id:
// treasury balances per unit, ledger transactions newest first with only the entries on the business's own
// accounts, its treasury activity newest first with what each transaction changed, and one of its accounts'
// entries newest first, paged by entry seq.

package staffledger

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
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

// These are the kinds of treasury activity the console filters by.
const (
	ActivityDeposit      = "deposit"
	ActivityAllocation   = "allocation"
	ActivityDeallocation = "deallocation"
	ActivityPayout       = "payout"
	ActivityFee          = "fee"
	ActivityOther        = "other"
)

// activityKinds lists the ledger transaction kinds that change a business's money, by the kind of activity they count as.
var activityKinds = map[string][]string{
	ActivityDeposit:      {ledger.KindBusinessDeposit, ledger.KindFiatDeposit, ledger.KindFiatReturn, ledger.KindUnattributedClaim},
	ActivityAllocation:   {ledger.KindAllocate},
	ActivityDeallocation: {ledger.KindDeallocate},
	ActivityPayout:       {ledger.KindPayoutHold, ledger.KindPayoutRelease, ledger.KindPayoutComplete},
	ActivityFee:          {ledger.KindBusinessFee, ledger.KindFeeHold, ledger.KindFeeRelease, ledger.KindFeeCharge, ledger.KindGasCharge},
	ActivityOther:        {ledger.KindReferralReward, ledger.KindReversal},
}

// ActivityFilter narrows treasury activity to one kind of activity and a time window; empty fields do not narrow it.
type ActivityFilter struct {
	Type string
	httpapi.Window
}

// activityTypeOf returns the kind of activity a ledger transaction kind counts as.
func activityTypeOf(kind string) string {
	for activity, kinds := range activityKinds {
		if slices.Contains(kinds, kind) {
			return activity
		}
	}
	return ActivityOther
}

// activityEntry is one entry of a treasury activity transaction on one of the business's own money accounts.
type activityEntry struct {
	TransactionID uuid.UUID    `bun:"transaction_id"`
	AccountKind   string       `bun:"account_kind"`
	Unit          string       `bun:"unit"`
	Direction     string       `bun:"direction"`
	Amount        model.Amount `bun:"amount"`
}

// TreasuryActivity returns one page of the transactions that changed the business's money, newest first, fetching one extra row for the cursor.
func (s *Statements) TreasuryActivity(ctx context.Context, appID int, f ActivityFilter, page store.Page) ([]treasuryActivityView, error) {
	kinds := activityKinds[f.Type]
	if f.Type == "" {
		for _, k := range activityKinds {
			kinds = append(kinds, k...)
		}
	}
	var txs []model.LedgerTransaction
	q := s.db.NewSelect().Model(&txs).
		Where("app_id = ?", appID).
		Where("kind IN (?)", bun.In(kinds)).
		OrderExpr("id DESC").
		Limit(int64(page.Limit + 1))
	q = f.Narrow(q, "effective_at")
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]treasuryActivityView, 0, len(txs))
	if len(txs) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, 0, len(txs))
	for _, t := range txs {
		ids = append(ids, t.ID)
	}
	var entries []activityEntry
	err := s.db.NewRaw(`
		SELECT e.ledger_transaction_id AS transaction_id, a.kind AS account_kind, e.unit, e.direction, e.amount
		FROM ledger_entry AS e
		JOIN ledger_account AS a ON a.id = e.ledger_account_id
		WHERE e.ledger_transaction_id IN (?)
		  AND a.app_id = ?
		  AND a.kind IN (?)`,
		bun.In(ids), appID, bun.In([]string{ledger.AccountBusinessTreasury, ledger.AccountBusinessFeeRevenue, ledger.AccountBusinessPayoutHeld})).Scan(ctx, &entries)
	if err != nil {
		return nil, err
	}
	for _, t := range txs {
		v := treasuryActivityView{
			ID: t.ID, Type: activityTypeOf(t.Kind), Kind: t.Kind, CustomerID: t.CustomerID, MovementID: t.MovementID, PayoutID: t.PayoutID,
			Treasury: model.NewAmount(0), FeeRevenue: model.NewAmount(0), HeldForPayouts: model.NewAmount(0), EffectiveAt: t.EffectiveAt,
		}
		for _, e := range entries {
			if e.TransactionID == t.ID {
				addEntry(&v, e)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// addEntry adds what one entry did to the balance of its account to an activity row, growing it on the account's normal side.
func addEntry(v *treasuryActivityView, e activityEntry) {
	change := e.Amount
	if e.Direction != ledger.NormalSide(e.AccountKind) {
		change = change.Neg()
	}
	v.Unit = e.Unit
	switch e.AccountKind {
	case ledger.AccountBusinessTreasury:
		v.Treasury = v.Treasury.Add(change)
	case ledger.AccountBusinessFeeRevenue:
		v.FeeRevenue = v.FeeRevenue.Add(change)
	default:
		v.HeldForPayouts = v.HeldForPayouts.Add(change)
	}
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
