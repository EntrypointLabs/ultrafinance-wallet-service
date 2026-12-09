// The business's trading rules an order must pass before the customer's wallet signs: product on, a prediction buy's
// venue switched on in vendoring (sells always pass), market listed and enabled, leverage (the business's policy caps
// included) and price within bounds, and each opening order within the order and 24-hour turnover caps. Turnover
// check, signature and record share one customer lock; the signing rate and venue switches fail closed.

package signing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/tradepolicy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// These are the defaults used when an app has no row, or an empty column, in app_trading_limit.
const (
	DefaultPriceBandBps = 500
	DefaultSignRPS      = 20
	DefaultSignBurst    = 40
	DefaultMarketTTL    = 2 * time.Second
	DefaultTurnoverWait = 3 * time.Second
)

// codeLockNotAvailable is the Postgres error code for a lock wait that ran past lock_timeout.
const codeLockNotAvailable = "55P03"

// DefaultMaxOrderUSDC is the most USDC one order on any venue may move when neither the app nor the settings set a cap.
var DefaultMaxOrderUSDC = decimal.NewFromInt(100_000)

// DefaultMaxDailyTurnoverUSDC is the most USDC a customer's signed orders may move in 24 hours when neither the app nor the settings set a cap.
var DefaultMaxDailyTurnoverUSDC = decimal.NewFromInt(1_000_000)

// These are how market rows name Hyperliquid and the products customers trade.
const (
	venueName          = "hyperliquid"
	productPerps       = "perps"
	productSpot        = "spot"
	productPredictions = "predictions"
)

var ErrTradeRefused = errors.New("signing: trade is outside the business's trading rules")

var ErrMarketDataUnavailable = errors.New("signing: venue market data is unavailable")

var ErrTurnoverBusy = errors.New("signing: another order for this customer is being signed; retry shortly")

var ErrRateStoreUnavailable = errors.New("signing: the shared signing rate store is unavailable; retry shortly")

var ErrPredictionVenuesUnavailable = errors.New("signing: the business's prediction venue switches cannot be read; retry shortly")

// PredictionVenues says whether a business has switched a prediction venue on in the vendoring console.
type PredictionVenues interface {
	Enabled(ctx context.Context, appID int, venue string) (bool, error)
}

// RateLimitedError is a refusal because the app signed too many actions too quickly, with how long to wait.
type RateLimitedError struct {
	Wait time.Duration
}

// Error describes the refusal.
func (e RateLimitedError) Error() string {
	return "signing: this business is signing trades too quickly"
}

// These are the codes a caller sees when an order breaks one of the business's limits.
const (
	CodeOrderAboveCap    = "order_above_cap"
	CodeDailyTurnover    = "daily_turnover_exceeded"
	CodePriceOutsideBand = "price_outside_band"
)

// LimitError refuses an order that breaks one of the business's limits, naming the limit by its code.
type LimitError struct {
	Code   string
	Detail string
}

// Error says the trade is outside the business's rules and which limit it broke.
func (e LimitError) Error() string { return fmt.Sprintf("%v: %s", ErrTradeRefused, e.Detail) }

// Unwrap lets the refusal be matched as ErrTradeRefused.
func (e LimitError) Unwrap() error { return ErrTradeRefused }

// LeverageAboveCapError refuses an opening order while the account's leverage on a market is above the cap, naming both.
type LeverageAboveCapError struct {
	Asset   int
	Coin    string
	Current int
	Cap     decimal.Decimal
}

// Error says which market's leverage is too high and what the cap is.
func (e LeverageAboveCapError) Error() string {
	return fmt.Sprintf("%v: the account's %dx leverage on %s is above the %sx cap; lower it first", ErrTradeRefused, e.Current, e.Coin, e.Cap)
}

// Unwrap lets the refusal be matched as ErrTradeRefused.
func (e LeverageAboveCapError) Unwrap() error { return ErrTradeRefused }

// Markets reads the venue figures the trading rules need.
type Markets interface {
	PerpDexs(ctx context.Context) ([]hyperliquid.PerpDex, error)
	PerpMarkets(ctx context.Context, dex hyperliquid.PerpDex) ([]hyperliquid.PerpMarket, error)
	ActiveLeverage(ctx context.Context, account, coin string) (int, error)
	OrderStatus(ctx context.Context, account, oid string) (hyperliquid.RestingOrder, error)
}

