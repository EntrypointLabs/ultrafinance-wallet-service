// The business trading fee a customer's order must carry. A business sets a perp and a spot fee in app_trading_fee; our one
// active builder wallet collects it on Hyperliquid. A customer referred with a fee discount pays the fee less that
// discount, under the terms in force when they were linked, until the discount's days run out; the result is rounded
// down to whole tenths of a basis point. An order must name exactly that builder and fee once the customer's account
// has approved the builder up to it, and no builder before that or when the fee is zero. A modify cannot name a
// builder, so while a fee is due each modified order must stay an open order's market and side and not grow its size.

package signing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

// RoleBuilder is the platform wallet role of the builder that collects every business's trading fee.
const RoleBuilder = "builder"

var ErrBuilderFee = errors.New("signing: the order's builder fee is not the customer's trading fee")

var ErrBuilderAction = errors.New("signing: the builder wallet signs only its own fee claim and staff sweeps to our HyperCore till")

var ErrBuilderMissing = errors.New("signing: a business charges a trading fee but no builder wallet is active")

// BuilderTerms is the builder and fee a customer's orders carry now; a zero Fee means orders carry no builder.
type BuilderTerms struct {
	Address string
	Fee     int
}

// BuilderFeeMismatchError refuses an order whose builder or fee is not the customer's, naming the terms it must carry.
type BuilderFeeMismatchError struct {
	Want BuilderTerms
}

// Error says what the order must carry instead.
func (e BuilderFeeMismatchError) Error() string {
	if e.Want.Fee == 0 {
		return ErrBuilderFee.Error() + ": orders for this account must carry no builder"
	}
	return fmt.Sprintf("%v: orders for this account must carry builder %s with fee %d", ErrBuilderFee, e.Want.Address, e.Want.Fee)
}

// Unwrap lets the refusal be matched as ErrBuilderFee.
func (e BuilderFeeMismatchError) Unwrap() error { return ErrBuilderFee }

// ActiveBuilder returns the address of the active builder wallet, or "" when there is none.
func ActiveBuilder(ctx context.Context, db bun.IDB) (string, error) {
	var addr string
	err := db.NewSelect().Table("platform_wallet").Column("address").
		Where("role = ?", RoleBuilder).Where("status = 'active'").Limit(1).Scan(ctx, &addr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("signing: read builder wallet: %w", err)
	}
	return strings.ToLower(addr), nil
}

// These are the app_trading_fee columns holding a business's fee on each kind of trade.
const (
	feePerp = "perp_fee_tenth_bps"
	feeSpot = "spot_fee_tenth_bps"
)

// AppPerpFee returns the perp fee in force for a business, in tenths of a basis point; 0 when none is set.
func AppPerpFee(ctx context.Context, db bun.IDB, appID int, now time.Time) (int, error) {
	return appFee(ctx, db, appID, feePerp, now)
}

// appFee returns the fee in the given column of the business's trading fee in force, in tenths of a basis point; 0 when none is set.
func appFee(ctx context.Context, db bun.IDB, appID int, column string, now time.Time) (int, error) {
	var fee int
	err := db.NewSelect().Table("app_trading_fee").Column(column).
		Where("app_id = ?", appID).Where("effective_at <= ?", now).
		OrderExpr("version DESC").Limit(1).Scan(ctx, &fee)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("signing: read trading fee: %w", err)
	}
	return fee, nil
}

// refereeDiscount is the fee discount a referred customer was promised, and how long it lasts from the link.
type refereeDiscount struct {
	Pct      *decimal.Decimal `bun:"pct"`
	Days     *int             `bun:"days"`
	LinkedAt time.Time        `bun:"linked_at"`
}

