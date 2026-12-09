// Request bodies and reply shapes for the staff ledger routes and the business statement routes. Amounts are
// strings of whole base units; ids are UUIDs; times are RFC 3339.

package staffledger

import (
	"time"

	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// statusRequest asks to freeze, unfreeze or close one ledger account.
type statusRequest struct {
	Status string `json:"status" binding:"required,oneof=open frozen closed"`
	Reason string `json:"reason" binding:"required,max=500"`
}

// reasonRequest carries the reason code a staff-only posting must give.
type reasonRequest struct {
	ReasonCode string `json:"reason_code" binding:"required,max=100"`
}

// retryRequest asks for another attempt at a failed unattributed return; attempt is the number of the new attempt, starting at 2.
type retryRequest struct {
	Attempt    int    `json:"attempt" binding:"required,min=2,max=100"`
	ReasonCode string `json:"reason_code" binding:"required,max=100"`
}

// retryView is the return movement a retry made or found.
type retryView struct {
	MovementID uuid.UUID `json:"movement_id"`
	Attempt    int       `json:"attempt"`
	Status     string    `json:"status"`
}

// EquityInput records UltraFinance putting its own coins into one of its wallets.
type EquityInput struct {
	PlatformWalletID uuid.UUID    `json:"platform_wallet_id" binding:"required"`
	AssetID          int          `json:"asset_id" binding:"required"`
	Amount           model.Amount `json:"amount" binding:"required"`
	ReasonCode       string       `json:"reason_code" binding:"required,max=100"`
	ExternalRef      string       `json:"external_ref" binding:"max=200"`
}

// WithdrawalInput records UltraFinance taking its own money out of a reserve, from its equity or its revenue.
type WithdrawalInput struct {
	PlatformWalletID uuid.UUID    `json:"platform_wallet_id" binding:"required"`
	AssetID          int          `json:"asset_id" binding:"required"`
	Amount           model.Amount `json:"amount" binding:"required"`
	Source           string       `json:"source" binding:"required,oneof=equity revenue"`
	ReasonCode       string       `json:"reason_code" binding:"required,max=100"`
	ExternalRef      string       `json:"external_ref" binding:"required,max=200"`
}

// ResolveInput settles a reconciliation mismatch.
type ResolveInput struct {
	ReasonCode string `json:"reason_code" binding:"required,max=100"`
	Note       string `json:"note" binding:"required,max=1000"`
}

// runRequest asks for a reconciliation run now.
type runRequest struct {
	Scope    string `json:"scope" binding:"required,oneof=all chain wallet app"`
	ScopeRef string `json:"scope_ref" binding:"max=100"`
}

// periodRequest opens an accounting period.
type periodRequest struct {
	StartsAt time.Time `json:"starts_at" binding:"required"`
	EndsAt   time.Time `json:"ends_at" binding:"required"`
}

// postedView is the reply to a staff posting: the ledger transaction it made or found.
type postedView struct {
	TransactionID uuid.UUID `json:"transaction_id"`
}

// accountView is one ledger account as staff see it.
type accountView struct {
	ID        uuid.UUID `json:"id"`
	Kind      string    `json:"kind"`
	Unit      string    `json:"unit"`
	AppID     *int      `json:"app_id,omitempty"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

// resultView is one reconciliation result.
type resultView struct {
	ID                      uuid.UUID    `json:"id"`
	RunID                   uuid.UUID    `json:"run_id"`
	LedgerAccountID         uuid.UUID    `json:"ledger_account_id"`
	ChainID                 string       `json:"chain_id"`
	Address                 string       `json:"address"`
	AssetID                 int          `json:"asset_id"`
	BlockNumber             int64        `json:"block_number"`
	LedgerBalance           model.Amount `json:"ledger_balance"`
	OnchainBalance          model.Amount `json:"onchain_balance"`
	Status                  string       `json:"status"`
	ResolutionTransactionID *uuid.UUID   `json:"resolution_transaction_id,omitempty"`
	Note                    *string      `json:"note,omitempty"`
	CreatedAt               time.Time    `json:"created_at"`
}

// runSummaryView is one reconciliation run as the list shows it.
type runSummaryView struct {
	ID         uuid.UUID  `json:"id"`
	Scope      string     `json:"scope"`
	ScopeRef   *string    `json:"scope_ref,omitempty"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// runView is one reconciliation run and the holdings it left for the next run.
type runView struct {
	runSummaryView
	Skipped []skipView `json:"skipped"`
}

// skipView is one holding a run did not compare, and why; a skip is not a mismatch.
type skipView struct {
	LedgerAccountID uuid.UUID `json:"ledger_account_id"`
	Reason          string    `json:"reason"`
}

// periodView is one accounting period.
type periodView struct {
	ID        int        `json:"id"`
	StartsAt  time.Time  `json:"starts_at"`
	EndsAt    time.Time  `json:"ends_at"`
	Status    string     `json:"status"`
	ClosedBy  *uuid.UUID `json:"closed_by,omitempty"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// treasuryView is a business's money per unit: spendable treasury, fee revenue, and what is held for payouts.
type treasuryView struct {
	Unit           string       `json:"unit"`
	Treasury       model.Amount `json:"treasury"`
	FeeRevenue     model.Amount `json:"fee_revenue"`
	HeldForPayouts model.Amount `json:"held_for_payouts"`
}

// treasuryReply lists a business's balances per unit.
type treasuryReply struct {
	Balances []treasuryView `json:"balances"`
}

// networkView is what a business's customer wallets, venue accounts and deposit addresses hold on one chain, in base units of the unit.
type networkView struct {
	ChainID  string       `json:"chain_id" bun:"chain_id"`
	Unit     string       `json:"unit" bun:"unit"`
	Decimals int16        `json:"decimals" bun:"decimals"`
	Held     model.Amount `json:"held" bun:"held"`
}

// networksReply lists a business's holdings per chain and unit.
type networksReply struct {
	Networks []networkView `json:"networks"`
}

// activityFigures are the settled trades of one group: how many, by how many customers, the USDC traded when every venue reported it, the business's fees and the venue's fees, in USDC base units.
type activityFigures struct {
	Trades    int           `json:"trades"`
	Traders   int           `json:"traders"`
	Volume    *model.Amount `json:"volume" swaggertype:"string"`
	Fees      model.Amount  `json:"fees"`
	VenueFees model.Amount  `json:"venue_fees"`
}

// productActivityView is the settled trades of one product: perps, spot, predictions or other.
type productActivityView struct {
	Product string `json:"product"`
	activityFigures
}

// venueActivityView is the settled trades on one venue and the product they count as.
type venueActivityView struct {
	Venue   string `json:"venue"`
	Product string `json:"product"`
	activityFigures
}

// dayActivityView is one UTC day of settled trades: distinct traders that day and the figures per product.
type dayActivityView struct {
	Date     string                `json:"date"`
	Traders  int                   `json:"traders"`
	Products []productActivityView `json:"products"`
}

// activityReply is a business's settled trades in a window: distinct traders, figures per product and venue, and the days that had trades.
type activityReply struct {
	From     time.Time             `json:"from"`
	To       time.Time             `json:"to"`
	Traders  int                   `json:"traders"`
	Products []productActivityView `json:"products"`
	Venues   []venueActivityView   `json:"venues"`
	Days     []dayActivityView     `json:"days"`
}

// interestFigures are open perp positions: long and short notional in USDC base units and how many positions.
type interestFigures struct {
	Long      model.Amount `json:"long"`
	Short     model.Amount `json:"short"`
	Positions int          `json:"positions"`
}

// interestVenueView is one venue's open positions as last read, and when.
type interestVenueView struct {
	Venue   string    `json:"venue"`
	TakenAt time.Time `json:"taken_at"`
	interestFigures
}

// interestMarketView is one market's open positions on one venue as last read.
type interestMarketView struct {
	Venue  string `json:"venue"`
	Symbol string `json:"symbol"`
	interestFigures
}

// interestDayView is one UTC day's open positions as last read that day, in total and per venue read that day.
type interestDayView struct {
	Date   string              `json:"date"`
	Venues []interestVenueView `json:"venues"`
	interestFigures
}

// openInterestReply is a business's customers' open perp positions: the latest reading per venue, its biggest markets, and each UTC day of the window that was read.
type openInterestReply struct {
	From    time.Time            `json:"from"`
	To      time.Time            `json:"to"`
	AsOf    *time.Time           `json:"as_of"`
	Now     interestFigures      `json:"now"`
	Venues  []interestVenueView  `json:"venues"`
	Markets []interestMarketView `json:"markets"`
	Days    []interestDayView    `json:"days"`
}

// liquidationFigures are liquidations of one group: how many, and the notional of long and short positions closed, in USDC base units.
type liquidationFigures struct {
	Count int          `json:"count"`
	Long  model.Amount `json:"long"`
	Short model.Amount `json:"short"`
}

// liquidationVenueView is one venue's liquidations.
type liquidationVenueView struct {
	Venue string `json:"venue"`
	liquidationFigures
}

// liquidationMarketView is one market's liquidations on one venue.
type liquidationMarketView struct {
	Venue  string `json:"venue"`
	Symbol string `json:"symbol"`
	liquidationFigures
}

// liquidationDayView is one UTC day's liquidations.
type liquidationDayView struct {
	Date string `json:"date"`
	liquidationFigures
}

// liquidationView is one liquidation: the customer, the market and side of the position closed, the size in base units of the coin, the average price and the notional in USDC base units.
type liquidationView struct {
	CustomerID   uuid.UUID    `json:"customer_id"`
	Venue        string       `json:"venue"`
	Symbol       string       `json:"symbol"`
	Side         string       `json:"side"`
	Size         string       `json:"size"`
	Price        string       `json:"price"`
	Notional     model.Amount `json:"notional"`
	LiquidatedAt time.Time    `json:"liquidated_at"`
}

// liquidationsReply is a business's customers' liquidations in a window: totals, per venue, per market, per UTC day that had any, and the latest ones.
type liquidationsReply struct {
	From    time.Time               `json:"from"`
	To      time.Time               `json:"to"`
	Total   liquidationFigures      `json:"total"`
	Venues  []liquidationVenueView  `json:"venues"`
	Markets []liquidationMarketView `json:"markets"`
	Days    []liquidationDayView    `json:"days"`
	Recent  []liquidationView       `json:"recent"`
}

// cohortView is the customers who signed up in one period: how many, how many traded since, what they traded in USDC base units, and how many traded in each period from signup on.
type cohortView struct {
	Start     string       `json:"start"`
	Customers int          `json:"customers"`
	Traders   int          `json:"traders"`
	Volume    model.Amount `json:"volume"`
	Active    []int        `json:"active"`
}

// cohortsReply is a business's customers grouped by the week or month they signed up, oldest first.
type cohortsReply struct {
	From    time.Time    `json:"from"`
	To      time.Time    `json:"to"`
	Period  string       `json:"period"`
	Cohorts []cohortView `json:"cohorts"`
}

// entryView is one ledger entry on a business's own account.
type entryView struct {
	Seq           int64        `json:"seq"`
	TransactionID uuid.UUID    `json:"transaction_id"`
	AccountID     uuid.UUID    `json:"account_id"`
	Unit          string       `json:"unit"`
	Direction     string       `json:"direction"`
	Amount        model.Amount `json:"amount"`
	BalanceAfter  model.Amount `json:"balance_after"`
	EffectiveAt   time.Time    `json:"effective_at"`
}

// transactionView is one ledger transaction of a business with its entries on the business's own accounts.
type transactionView struct {
	ID          uuid.UUID   `json:"id"`
	Kind        string      `json:"kind"`
	CustomerID  *uuid.UUID  `json:"customer_id,omitempty"`
	MovementID  *uuid.UUID  `json:"movement_id,omitempty"`
	PayoutID    *uuid.UUID  `json:"payout_id,omitempty"`
	ExternalRef *string     `json:"external_ref,omitempty"`
	EffectiveAt time.Time   `json:"effective_at"`
	Entries     []entryView `json:"entries"`
}

// treasuryActivityView is one ledger transaction that changed a business's money, with how much it added to (or, when negative, took from) its treasury, fee revenue and held-for-payout balances, in base units of unit.
type treasuryActivityView struct {
	ID             uuid.UUID    `json:"id"`
	Type           string       `json:"type" enums:"deposit,allocation,deallocation,payout,fee,other"`
	Kind           string       `json:"kind"`
	CustomerID     *uuid.UUID   `json:"customer_id,omitempty"`
	MovementID     *uuid.UUID   `json:"movement_id,omitempty"`
	PayoutID       *uuid.UUID   `json:"payout_id,omitempty"`
	Unit           string       `json:"unit"`
	Treasury       model.Amount `json:"treasury"`
	FeeRevenue     model.Amount `json:"fee_revenue"`
	HeldForPayouts model.Amount `json:"held_for_payouts"`
	EffectiveAt    time.Time    `json:"effective_at"`
}

// toEntryView turns an entry row into its reply shape.
func toEntryView(e model.LedgerEntry) entryView {
	return entryView{
		Seq: e.Seq, TransactionID: e.LedgerTransactionID, AccountID: e.LedgerAccountID, Unit: e.Unit,
		Direction: e.Direction, Amount: e.Amount, BalanceAfter: e.BalanceAfter, EffectiveAt: e.EffectiveAt,
	}
}

// toResultView turns a reconciliation result row into its reply shape.
func toResultView(r model.ReconciliationResult) resultView {
	return resultView{
		ID: r.ID, RunID: r.ReconciliationRunID, LedgerAccountID: r.LedgerAccountID, ChainID: r.ChainID,
		Address: r.Address, AssetID: r.AssetID, BlockNumber: r.BlockNumber, LedgerBalance: r.LedgerBalance,
		OnchainBalance: r.OnchainBalance, Status: r.Status, ResolutionTransactionID: r.ResolutionTransactionID,
		Note: r.Note, CreatedAt: r.CreatedAt,
	}
}

// toRunSummaryView turns a reconciliation run row into its list shape.
func toRunSummaryView(r model.ReconciliationRun) runSummaryView {
	return runSummaryView{ID: r.ID, Scope: r.Scope, ScopeRef: r.ScopeRef, Status: r.Status, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt}
}

// toRunView turns a reconciliation run row and its skips into its reply shape.
func toRunView(r model.ReconciliationRun, skips []model.ReconciliationSkip) runView {
	out := runView{runSummaryView: toRunSummaryView(r), Skipped: []skipView{}}
	for _, s := range skips {
		out.Skipped = append(out.Skipped, skipView{LedgerAccountID: s.LedgerAccountID, Reason: s.Reason})
	}
	return out
}

// toPeriodView turns an accounting period row into its reply shape.
func toPeriodView(p model.AccountingPeriod) periodView {
	return periodView{ID: p.ID, StartsAt: p.StartsAt, EndsAt: p.EndsAt, Status: p.Status, ClosedBy: p.ClosedBy, ClosedAt: p.ClosedAt, CreatedAt: p.CreatedAt}
}

// toAccountView turns a ledger account row into its reply shape.
func toAccountView(a model.LedgerAccount) accountView {
	return accountView{ID: a.ID, Kind: a.Kind, Unit: a.Unit, AppID: a.AppID, Status: a.Status, UpdatedAt: a.UpdatedAt}
}