// TradeLimitsConfig holds the defaults for apps without their own settings and how long venue prices are reused.
type TradeLimitsConfig struct {
	PriceBandBps         int
	SignRPS              float64
	SignBurst            int
	MarketTTL            time.Duration
	MaxOrderUSDC         decimal.Decimal
	MaxDailyTurnoverUSDC decimal.Decimal
	TurnoverWait         time.Duration
}

// TradeLimits checks customers' trading actions against their business's rules.
type TradeLimits struct {
	db      bun.IDB
	markets Markets
	rates   middleware.RateLimitStore
	cfg     TradeLimitsConfig

	mu    sync.Mutex
	dexes perpCache[[]hyperliquid.PerpDex]
	perps map[int]perpCache[map[int]hyperliquid.PerpMarket]

	predictionVenues PredictionVenues
	policies         *tradepolicy.Reader
}

// WithPolicies sets the shared reader of the businesses' trading policies; without it each check reads the policy itself.
func (l *TradeLimits) WithPolicies(p *tradepolicy.Reader) *TradeLimits {
	l.policies = p
	return l
}

// WithPredictionVenues sets where the business's prediction venue switches are read; without it every prediction order is refused.
func (l *TradeLimits) WithPredictionVenues(v PredictionVenues) *TradeLimits {
	l.predictionVenues = v
	return l
}

// predictionVenueOn refuses a prediction buy on a venue the business has not switched on, and fails closed when the switches cannot be read.
func (l *TradeLimits) predictionVenueOn(ctx context.Context, appID int, venue string) error {
	if l.predictionVenues == nil {
		return fmt.Errorf("%w: no vendoring service is configured", ErrPredictionVenuesUnavailable)
	}
	on, err := l.predictionVenues.Enabled(ctx, appID, venue)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPredictionVenuesUnavailable, err)
	}
	if !on {
		return fmt.Errorf("%w: %s is switched off for this business", ErrTradeRefused, venue)
	}
	return nil
}

// NewTradeLimits returns the rules checker; rates may be nil to count each replica alone, and zero settings take the defaults.
func NewTradeLimits(db bun.IDB, markets Markets, rates middleware.RateLimitStore, cfg TradeLimitsConfig) *TradeLimits {
	if cfg.PriceBandBps <= 0 {
		cfg.PriceBandBps = DefaultPriceBandBps
	}
	if cfg.SignRPS <= 0 {
		cfg.SignRPS = DefaultSignRPS
	}
	if cfg.SignBurst <= 0 {
		cfg.SignBurst = DefaultSignBurst
	}
	if cfg.MarketTTL <= 0 {
		cfg.MarketTTL = DefaultMarketTTL
	}
	if !cfg.MaxOrderUSDC.IsPositive() {
		cfg.MaxOrderUSDC = DefaultMaxOrderUSDC
	}
	if !cfg.MaxDailyTurnoverUSDC.IsPositive() {
		cfg.MaxDailyTurnoverUSDC = DefaultMaxDailyTurnoverUSDC
	}
	if cfg.TurnoverWait <= 0 {
		cfg.TurnoverWait = DefaultTurnoverWait
	}
	if rates == nil {
		rates = middleware.NewMemoryRateLimitStore(middleware.DefaultRateLimitMaxKeys, middleware.DefaultRateLimitIdleTTL)
	}
	return &TradeLimits{db: db, markets: markets, rates: rates, cfg: cfg, policies: tradepolicy.New(db, 0)}
}

// appLimits are one app's band, signing rate, largest order and daily turnover per customer after defaults are applied.
type appLimits struct {
	BandBps              int
	SignRPS              float64
	SignBurst            int
	MaxOrderUSDC         decimal.Decimal
	MaxDailyTurnoverUSDC decimal.Decimal
}