// discountPct returns the fee discount a customer has now as a referee, in percent; zero when none applies.
func discountPct(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, now time.Time) (decimal.Decimal, error) {
	var d refereeDiscount
	err := db.NewSelect().
		TableExpr("referral AS r").
		Join("JOIN referral_settings AS s ON s.app_id = r.app_id AND s.version = r.settings_version").
		Join("JOIN referral_code AS c ON c.app_id = r.app_id AND c.id = r.code_id").
		ColumnExpr("coalesce(c.referee_discount_pct, s.referee_discount_pct) AS pct").
		ColumnExpr("s.referee_discount_days AS days").
		ColumnExpr("r.linked_at").
		Where("r.app_id = ?", appID).
		Where("r.referee_customer_id = ?", customerID).
		Where("r.status = 'active'").
		Scan(ctx, &d)
	if errors.Is(err, sql.ErrNoRows) {
		return decimal.Zero, nil
	}
	if err != nil {
		return decimal.Zero, fmt.Errorf("signing: read referral discount: %w", err)
	}
	if d.Pct == nil || !d.Pct.IsPositive() {
		return decimal.Zero, nil
	}
	if d.Days != nil && !now.Before(d.LinkedAt.AddDate(0, 0, *d.Days)) {
		return decimal.Zero, nil
	}
	return *d.Pct, nil
}

// EffectiveFee returns the fee a customer pays on a perp order now: the business's fee less any referee discount, rounded down.
func EffectiveFee(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, now time.Time) (int, error) {
	return effectiveFee(ctx, db, appID, customerID, feePerp, now)
}

// EffectiveSpotFee returns the fee a customer pays on a spot swap now: the business's spot fee less any referee discount, rounded down.
func EffectiveSpotFee(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, now time.Time) (int, error) {
	return effectiveFee(ctx, db, appID, customerID, feeSpot, now)
}

// effectiveFee returns the business's fee in column less the customer's referee discount, rounded down.
func effectiveFee(ctx context.Context, db bun.IDB, appID int, customerID uuid.UUID, column string, now time.Time) (int, error) {
	fee, err := appFee(ctx, db, appID, column, now)
	if err != nil || fee == 0 {
		return 0, err
	}
	pct, err := discountPct(ctx, db, appID, customerID, now)
	if err != nil {
		return 0, err
	}
	hundred := decimal.NewFromInt(100)
	return int(decimal.NewFromInt(int64(fee)).Mul(hundred.Sub(pct)).Div(hundred).Floor().IntPart()), nil
}

// builderApproved reports whether a customer's venue account approved builder for at least fee.
func builderApproved(ctx context.Context, db bun.IDB, appID int, venueAccountID uuid.UUID, builder string, fee int) (bool, error) {
	n, err := db.NewSelect().Table("builder_approval").
		Where("app_id = ?", appID).Where("venue_account_id = ?", venueAccountID).
		Where("status = 'approved'").Where("builder_address = ?", builder).Where("max_fee_tenth_bps >= ?", fee).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("signing: read builder approval: %w", err)
	}
	return n > 0, nil
}

// CustomerBuilderTerms returns the builder and fee a customer's orders must carry now: none until the account approved
// the builder for the fee, or when there is no fee or no active builder.
func CustomerBuilderTerms(ctx context.Context, db bun.IDB, appID int, customerID, venueAccountID uuid.UUID, now time.Time) (BuilderTerms, error) {
	builder, err := ActiveBuilder(ctx, db)
	if err != nil || builder == "" {
		return BuilderTerms{}, err
	}
	fee, err := EffectiveFee(ctx, db, appID, customerID, now)
	if err != nil || fee == 0 {
		return BuilderTerms{}, err
	}
	ok, err := builderApproved(ctx, db, appID, venueAccountID, builder, fee)
	if err != nil || !ok {
		return BuilderTerms{}, err
	}
	return BuilderTerms{Address: builder, Fee: fee}, nil
}

