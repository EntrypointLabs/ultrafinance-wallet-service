// Package copytrade serves what the vendoring service's copy trading engine needs from the wallet: the business's
// recorded fills in the order they were recorded, one customer's trading summary from the ledger, and the copy fee
// postings. A fee accrual moves a fee from a copier's balance into the business's copy fees payable; a settlement pays
// accrued fees to the trader's balance and the business's fee revenue. Both are keyed by the caller's own reference,
// so a repeat posts nothing new.
package copytrade

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/staffledger"
)

// These are the unit fees and balances are kept in, the most fills one page holds, and the window of the 30-day figures.
const (
	unitUSDC     = "USDC"
	maxFillPage  = 500
	summaryDays  = 30
	refMaxLength = 200
)

// These are the audit actions and target of copy fee postings.
const (
	actionFeeAccrued = "copy_fee.accrued"
	actionFeeSettled = "copy_fee.settled"
	targetCopyFee    = "copy_fee"
)

// copyEngineActor is who the audit trail names for copy fee postings, which vendoring's copy engine asks for.
var copyEngineActor = audit.Actor{Type: audit.ActorSystem, ID: "copy-engine"}

// pnlKinds are the ledger kinds that make up a customer's realised trading result on Hyperliquid and Phoenix.
var pnlKinds = []string{ledger.KindTradeSettlement, ledger.KindVenueFee, ledger.KindBusinessFee}

var errBadRef = httperror.BadRequest("ref is required and at most 200 characters")

// Service reads fills and summaries and posts copy fees on the app's own connection.
type Service struct {
	db *bun.DB
}

// NewService returns a service over db, a uf_app connection.
func NewService(db *bun.DB) *Service {
	return &Service{db: db}
}

// Fill is one settled fill as the venue reported it, with when the wallet recorded it.
type Fill struct {
	ExternalRef   string       `bun:"external_ref" json:"external_ref"`
	CustomerID    uuid.UUID    `bun:"customer_id" json:"customer_id"`
	Venue         string       `bun:"venue" json:"venue"`
	Symbol        string       `bun:"symbol" json:"symbol"`
	Side          *string      `bun:"side" json:"side"`
	Size          string       `bun:"size" json:"size"`
	Price         string       `bun:"price" json:"price"`
	Notional      model.Amount `bun:"notional" json:"notional" swaggertype:"string"`
	StartPosition *string      `bun:"start_position" json:"start_position"`
	FilledAt      time.Time    `bun:"filled_at" json:"filled_at"`
	CreatedAt     time.Time    `bun:"created_at" json:"created_at"`
}

// FillPage asks for up to Limit fills recorded after the fill recorded at AfterAt with reference AfterRef.
type FillPage struct {
	AfterAt  time.Time
	AfterRef string
	Limit    int
}

// Summary is one customer's balance and realised trading in USDC base units, and the products they traded in the last 30 days.
type Summary struct {
	CustomerID      uuid.UUID    `json:"customer_id"`
	Equity          model.Amount `json:"equity" swaggertype:"string"`
	RealisedPnl     model.Amount `json:"realised_pnl" swaggertype:"string"`
	RealisedPnl30d  model.Amount `json:"realised_pnl_30d" swaggertype:"string"`
	Volume30d       model.Amount `json:"volume_30d" swaggertype:"string"`
	Products30d     []string     `json:"products_30d"`
	CopyFeesEarned  model.Amount `json:"copy_fees_earned" swaggertype:"string"`
	SummarisedUntil time.Time    `json:"summarised_until"`
}

// Accrual takes one copy fee from a copier's balance into the business's copy fees payable.
type Accrual struct {
	Ref        string       `json:"ref" binding:"required"`
	CustomerID uuid.UUID    `json:"customer_id" binding:"required"`
	Amount     model.Amount `json:"amount" binding:"required" swaggertype:"string"`
}

// Settlement pays accrued copy fees out: TraderAmount to the trader's balance and BusinessAmount to the business's fee revenue.
type Settlement struct {
	Ref              string       `json:"ref" binding:"required"`
	TraderCustomerID uuid.UUID    `json:"trader_customer_id" binding:"required"`
	TraderAmount     model.Amount `json:"trader_amount" swaggertype:"string"`
	BusinessAmount   model.Amount `json:"business_amount" swaggertype:"string"`
}

// Posted names the ledger transaction a fee posting made, or found already made for the same reference.
type Posted struct {
	TransactionID uuid.UUID `json:"transaction_id"`
}

// Fills returns one page of the business's fills in the order they were recorded.
func (s *Service) Fills(ctx context.Context, appID int, page FillPage) ([]Fill, error) {
	if page.Limit <= 0 || page.Limit > maxFillPage {
		page.Limit = maxFillPage
	}
	var rows []Fill
	err := s.db.NewRaw(`
		SELECT f.external_ref, f.customer_id, f.venue, f.symbol, f.side, f.size, f.price, f.notional,
		       f.start_position, f.filled_at, f.created_at
		FROM venue_fill AS f
		WHERE f.app_id = ? AND (f.created_at, f.external_ref) > (?, ?)
		ORDER BY f.created_at, f.external_ref
		LIMIT ?`, appID, page.AfterAt, page.AfterRef, page.Limit).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("copytrade: fills: %w", err)
	}
	return rows, nil
}