// limitsFor reads an app's own band, rate and caps, filling empty settings with the defaults.
func (l *TradeLimits) limitsFor(ctx context.Context, appID int) (appLimits, error) {
	out := appLimits{
		BandBps: l.cfg.PriceBandBps, SignRPS: l.cfg.SignRPS, SignBurst: l.cfg.SignBurst,
		MaxOrderUSDC: l.cfg.MaxOrderUSDC, MaxDailyTurnoverUSDC: l.cfg.MaxDailyTurnoverUSDC,
	}
	var row AppTradingLimits
	err := l.db.NewSelect().Model(&row).Where("app_id = ?", appID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if row.PriceBandBps != nil {
		out.BandBps = *row.PriceBandBps
	}
	if row.SignRPS != nil {
		out.SignRPS = *row.SignRPS
	}
	if row.SignBurst != nil {
		out.SignBurst = *row.SignBurst
	}
	if row.MaxOrderUSDC != nil {
		out.MaxOrderUSDC = *row.MaxOrderUSDC
	}
	if row.MaxDailyTurnoverUSDC != nil {
		out.MaxDailyTurnoverUSDC = *row.MaxDailyTurnoverUSDC
	}
	return out, nil
}

// Allow takes one signature from the app's shared signing rate, or refuses with how long to wait; if the shared
// store fails (Redis and Postgres both down) the signature is refused with ErrRateStoreUnavailable, never let through.
func (l *TradeLimits) Allow(ctx context.Context, appID int) error {
	limits, err := l.limitsFor(ctx, appID)
	if err != nil {
		return err
	}
	key := "trade-sign:app:" + strconv.Itoa(appID)
	wait, err := l.rates.Take(ctx, key, limits.SignRPS, limits.SignBurst)
	if err != nil {
		return errors.Join(ErrRateStoreUnavailable, err)
	}
	if wait > 0 {
		return RateLimitedError{Wait: wait}
	}
	return nil
}

// Check refuses a trading action that breaks the business's rules for the customer's account; the daily turnover is checked under its lock when the action is signed.
func (l *TradeLimits) Check(ctx context.Context, appID int, tier int16, account string, action hyperliquid.TradeAction) error {
	if len(action.Orders) == 0 && action.Leverage == nil {
		return nil
	}
	product, err := l.productFor(ctx, appID, productPerps)
	if err != nil {
		return err
	}
	limits, err := l.limitsFor(ctx, appID)
	if err != nil {
		return err
	}
	tierCap, err := l.tierCap(ctx, appID, tier)
	if err != nil {
		return err
	}
	policy, err := l.policies.For(ctx, appID)
	if err != nil {
		return err
	}
	for _, o := range action.Orders {
		m, rule, err := l.market(ctx, appID, o.Asset)
		if err != nil {
			return err
		}
		if err := checkOrder(o, m, rule, limits.BandBps); err != nil {
			return err
		}
		if o.ReduceOnly {
			continue
		}
		if err := checkOrderCap(o.Size.Mul(o.Price), limits); err != nil {
			return err
		}
		current, err := l.markets.ActiveLeverage(ctx, account, m.Name)
		if err != nil {
			return fmt.Errorf("%w: leverage on %s: %v", ErrMarketDataUnavailable, m.Name, err)
		}
		if limit := leverageCap(m.MaxLeverage, rule, product, tierCap, policy, m.Name); limit.IsPositive() && decimal.NewFromInt(int64(current)).GreaterThan(limit) {
			return LeverageAboveCapError{Asset: o.Asset, Coin: m.Name, Current: current, Cap: limit}
		}
	}
	if lev := action.Leverage; lev != nil {
		m, rule, err := l.market(ctx, appID, lev.Asset)
		if err != nil {
			return err
		}
		if m.Delisted || rule.Status == "delisted" {
			return fmt.Errorf("%w: %s is delisted", ErrTradeRefused, m.Name)
		}
		if limit := leverageCap(m.MaxLeverage, rule, product, tierCap, policy, m.Name); limit.IsPositive() && decimal.NewFromInt(int64(lev.Leverage)).GreaterThan(limit) {
			return fmt.Errorf("%w: %dx leverage on %s is above the %sx cap", ErrTradeRefused, lev.Leverage, m.Name, limit)
		}
	}
	return nil
}

// openingNotional is the USDC the orders that are not reduce-only move: each one's size times its limit price.
func openingNotional(orders []hyperliquid.TradeOrder) decimal.Decimal {
	total := decimal.Zero
	for _, o := range orders {
		if !o.ReduceOnly {
			total = total.Add(o.Size.Mul(o.Price))
		}
	}
	return total
}

// checkOrderCap refuses one order moving more USDC than the app's largest order.
func checkOrderCap(notional decimal.Decimal, limits appLimits) error {
	if notional.GreaterThan(limits.MaxOrderUSDC) {
		return LimitError{Code: CodeOrderAboveCap, Detail: fmt.Sprintf("the order moves %s USDC, above this business's %s USDC cap", notional, limits.MaxOrderUSDC)}
	}
	return nil
}

// checkTurnover refuses opening orders worth amount when, with the customer's orders signed in the last 24 hours
// (other than the one named key, so a retry is not counted twice), they would pass the app's daily turnover cap.
func (l *TradeLimits) checkTurnover(ctx context.Context, appID int, customerID uuid.UUID, key string, amount decimal.Decimal, limits appLimits) error {
	if !amount.IsPositive() {
		return nil
	}
	var past decimal.Decimal
	err := l.db.NewSelect().
		TableExpr("signature_record AS sr").
		ColumnExpr("coalesce(sum((sr.summary->>'notional_usdc')::numeric), 0)").
		Where("sr.app_id = ?", appID).
		Where("sr.customer_id = ?", customerID).
		Where("sr.purpose = ?", PurposeTrade).
		Where("sr.outcome = 'signed'").
		Where("sr.occurred_at > now() - interval '24 hours'").
		Where("sr.summary->>'order_key' IS DISTINCT FROM ?", key).
		Scan(ctx, &past)
	if err != nil {
		return fmt.Errorf("signing: read daily turnover: %w", err)
	}
	if past.Add(amount).GreaterThan(limits.MaxDailyTurnoverUSDC) {
		return LimitError{Code: CodeDailyTurnover, Detail: fmt.Sprintf("%s USDC more would take the customer's last 24 hours past this business's %s USDC daily turnover cap (%s USDC so far)",
			amount, limits.MaxDailyTurnoverUSDC, past)}
	}
	return nil
}

// withTurnover runs fn holding the customer's turnover lock once t fits under the app's daily cap, refusing through
// refuse otherwise, so the check, the signature and its record happen one order at a time; a nil t or an intent
// already signed runs fn without the lock.
func (l *TradeLimits) withTurnover(ctx context.Context, db *bun.DB, in providercall.Intent, customerID uuid.UUID, t *Turnover, refuse func(error) error, fn func(context.Context) error) error {
	if t == nil {
		return fn(ctx)
	}
	done, err := providercall.Succeeded(ctx, db, in)
	if err != nil {
		return err
	}
	if done {
		return fn(ctx)
	}
	appID := *in.AppID
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := l.lockTurnover(ctx, tx, appID, customerID); err != nil {
			return err
		}
		limits, err := l.limitsFor(ctx, appID)
		if err != nil {
			return err
		}
		if err := l.checkTurnover(ctx, appID, customerID, t.Key, t.NotionalUSDC, limits); err != nil {
			return errors.Join(err, refuse(err))
		}
		return fn(ctx)
	})
}

