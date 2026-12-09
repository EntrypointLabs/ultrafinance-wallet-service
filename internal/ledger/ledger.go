// Package ledger is the only writer to the ledger. EnsureAccount creates an account lazily on the identity index; Post
// turns a typed request into the JSON ledger_post() takes and maps its refusals to typed errors; Balance, Entries and
// Transactions read what was posted; Key builds idempotency keys from the source event; SumToZero checks every unit
// nets to zero.
package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the two sides of an entry, and the normal side of an account.
const (
	Debit  = "debit"
	Credit = "credit"
)

// These are the kinds of ledger account.
const (
	AccountBusinessTreasury         = "business_treasury"
	AccountBusinessFeeRevenue       = "business_fee_revenue"
	AccountBusinessPayoutHeld       = "business_payout_held"
	AccountBusinessFeeHeld          = "business_fee_held"
	AccountCustomerBalance          = "customer_balance"
	AccountPlatformRevenue          = "platform_revenue"
	AccountUnattributed             = "unattributed"
	AccountWalletHolding            = "wallet_holding"
	AccountVenueHolding             = "venue_holding"
	AccountInTransit                = "in_transit"
	AccountPlatformExpense          = "platform_expense"
	AccountPlatformEquity           = "platform_equity"
	AccountBusinessReceivable       = "business_receivable"
	AccountReconciliationDifference = "reconciliation_difference"
	AccountCustomerPosition         = "customer_position"
	AccountPositionHolding          = "position_holding"
	AccountCopyFeePayable           = "copy_fee_payable"
)

// These are the kinds of ledger transaction, one per business event.
const (
	KindBusinessDeposit          = "business_deposit"
	KindFiatDeposit              = "fiat_deposit"
	KindDepositSweep             = "deposit_sweep"
	KindAllocate                 = "allocate"
	KindDeallocate               = "deallocate"
	KindFundCustomer             = "fund_customer"
	KindVenueTransfer            = "venue_transfer"
	KindCustomerReturn           = "customer_return"
	KindTradeSettlement          = "trade_settlement"
	KindVenueFee                 = "venue_fee"
	KindBusinessFee              = "business_fee"
	KindGasCharge                = "gas_charge"
	KindGasSpend                 = "gas_spend"
	KindActivationFee            = "activation_fee"
	KindReserveRefill            = "reserve_refill"
	KindTillRebalance            = "till_rebalance"
	KindTillReturn               = "till_return"
	KindGasTopUp                 = "gas_top_up"
	KindTransitSend              = "transit_send"
	KindTransitReceive           = "transit_receive"
	KindPayoutHold               = "payout_hold"
	KindPayoutRelease            = "payout_release"
	KindPayoutComplete           = "payout_complete"
	KindUnattributedReceipt      = "unattributed_receipt"
	KindUnattributedClaim        = "unattributed_claim"
	KindUnattributedReturn       = "unattributed_return"
	KindReserveWithdrawal        = "reserve_withdrawal"
	KindCircleFee                = "circle_fee"
	KindFeeCharge                = "fee_charge"
	KindFiatReturn               = "fiat_return"
	KindEquityContribution       = "equity_contribution"
	KindReconciliationAdjustment = "reconciliation_adjustment"
	KindReversal                 = "reversal"
	KindFeeHold                  = "fee_hold"
	KindFeeRelease               = "fee_release"
	KindReferralReward           = "referral_reward"
	KindBuilderSweep             = "builder_sweep"
	KindPositionCost             = "position_cost"
	KindCopyFeeAccrual           = "copy_fee_accrual"
	KindCopyFeeSettlement        = "copy_fee_settlement"
)

// These are the kinds of caller a ledger transaction records.
const (
	ActorConsoleUser  = "console_user"
	ActorAPIKey       = "api_key"
	ActorPlatformUser = "platform_user"
	ActorSystem       = "system"
)

// These are the two routes money can be in transit on, and the two places a payout hold can come from.
const (
	TransitCCTP       = "cctp"
	TransitFiat       = "fiat"
	HoldFromTreasury  = "treasury"
	HoldFromFeeIncome = "fee_revenue"
)

var ErrInsufficientFunds = errors.New("ledger: balance would go below zero")

var ErrKeyReused = errors.New("ledger: idempotency key already used for a different request")

var ErrAccountNotOpen = errors.New("ledger: account is frozen or closed")

var ErrStaffOnly = errors.New("ledger: only platform staff may post this")

var ErrRefused = errors.New("ledger: posting refused")

// debitSide lists the account kinds whose balance grows with debits; every other kind grows with credits.
var debitSide = map[string]bool{
	AccountWalletHolding:            true,
	AccountVenueHolding:             true,
	AccountInTransit:                true,
	AccountPlatformExpense:          true,
	AccountBusinessReceivable:       true,
	AccountReconciliationDifference: true,
	AccountPositionHolding:          true,
}