// CheckBuilder refuses an order action whose builder and fee differ from the customer's terms and, while a fee is due,
// a modify that grows an order or turns it into another; cancels and leverage carry no builder.
func (l *TradeLimits) CheckBuilder(ctx context.Context, account string, action hyperliquid.TradeAction, want BuilderTerms) error {
	switch action.Type {
	case "order":
		return checkOrderBuilder(action, want)
	case "modify", "batchModify":
		if want.Fee == 0 {
			return nil
		}
		for _, o := range action.Orders {
			if err := l.checkModify(ctx, account, o); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkModify refuses a modify unless it replaces an open order on the same market and side with no larger size,
// since the new order carries no builder and so earns no fee.
func (l *TradeLimits) checkModify(ctx context.Context, account string, o hyperliquid.TradeOrder) error {
	m, err := l.perp(ctx, o.Asset)
	if err != nil {
		return err
	}
	rest, err := l.markets.OrderStatus(ctx, account, o.Oid)
	if err != nil {
		return fmt.Errorf("%w: order %s: %v", ErrMarketDataUnavailable, o.Oid, err)
	}
	switch {
	case !rest.Open:
		return fmt.Errorf("%w: order %s is not open, and a modify carries no builder", ErrBuilderFee, o.Oid)
	case rest.Coin != m.Name || rest.IsBuy != o.IsBuy:
		return fmt.Errorf("%w: a modify carries no builder, so it may not move order %s to another market or side", ErrBuilderFee, o.Oid)
	case o.Size.GreaterThan(rest.Size):
		return fmt.Errorf("%w: a modify carries no builder, so it may not grow order %s from %s to %s", ErrBuilderFee, o.Oid, rest.Size, o.Size)
	}
	return nil
}

// checkOrderBuilder refuses an order action whose builder and fee differ from the customer's terms.
func checkOrderBuilder(action hyperliquid.TradeAction, want BuilderTerms) error {
	got := action.Builder
	switch {
	case want.Fee == 0 && got == nil:
		return nil
	case want.Fee > 0 && got != nil && got.Address == want.Address && got.Fee == want.Fee:
		return nil
	}
	return BuilderFeeMismatchError{Want: want}
}

// CheckBuilderReady refuses to run when some business charges a trading fee in force but no builder wallet is active.
func CheckBuilderReady(ctx context.Context, db bun.IDB, now time.Time) error {
	builder, err := ActiveBuilder(ctx, db)
	if err != nil || builder != "" {
		return err
	}
	n, err := db.NewSelect().TableExpr("app_trading_fee AS f").
		Where("f.perp_fee_tenth_bps > 0").
		Where("f.effective_at <= ?", now).
		Where("f.version = (SELECT max(l.version) FROM app_trading_fee AS l WHERE l.app_id = f.app_id AND l.effective_at <= ?)", now).
		Count(ctx)
	if err != nil {
		return fmt.Errorf("signing: read trading fees: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("%w: %d businesses", ErrBuilderMissing, n)
	}
	return nil
}

// expectedActionKey keys, in a context, the connection id of the one L1 action the builder wallet may sign.
type expectedActionKey struct{}

// ExpectAction marks ctx so the builder wallet may sign the Agent message for the L1 action with connectionID, and nothing else.
func ExpectAction(ctx context.Context, connectionID string) context.Context {
	return context.WithValue(ctx, expectedActionKey{}, strings.ToLower(connectionID))
}

// checkBuilderWallet lets the builder wallet sign only a staff sweep's usdSend to our HyperCore till, or the Agent message its claim set on ctx with ExpectAction.
func (a *AddressSigner) checkBuilderWallet(ctx context.Context, w walletRef, in typedDataJSON) error {
	if in.PrimaryType == privy.HyperliquidUsdSend {
		return a.checkBuilderSweep(ctx, w, in)
	}
	want, _ := ctx.Value(expectedActionKey{}).(string)
	got, _ := in.Message["connectionId"].(string)
	if want == "" || in.PrimaryType != "Agent" || !strings.EqualFold(got, want) {
		return ErrBuilderAction
	}
	return nil
}