// lockTurnover takes the customer's turnover lock until tx ends, waiting at most the configured time before refusing as busy.
func (l *TradeLimits) lockTurnover(ctx context.Context, tx bun.Tx, appID int, customerID uuid.UUID) error {
	wait := strconv.FormatInt(l.cfg.TurnoverWait.Milliseconds(), 10) + "ms"
	if _, err := tx.ExecContext(ctx, "select set_config('lock_timeout', ?, true)", wait); err != nil {
		return fmt.Errorf("signing: set turnover lock wait: %w", err)
	}
	err := lock.AdvisoryXact(ctx, tx, turnoverLockName(appID, customerID))
	var pgErr pgdriver.Error
	if errors.As(err, &pgErr) && pgErr.Field('C') == codeLockNotAvailable {
		return errors.Join(ErrTurnoverBusy, err)
	}
	return err
}

// turnoverLockName names the advisory lock one customer's daily turnover is checked and signed under.
func turnoverLockName(appID int, customerID uuid.UUID) string {
	return fmt.Sprintf("trade_turnover:%d:%s", appID, customerID)
}

// Turnover is the USDC a customer's order moves and the key naming it, kept in its signature's summary so the
// daily turnover can be summed from signature_record.
type Turnover struct {
	Key          string
	NotionalUSDC decimal.Decimal
}

// addTo returns summary with the order's key and USDC added, or summary unchanged when there is no turnover.
func (t *Turnover) addTo(summary map[string]any) map[string]any {
	if t == nil {
		return summary
	}
	out := make(map[string]any, len(summary)+2)
	maps.Copy(out, summary)
	out["order_key"], out["notional_usdc"] = t.Key, t.NotionalUSDC.String()
	return out
}