// AccountKey names one ledger account by its identity: kind, unit and whichever owner or location fields apply.
type AccountKey struct {
	Kind             string
	Unit             string
	AssetID          *int
	AppID            *int
	CustomerID       *uuid.UUID
	PlatformWalletID *uuid.UUID
	CustomerWalletID *uuid.UUID
	DepositAddressID *uuid.UUID
	VenueAccountID   *uuid.UUID
	TransitRoute     *string
	HoldSource       *string
}

// Entry is one line of a posting: one account, one side, a positive amount.
type Entry struct {
	AccountID  uuid.UUID    `json:"account_id"`
	Direction  string       `json:"direction"`
	Amount     model.Amount `json:"amount"`
	MovementID *uuid.UUID   `json:"movement_id,omitempty"`
}

// PostRequest is one business event to post; leave EffectiveAt nil unless the source event has its own time, so a retry hashes the same.
type PostRequest struct {
	Kind                  string           `json:"kind"`
	AppID                 *int             `json:"app_id,omitempty"`
	CustomerID            *uuid.UUID       `json:"customer_id,omitempty"`
	IdempotencyKey        string           `json:"idempotency_key"`
	MovementID            *uuid.UUID       `json:"movement_id,omitempty"`
	PayoutID              *uuid.UUID       `json:"payout_id,omitempty"`
	FiatTransferID        *uuid.UUID       `json:"fiat_transfer_id,omitempty"`
	OnchainTransferID     *uuid.UUID       `json:"onchain_transfer_id,omitempty"`
	ReversesTransactionID *uuid.UUID       `json:"reverses_transaction_id,omitempty"`
	ActorType             string           `json:"actor_type,omitempty"`
	ActorID               string           `json:"actor_id,omitempty"`
	ReasonCode            string           `json:"reason_code,omitempty"`
	ExternalRef           string           `json:"external_ref,omitempty"`
	Rate                  *decimal.Decimal `json:"rate,omitempty"`
	RateSource            string           `json:"rate_source,omitempty"`
	EffectiveAt           *time.Time       `json:"effective_at,omitempty"`
	Entries               []Entry          `json:"entries"`
}

// EntryPage asks for up to Limit entries of one account after the entry numbered AfterSeq.
type EntryPage struct {
	Limit    int64
	AfterSeq int64
}

// Key builds an idempotency key from the transaction kind and the ids of the event that caused it, so a retry rebuilds the same key.
func Key(kind string, source ...any) string {
	parts := make([]string, 0, len(source)+1)
	parts = append(parts, kind)
	for _, s := range source {
		parts = append(parts, fmt.Sprint(s))
	}
	return strings.Join(parts, ":")
}

// Ptr returns a pointer to v, for the optional fields of AccountKey and PostRequest.
func Ptr[T any](v T) *T {
	return &v
}

// Nullable returns nil for empty text, so it is stored as null, and a pointer to it otherwise.
func Nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Value returns what p points to, or the zero value when p is nil.
func Value[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// NormalSide returns the side on which an account of the given kind grows.
func NormalSide(kind string) string {
	if debitSide[kind] {
		return Debit
	}
	return Credit
}

// EnsureAccount returns the account with this identity, creating it first if it does not exist yet.
func EnsureAccount(ctx context.Context, db bun.IDB, key AccountKey) (model.LedgerAccount, error) {
	row := model.LedgerAccount{
		Kind:             key.Kind,
		Unit:             key.Unit,
		AssetID:          key.AssetID,
		AppID:            key.AppID,
		CustomerID:       key.CustomerID,
		PlatformWalletID: key.PlatformWalletID,
		CustomerWalletID: key.CustomerWalletID,
		DepositAddressID: key.DepositAddressID,
		VenueAccountID:   key.VenueAccountID,
		TransitRoute:     key.TransitRoute,
		HoldSource:       key.HoldSource,
		NormalSide:       NormalSide(key.Kind),
	}
	if key.Kind != AccountReconciliationDifference {
		row.Floor = Ptr(model.NewAmount(0))
	}
	insert := db.NewInsert().Model(&row).ExcludeColumn("id", "status", "created_at", "updated_at").On("conflict do nothing")
	if row.Floor == nil {
		insert = insert.Value("floor", "NULL")
	}
	if _, err := insert.Exec(ctx); err != nil {
		return model.LedgerAccount{}, fmt.Errorf("ledger: create account: %w", err)
	}
	var found model.LedgerAccount
	err := db.NewSelect().Model(&found).
		Where("kind = ?", key.Kind).
		Where("unit = ?", key.Unit).
		Where("asset_id is not distinct from ?", key.AssetID).
		Where("app_id is not distinct from ?", key.AppID).
		Where("customer_id is not distinct from ?", key.CustomerID).
		Where("platform_wallet_id is not distinct from ?", key.PlatformWalletID).
		Where("customer_wallet_id is not distinct from ?", key.CustomerWalletID).
		Where("deposit_address_id is not distinct from ?", key.DepositAddressID).
		Where("venue_account_id is not distinct from ?", key.VenueAccountID).
		Where("transit_route is not distinct from ?", key.TransitRoute).
		Where("hold_source is not distinct from ?", key.HoldSource).
		Scan(ctx)
	if err != nil {
		return model.LedgerAccount{}, fmt.Errorf("ledger: read account: %w", err)
	}
	return found, nil
}

// Post records one business event through ledger_post() and returns its transaction id; call it last before commit.
func Post(ctx context.Context, db bun.IDB, req PostRequest) (uuid.UUID, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ledger: encode %s: %w", req.Kind, err)
	}
	var id uuid.UUID
	if err := db.QueryRowContext(ctx, "select ledger_post(?::jsonb)", string(payload)).Scan(&id); err != nil {
		return uuid.Nil, classify(req.Kind, err)
	}
	return id, nil
}