// Summary returns one customer's balance, realised result, 30-day volume and products, and the copy fees paid to them, as of now.
func (s *Service) Summary(ctx context.Context, appID int, customerID uuid.UUID, now time.Time) (Summary, error) {
	since := now.AddDate(0, 0, -summaryDays)
	out := Summary{CustomerID: customerID, SummarisedUntil: now}
	var err error
	if out.Equity, err = s.balance(ctx, appID, customerID); err != nil {
		return out, err
	}
	if out.RealisedPnl, err = s.netOnBalance(ctx, appID, customerID, pnlKinds, time.Time{}); err != nil {
		return out, err
	}
	if out.RealisedPnl30d, err = s.netOnBalance(ctx, appID, customerID, pnlKinds, since); err != nil {
		return out, err
	}
	if out.CopyFeesEarned, err = s.netOnBalance(ctx, appID, customerID, []string{ledger.KindCopyFeeSettlement}, time.Time{}); err != nil {
		return out, err
	}
	if out.Volume30d, err = s.volume(ctx, appID, customerID, since); err != nil {
		return out, err
	}
	out.Products30d, err = s.products(ctx, appID, customerID, since)
	return out, err
}

// balance returns the customer's USDC balance in the ledger, zero when they have none yet.
func (s *Service) balance(ctx context.Context, appID int, customerID uuid.UUID) (model.Amount, error) {
	var balance model.Amount
	err := s.db.NewRaw(`
		SELECT coalesce(sum(b.balance), 0)
		FROM ledger_account AS a
		JOIN account_balance AS b ON b.ledger_account_id = a.id
		WHERE a.app_id = ? AND a.customer_id = ? AND a.kind = ? AND a.unit = ?`,
		appID, customerID, ledger.AccountCustomerBalance, unitUSDC).Scan(ctx, &balance)
	if err != nil {
		return model.Amount{}, fmt.Errorf("copytrade: balance: %w", err)
	}
	return balance, nil
}

// netOnBalance sums what the given kinds credited less what they debited on the customer's balance since a time.
func (s *Service) netOnBalance(ctx context.Context, appID int, customerID uuid.UUID, kinds []string, since time.Time) (model.Amount, error) {
	var net model.Amount
	err := s.db.NewRaw(`
		SELECT coalesce(sum(CASE WHEN e.direction = 'credit' THEN e.amount ELSE -e.amount END), 0)
		FROM ledger_entry AS e
		JOIN ledger_account AS a ON a.id = e.ledger_account_id
		JOIN ledger_transaction AS t ON t.id = e.ledger_transaction_id
		WHERE a.app_id = ? AND a.customer_id = ? AND a.kind = ?
		  AND t.kind IN (?) AND t.effective_at >= ?`,
		appID, customerID, ledger.AccountCustomerBalance, bun.In(kinds), since).Scan(ctx, &net)
	if err != nil {
		return model.Amount{}, fmt.Errorf("copytrade: realised result: %w", err)
	}
	return net, nil
}

// volume sums the notional of the customer's fills since a time.
func (s *Service) volume(ctx context.Context, appID int, customerID uuid.UUID, since time.Time) (model.Amount, error) {
	var total model.Amount
	err := s.db.NewRaw(`
		SELECT coalesce(sum(f.notional), 0)
		FROM venue_fill AS f
		WHERE f.app_id = ? AND f.customer_id = ? AND f.filled_at >= ?`,
		appID, customerID, since).Scan(ctx, &total)
	if err != nil {
		return model.Amount{}, fmt.Errorf("copytrade: volume: %w", err)
	}
	return total, nil
}

// products lists the products of the venues the customer traded on since a time, from fills and Solana swaps.
func (s *Service) products(ctx context.Context, appID int, customerID uuid.UUID, since time.Time) ([]string, error) {
	var venues []string
	err := s.db.NewRaw(`
		SELECT f.venue FROM venue_fill AS f WHERE f.app_id = ? AND f.customer_id = ? AND f.filled_at >= ?
		UNION
		SELECT va.venue FROM solana_trade AS t
		JOIN venue_account AS va ON va.app_id = t.app_id AND va.id = t.venue_account_id
		WHERE t.app_id = ? AND t.customer_id = ? AND t.created_at >= ?`,
		appID, customerID, since, appID, customerID, since).Scan(ctx, &venues)
	if err != nil {
		return nil, fmt.Errorf("copytrade: products: %w", err)
	}
	products := []string{}
	for _, v := range venues {
		if p := staffledger.ProductOf(v); !slices.Contains(products, p) {
			products = append(products, p)
		}
	}
	slices.Sort(products)
	return products, nil
}