// tradeTurnover is the USDC a Hyperliquid action's opening orders move, keyed by the action's hash, or nil when none opens.
func tradeTurnover(action hyperliquid.TradeAction) *Turnover {
	total := openingNotional(action.Orders)
	if !total.IsPositive() {
		return nil
	}
	return &Turnover{Key: action.ConnectionID, NotionalUSDC: total}
}

// productRule is how far we approved perps for the app and whether the app switched them on.
type productRule struct {
	PlatformStatus string           `bun:"platform_status"`
	Ceiling        *decimal.Decimal `bun:"max_leverage_ceiling"`
	Enabled        bool             `bun:"enabled"`
}

// productFor refuses an app we have not approved for product, or that has not switched it on, and returns its ceiling.
func (l *TradeLimits) productFor(ctx context.Context, appID int, product string) (productRule, error) {
	var rule productRule
	err := l.db.NewSelect().
		TableExpr("app_capability AS ac").
		Join("JOIN app_product AS ap ON ap.app_id = ac.app_id AND ap.product = ac.capability").
		ColumnExpr("ac.platform_status, ac.max_leverage_ceiling, ap.enabled").
		Where("ac.app_id = ?", appID).
		Where("ac.capability = ?", product).
		Scan(ctx, &rule)
	if errors.Is(err, sql.ErrNoRows) {
		return rule, fmt.Errorf("%w: %s are not set up for this business", ErrTradeRefused, product)
	}
	if err != nil {
		return rule, err
	}
	if rule.PlatformStatus != "active" || !rule.Enabled {
		return rule, fmt.Errorf("%w: %s are not active for this business", ErrTradeRefused, product)
	}
	return rule, nil
}

// tierCap returns the leverage cap of the customer's tier in its newest version already in force, or nil for none.
func (l *TradeLimits) tierCap(ctx context.Context, appID int, tier int16) (*decimal.Decimal, error) {
	row, err := tradepolicy.TierFor(ctx, l.db, appID, tier)
	return row.MaxLeverage, err
}

// marketRule is our listing of a market and the app's own switch and cap for it.
type marketRule struct {
	Status     string           `bun:"status"`
	VenueMax   *decimal.Decimal `bun:"venue_max_leverage"`
	AssetClass sql.NullString   `bun:"asset_class"`
	AppEnabled bool             `bun:"enabled"`
	AppMax     *decimal.Decimal `bun:"max_leverage"`
}

// market returns the venue's perpetual for asset and the app's rule for it, refusing spot assets and unlisted markets.
func (l *TradeLimits) market(ctx context.Context, appID, asset int) (hyperliquid.PerpMarket, marketRule, error) {
	var rule marketRule
	if asset >= hyperliquid.SpotAssetOffset && asset < hyperliquid.BuilderPerpOffset {
		return hyperliquid.PerpMarket{}, rule, fmt.Errorf("%w: only perpetuals are traded", ErrTradeRefused)
	}
	m, err := l.perp(ctx, asset)
	if err != nil {
		return m, rule, err
	}
	rule, err = l.marketFor(ctx, appID, venueName, productPerps, m.Name)
	return m, rule, err
}

// marketFor returns our listing of a venue's market and the app's rule for it, refusing a market the app has not enabled.
func (l *TradeLimits) marketFor(ctx context.Context, appID int, venue, product, symbol string) (marketRule, error) {
	var rule marketRule
	err := l.db.NewSelect().
		TableExpr("market AS m").
		Join("JOIN app_market AS am ON am.market_id = m.id").
		ColumnExpr("m.status, m.venue_max_leverage, m.asset_class, am.enabled, am.max_leverage").
		Where("am.app_id = ?", appID).
		Where("m.venue = ?", venue).
		Where("m.product = ?", product).
		Where("m.symbol = ?", symbol).
		Scan(ctx, &rule)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !rule.AppEnabled) {
		return rule, fmt.Errorf("%w: %s is not enabled for this business", ErrTradeRefused, symbol)
	}
	return rule, err
}

// perpCache is one list read from Hyperliquid and when it was read.
type perpCache[T any] struct {
	value T
	at    time.Time
}

// fresh reports whether the list was read within ttl.
func (c perpCache[T]) fresh(ttl time.Duration) bool {
	return !c.at.IsZero() && time.Since(c.at) <= ttl
}