// classify turns a refusal from ledger_post() into one of the package's errors, keeping the original attached.
func classify(kind string, err error) error {
	var pgErr pgdriver.Error
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("ledger: post %s: %w", kind, err)
	}
	msg := pgErr.Field('M')
	switch {
	case strings.Contains(msg, "below zero"):
		return errors.Join(ErrInsufficientFunds, err)
	case strings.Contains(msg, "already used for a different request"):
		return errors.Join(ErrKeyReused, err)
	case strings.Contains(msg, "accounts not open"):
		return errors.Join(ErrAccountNotOpen, err)
	case pgErr.Field('C') == "42501":
		return errors.Join(ErrStaffOnly, err)
	default:
		return errors.Join(ErrRefused, err)
	}
}

// Refused reports whether err is the ledger turning a post down, rather than a failure to reach the database.
func Refused(err error) bool {
	return errors.Is(err, ErrInsufficientFunds) || errors.Is(err, ErrKeyReused) || errors.Is(err, ErrAccountNotOpen) ||
		errors.Is(err, ErrStaffOnly) || errors.Is(err, ErrRefused)
}

// Balance returns an account's running balance, or 0 when nothing was ever posted to it.
func Balance(ctx context.Context, db bun.IDB, accountID uuid.UUID) (model.Amount, error) {
	var row model.AccountBalance
	err := db.NewSelect().Model(&row).Where("ledger_account_id = ?", accountID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return model.NewAmount(0), nil
	}
	if err != nil {
		return model.Amount{}, fmt.Errorf("ledger: read balance: %w", err)
	}
	return row.Balance, nil
}

// Entries returns one page of an account's entries in posting order.
func Entries(ctx context.Context, db bun.IDB, accountID uuid.UUID, page EntryPage) ([]model.LedgerEntry, error) {
	var rows []model.LedgerEntry
	err := db.NewSelect().Model(&rows).
		Where("ledger_account_id = ?", accountID).
		Where("seq > ?", page.AfterSeq).
		Order("seq").
		Limit(page.Limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: read entries: %w", err)
	}
	return rows, nil
}

// Transactions returns one page of an app's ledger transactions in posting order.
func Transactions(ctx context.Context, db bun.IDB, appID int, page EntryPage) ([]model.LedgerTransaction, error) {
	var rows []model.LedgerTransaction
	err := db.NewSelect().Model(&rows).
		Where("app_id = ?", appID).
		Where("seq > ?", page.AfterSeq).
		Order("seq").
		Limit(page.Limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: read transactions: %w", err)
	}
	return rows, nil
}

// unitTotal is one unit's debits minus credits across every entry.
type unitTotal struct {
	Unit string       `bun:"unit"`
	Net  model.Amount `bun:"net"`
}

// SumToZero checks that, for every unit, all debits ever posted equal all credits; tests call it after each suite.
func SumToZero(ctx context.Context, db bun.IDB) error {
	var totals []unitTotal
	err := db.NewSelect().
		TableExpr("ledger_entry AS e").
		ColumnExpr("e.unit").
		ColumnExpr("sum(case when e.direction = 'debit' then e.amount else -e.amount end) AS net").
		GroupExpr("e.unit").
		Scan(ctx, &totals)
	if err != nil {
		return fmt.Errorf("ledger: sum entries: %w", err)
	}
	var errs []error
	for _, t := range totals {
		if !t.Net.IsZero() {
			errs = append(errs, fmt.Errorf("ledger: unit %s nets to %s, not zero", t.Unit, t.Net))
		}
	}
	return errors.Join(errs...)
}