// Accrue posts one copy fee accrual; a repeat with the same reference returns the first posting.
func (s *Service) Accrue(ctx context.Context, appID int, a Accrual) (Posted, error) {
	if err := checkRef(a.Ref); err != nil {
		return Posted{}, err
	}
	if a.Amount.Sign() <= 0 {
		return Posted{}, httperror.BadRequest("amount must be above zero")
	}
	var out Posted
	err := s.inTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		balance, err := customerBalance(ctx, tx, appID, a.CustomerID)
		if err != nil {
			return err
		}
		payable, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountCopyFeePayable, Unit: unitUSDC, AppID: &appID})
		if err != nil {
			return err
		}
		out.TransactionID, err = postAudited(ctx, tx, appID, actionFeeAccrued, a, ledger.PostRequest{
			Kind: ledger.KindCopyFeeAccrual, AppID: &appID, CustomerID: &a.CustomerID,
			IdempotencyKey: ledger.Key(ledger.KindCopyFeeAccrual, appID, a.Ref), ActorType: ledger.ActorSystem,
			ExternalRef: "copy:" + a.Ref,
			Entries: []ledger.Entry{
				{AccountID: balance.ID, Direction: ledger.Debit, Amount: a.Amount},
				{AccountID: payable.ID, Direction: ledger.Credit, Amount: a.Amount},
			},
		})
		return err
	})
	return out, err
}

// Settle posts one copy fee settlement; a repeat with the same reference returns the first posting.
func (s *Service) Settle(ctx context.Context, appID int, st Settlement) (Posted, error) {
	if err := checkRef(st.Ref); err != nil {
		return Posted{}, err
	}
	if st.TraderAmount.Sign() < 0 || st.BusinessAmount.Sign() < 0 || st.TraderAmount.Add(st.BusinessAmount).Sign() <= 0 {
		return Posted{}, httperror.BadRequest("trader_amount and business_amount may not be negative and must add up to more than zero")
	}
	var out Posted
	err := s.inTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		payable, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountCopyFeePayable, Unit: unitUSDC, AppID: &appID})
		if err != nil {
			return err
		}
		entries := []ledger.Entry{{AccountID: payable.ID, Direction: ledger.Debit, Amount: st.TraderAmount.Add(st.BusinessAmount)}}
		if st.TraderAmount.Sign() > 0 {
			trader, err := customerBalance(ctx, tx, appID, st.TraderCustomerID)
			if err != nil {
				return err
			}
			entries = append(entries, ledger.Entry{AccountID: trader.ID, Direction: ledger.Credit, Amount: st.TraderAmount})
		}
		if st.BusinessAmount.Sign() > 0 {
			revenue, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessFeeRevenue, Unit: unitUSDC, AppID: &appID})
			if err != nil {
				return err
			}
			entries = append(entries, ledger.Entry{AccountID: revenue.ID, Direction: ledger.Credit, Amount: st.BusinessAmount})
		}
		out.TransactionID, err = postAudited(ctx, tx, appID, actionFeeSettled, st, ledger.PostRequest{
			Kind: ledger.KindCopyFeeSettlement, AppID: &appID, CustomerID: &st.TraderCustomerID,
			IdempotencyKey: ledger.Key(ledger.KindCopyFeeSettlement, appID, st.Ref), ActorType: ledger.ActorSystem,
			ExternalRef: "copy:" + st.Ref, Entries: entries,
		})
		return err
	})
	return out, err
}

// postAudited records the audit event for a copy fee posting the first time its key is seen, then posts it, so a repeat writes neither twice.
func postAudited(ctx context.Context, tx bun.Tx, appID int, action string, after any, req ledger.PostRequest) (uuid.UUID, error) {
	seen, err := tx.NewSelect().Model((*model.LedgerTransaction)(nil)).Where("idempotency_key = ?", req.IdempotencyKey).Exists(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("copytrade: checking posting: %w", err)
	}
	if !seen {
		event := audit.App(appID, copyEngineActor, action, targetCopyFee, req.ExternalRef)
		if err := audit.Record(ctx, tx, event.With(nil, after)); err != nil {
			return uuid.Nil, err
		}
	}
	return ledger.Post(ctx, tx, req)
}

// inTx runs fn in one transaction on the service's connection.
func (s *Service) inTx(ctx context.Context, fn func(ctx context.Context, tx bun.Tx) error) error {
	return s.db.RunInTx(ctx, nil, fn)
}

// customerBalance returns the customer's USDC balance account, creating it when the customer has none yet; a customer of another business is not found.
func customerBalance(ctx context.Context, tx bun.Tx, appID int, customerID uuid.UUID) (model.LedgerAccount, error) {
	found, err := tx.NewSelect().Model((*model.Customer)(nil)).Where("app_id = ?", appID).Where("id = ?", customerID).Exists(ctx)
	if err != nil {
		return model.LedgerAccount{}, fmt.Errorf("copytrade: customer: %w", err)
	}
	if !found {
		return model.LedgerAccount{}, httperror.NotFound("customer not found")
	}
	return ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: unitUSDC, AppID: &appID, CustomerID: &customerID})
}

// checkRef refuses an empty or overlong fee reference.
func checkRef(ref string) error {
	if ref == "" || len(ref) > refMaxLength {
		return errBadRef
	}
	return nil
}