// perp returns the venue's perpetual numbered asset on Hyperliquid's own exchange or a builder's, rereading that exchange's markets once older than the TTL.
func (l *TradeLimits) perp(ctx context.Context, asset int) (hyperliquid.PerpMarket, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if asset < 0 {
		return hyperliquid.PerpMarket{}, fmt.Errorf("%w: unknown asset %d", ErrTradeRefused, asset)
	}
	dex, err := l.perpDex(ctx, hyperliquid.PerpDexIndex(asset))
	if err != nil {
		return hyperliquid.PerpMarket{}, err
	}
	cached := l.perps[dex.Index]
	if !cached.fresh(l.cfg.MarketTTL) {
		list, err := l.markets.PerpMarkets(ctx, dex)
		if err != nil {
			return hyperliquid.PerpMarket{}, fmt.Errorf("%w: %v", ErrMarketDataUnavailable, err)
		}
		cached = perpCache[map[int]hyperliquid.PerpMarket]{value: make(map[int]hyperliquid.PerpMarket, len(list)), at: time.Now()}
		for _, m := range list {
			cached.value[m.Asset] = m
		}
		if l.perps == nil {
			l.perps = map[int]perpCache[map[int]hyperliquid.PerpMarket]{}
		}
		l.perps[dex.Index] = cached
	}
	m, ok := cached.value[asset]
	if !ok {
		return hyperliquid.PerpMarket{}, fmt.Errorf("%w: unknown asset %d", ErrTradeRefused, asset)
	}
	return m, nil
}

// perpDex returns the perpetuals exchange at index, a builder's from the list of exchanges reread once older than the TTL.
func (l *TradeLimits) perpDex(ctx context.Context, index int) (hyperliquid.PerpDex, error) {
	if index == 0 {
		return hyperliquid.PerpDex{}, nil
	}
	if !l.dexes.fresh(l.cfg.MarketTTL) {
		list, err := l.markets.PerpDexs(ctx)
		if err != nil {
			return hyperliquid.PerpDex{}, fmt.Errorf("%w: %v", ErrMarketDataUnavailable, err)
		}
		l.dexes = perpCache[[]hyperliquid.PerpDex]{value: list, at: time.Now()}
	}
	for _, d := range l.dexes.value {
		if d.Index == index {
			return d, nil
		}
	}
	return hyperliquid.PerpDex{}, fmt.Errorf("%w: unknown perpetuals exchange %d", ErrTradeRefused, index)
}

// checkOrder refuses an order on a delisted market, an opening order on a reduce-only one, and a price outside the band.
func checkOrder(o hyperliquid.TradeOrder, m hyperliquid.PerpMarket, rule marketRule, bandBps int) error {
	if m.Delisted || rule.Status == "delisted" {
		return fmt.Errorf("%w: %s is delisted", ErrTradeRefused, m.Name)
	}
	if rule.Status == "reduce_only" && !o.ReduceOnly {
		return fmt.Errorf("%w: %s only accepts orders that reduce a position", ErrTradeRefused, m.Name)
	}
	if !m.Mid.IsPositive() {
		return fmt.Errorf("%w: no price for %s", ErrMarketDataUnavailable, m.Name)
	}
	if o.Trigger == nil {
		return inBand(o.Price, m.Mid, bandBps, m.Name, "price")
	}
	if err := inBand(o.Price, o.Trigger.TriggerPx, bandBps, m.Name, "limit price against its trigger"); err != nil {
		return err
	}
	if firesNow(o, m.Mid) {
		return inBand(o.Trigger.TriggerPx, m.Mid, bandBps, m.Name, "trigger that would fire at once")
	}
	return nil
}

// inBand refuses price when it is further than bandBps basis points from ref.
func inBand(price, ref decimal.Decimal, bandBps int, name, what string) error {
	limit := ref.Mul(decimal.NewFromInt(int64(bandBps))).Div(decimal.NewFromInt(10_000))
	if price.Sub(ref).Abs().GreaterThan(limit) {
		return LimitError{Code: CodePriceOutsideBand, Detail: fmt.Sprintf("%s %s is more than %d bps from %s", name, what, bandBps, ref)}
	}
	return nil
}

// firesNow reports whether a trigger order's condition is already met at mid, so it would execute straight away:
// a take-profit sell and a stop-loss buy fire at or above the trigger, a stop-loss sell and a take-profit buy at or below.
func firesNow(o hyperliquid.TradeOrder, mid decimal.Decimal) bool {
	above := (!o.IsBuy && o.Trigger.Kind == "tp") || (o.IsBuy && o.Trigger.Kind == "sl")
	if above {
		return mid.GreaterThanOrEqual(o.Trigger.TriggerPx)
	}
	return mid.LessThanOrEqual(o.Trigger.TriggerPx)
}

// leverageCap is the lowest of the venue's live, our, the app's, the tier's and the policy's (every market and the market's asset class) caps, or zero when none is set.
func leverageCap(venueMax int, rule marketRule, product productRule, tierCap *decimal.Decimal, policy tradepolicy.Policy, symbol string) decimal.Decimal {
	caps := []*decimal.Decimal{rule.VenueMax, rule.AppMax, product.Ceiling, tierCap, policy.MaxLeverage, policy.SymbolCap(symbol, rule.AssetClass.String)}
	if venueMax > 0 {
		venue := decimal.NewFromInt(int64(venueMax))
		caps = append(caps, &venue)
	}
	if limit := tradepolicy.Lowest(caps...); limit != nil {
		return *limit
	}
	return decimal.Zero
}

// AppTradingLimits is one business's own price band, signing rate, largest order and daily turnover per customer; an empty field means the default.
type AppTradingLimits struct {
	bun.BaseModel `bun:"table:app_trading_limit"`

	AppID                int              `bun:"app_id,pk" json:"-"`
	PriceBandBps         *int             `bun:"price_band_bps" json:"price_band_bps"`
	SignRPS              *float64         `bun:"sign_rps" json:"sign_rps"`
	SignBurst            *int             `bun:"sign_burst" json:"sign_burst"`
	MaxOrderUSDC         *decimal.Decimal `bun:"max_order_usdc" json:"max_order_usdc"`
	MaxDailyTurnoverUSDC *decimal.Decimal `bun:"max_daily_turnover_usdc" json:"max_daily_turnover_usdc"`
	UpdatedBy            uuid.UUID        `bun:"updated_by" json:"-"`
	UpdatedAt            time.Time        `bun:"updated_at,nullzero,default:now()" json:"-"`
}

// same reports whether two settings name the same band, rate and caps.
func (a AppTradingLimits) same(b AppTradingLimits) bool {
	return eqPtr(a.PriceBandBps, b.PriceBandBps) && eqPtr(a.SignRPS, b.SignRPS) && eqPtr(a.SignBurst, b.SignBurst) &&
		eqDecimal(a.MaxOrderUSDC, b.MaxOrderUSDC) && eqDecimal(a.MaxDailyTurnoverUSDC, b.MaxDailyTurnoverUSDC)
}

// eqDecimal reports whether two optional amounts are both empty or hold the same number.
func eqDecimal(a, b *decimal.Decimal) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

// eqPtr reports whether two optional values are both empty or hold the same value.
func eqPtr[T comparable](a, b *T) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// SetAppTradingLimits saves a business's band, rate and caps and records the change in the audit trail, under a row lock
// so concurrent changes apply one after the other; repeating the same settings changes and records nothing.
func SetAppTradingLimits(ctx context.Context, db *bun.DB, appID int, staffID uuid.UUID, in AppTradingLimits, reason string) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		exists, err := tx.NewSelect().Table("app").Where("app_id = ?", appID).Exists(ctx)
		if err != nil {
			return err
		}
		if !exists {
			return httperror.NotFound("business not found")
		}
		var before AppTradingLimits
		err = tx.NewSelect().Model(&before).Where("app_id = ?", appID).For("UPDATE").Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && before.same(in) {
			return nil
		}
		in.AppID, in.UpdatedBy, in.UpdatedAt = appID, staffID, time.Now()
		_, err = tx.NewInsert().Model(&in).
			On("CONFLICT (app_id) DO UPDATE").
			Set("price_band_bps = EXCLUDED.price_band_bps").
			Set("sign_rps = EXCLUDED.sign_rps").
			Set("sign_burst = EXCLUDED.sign_burst").
			Set("max_order_usdc = EXCLUDED.max_order_usdc").
			Set("max_daily_turnover_usdc = EXCLUDED.max_daily_turnover_usdc").
			Set("updated_by = EXCLUDED.updated_by").
			Set("updated_at = EXCLUDED.updated_at").
			Exec(ctx)
		if err != nil {
			return err
		}
		actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staffID.String()}
		event := audit.App(appID, actor, "trading_limits.set", "app", strconv.Itoa(appID)).With(before, in).Because(reason)
		return audit.Record(ctx, tx, event)
	})
}

// SolanaOrder is routing's account of a Solana venue order: market (empty for none), USDC spent, leverage and reduce-only flag.
type SolanaOrder struct {
	Venue        string
	Market       string
	NotionalUSDC *decimal.Decimal
	Leverage     *decimal.Decimal
	ReduceOnly   bool
}

// solanaProducts names the product each Solana venue trades.
var solanaProducts = map[string]string{venueJupiter: productSpot, venuePhoenix: productPerps, venueWorld: productPredictions, venueJupiterPM: productPredictions}

// CheckSolana refuses a Solana venue order outside the business's rules, letting a prediction sell (no USDC spent) past the venue switch.
func (l *TradeLimits) CheckSolana(ctx context.Context, appID int, tier int16, o SolanaOrder) error {
	product, ok := solanaProducts[o.Venue]
	if !ok {
		return fmt.Errorf("%w: %q is not a Solana venue", ErrTradeRefused, o.Venue)
	}
	if o.Market == "" {
		if product == productPerps && o.NotionalUSDC == nil && o.Leverage == nil {
			return nil
		}
		return fmt.Errorf("%w: a %s order must name its market", ErrTradeRefused, o.Venue)
	}
	if product != productPerps && o.NotionalUSDC == nil {
		return fmt.Errorf("%w: a %s order must say how much USDC it spends", ErrTradeRefused, o.Venue)
	}
	rule, err := l.productFor(ctx, appID, product)
	if err != nil {
		return err
	}
	opens := !o.ReduceOnly
	if product != productPerps {
		opens = o.NotionalUSDC.IsPositive()
	}
	if product == productPredictions && opens {
		if err := l.predictionVenueOn(ctx, appID, o.Venue); err != nil {
			return err
		}
	}
	market, err := l.marketFor(ctx, appID, o.Venue, product, o.Market)
	if err != nil {
		return err
	}
	switch {
	case market.Status == "delisted":
		return fmt.Errorf("%w: %s is delisted", ErrTradeRefused, o.Market)
	case market.Status == "reduce_only" && opens:
		return fmt.Errorf("%w: %s only accepts orders that reduce a position", ErrTradeRefused, o.Market)
	}
	limits, err := l.limitsFor(ctx, appID)
	if err != nil {
		return err
	}
	if err := checkNotional(o, limits); err != nil {
		return err
	}
	if product != productPerps || o.ReduceOnly {
		return nil
	}
	if o.Leverage == nil || !o.Leverage.IsPositive() {
		return fmt.Errorf("%w: a %s order must name its leverage", ErrTradeRefused, o.Venue)
	}
	if o.NotionalUSDC == nil || !o.NotionalUSDC.IsPositive() {
		return fmt.Errorf("%w: an opening %s order must say how much USDC it moves", ErrTradeRefused, o.Venue)
	}
	tierCap, err := l.tierCap(ctx, appID, tier)
	if err != nil {
		return err
	}
	policy, err := l.policies.For(ctx, appID)
	if err != nil {
		return err
	}
	if limit := leverageCap(0, market, rule, tierCap, policy, o.Market); limit.IsPositive() && o.Leverage.GreaterThan(limit) {
		return fmt.Errorf("%w: %sx leverage on %s is above the %sx cap", ErrTradeRefused, o.Leverage, o.Market, limit)
	}
	return nil
}

// checkNotional refuses an order whose USDC is negative or above the app's largest order.
func checkNotional(o SolanaOrder, limits appLimits) error {
	if o.NotionalUSDC == nil {
		return nil
	}
	if o.NotionalUSDC.IsNegative() {
		return fmt.Errorf("%w: an order cannot spend a negative amount of USDC", ErrTradeRefused)
	}
	return checkOrderCap(*o.NotionalUSDC, limits)
}

// solanaTurnover is the USDC a Solana venue order spends, keyed by its message hash, or nil when it names none or is a
// perp order that only reduces; reduce-only means nothing for a swap, so it never takes a swap out of the turnover.
func solanaTurnover(key string, o SolanaOrder) *Turnover {
	if o.NotionalUSDC == nil || !o.NotionalUSDC.IsPositive() || (o.ReduceOnly && solanaProducts[o.Venue] == productPerps) {
		return nil
	}
	return &Turnover{Key: key, NotionalUSDC: *o.NotionalUSDC}
}
