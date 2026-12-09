// Package tradepolicy reads a business's trading policy, which vendoring stores in app_trading_policy: leverage caps
// for every market and per asset class, blocked countries and venue pins. Each app's newest version is kept in memory briefly; a failed read is never kept, so the next caller asks
// again. It also reads the products and leverage cap of a KYC tier, which is not kept.
package tradepolicy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/marketclass"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
)

// DefaultTTL is how long an app's policy is kept when no other time is set.
const DefaultTTL = 10 * time.Second

// These are the answers Blocked gives: not blocked, blocked from every product, or blocked from perps only.
const (
	BlockedNone  = ""
	BlockedAll   = "all"
	BlockedPerps = "perps"
)

// These name the products a venue pin can be set for.
const (
	ProductPerps = "perps"
	ProductSpot  = "spot"
)

// Policy is one saved version of a business's trading policy; the zero value means the business saved none.
type Policy struct {
	bun.BaseModel `bun:"table:app_trading_policy,alias:atp"`

	AppID                  int              `bun:"app_id,pk"`
	Version                int              `bun:"version,pk"`
	MaxLeverage            *decimal.Decimal `bun:"max_leverage"`
	MaxLeverageCrypto      *decimal.Decimal `bun:"max_leverage_crypto"`
	MaxLeverageStocks      *decimal.Decimal `bun:"max_leverage_stocks"`
	MaxLeverageCommodities *decimal.Decimal `bun:"max_leverage_commodities"`
	MaxLeverageForex       *decimal.Decimal `bun:"max_leverage_forex"`
	BlockedCountries       []string         `bun:"blocked_countries,array"`
	BlockedPerpsCountries  []string         `bun:"blocked_perps_countries,array"`
	PinnedPerpsVenue       *string          `bun:"pinned_perps_venue"`
	PinnedSpotVenue        *string          `bun:"pinned_spot_venue"`
}

// ClassCap returns the policy's leverage cap for an asset class, or nil when none is set.
func (p Policy) ClassCap(class string) *decimal.Decimal {
	switch class {
	case marketclass.Crypto:
		return p.MaxLeverageCrypto
	case marketclass.Stocks:
		return p.MaxLeverageStocks
	case marketclass.Commodities:
		return p.MaxLeverageCommodities
	case marketclass.Forex:
		return p.MaxLeverageForex
	}
	return nil
}

// SymbolCap returns the policy's leverage cap for a market's asset class, from the venue's class name when it gives one and the symbol otherwise, or nil when none is set.
func (p Policy) SymbolCap(symbol, venueClass string) *decimal.Decimal {
	return p.ClassCap(marketclass.Of(symbol, venueClass))
}

// ClassCaps returns the per-class leverage caps that are set, as decimal strings keyed by asset class.
func (p Policy) ClassCaps() map[string]string {
	out := map[string]string{}
	for _, class := range marketclass.Classes() {
		if c := p.ClassCap(class); c != nil {
			out[class] = c.String()
		}
	}
	return out
}

// Blocked says how far a customer of the given country is blocked: from everything, from perps only or not at all; an unknown country is never blocked.
func (p Policy) Blocked(country *string) string {
	switch {
	case country == nil || *country == "":
		return BlockedNone
	case slices.Contains(p.BlockedCountries, *country):
		return BlockedAll
	case slices.Contains(p.BlockedPerpsCountries, *country):
		return BlockedPerps
	}
	return BlockedNone
}

// VenuePins returns the venue each product is pinned to, with only the products that have a pin.
func (p Policy) VenuePins() map[string]string {
	out := map[string]string{}
	if p.PinnedPerpsVenue != nil {
		out[ProductPerps] = *p.PinnedPerpsVenue
	}
	if p.PinnedSpotVenue != nil {
		out[ProductSpot] = *p.PinnedSpotVenue
	}
	return out
}

// Lowest returns the lowest of the given leverage caps that are set and positive, or nil when none is.
func Lowest(caps ...*decimal.Decimal) *decimal.Decimal {
	var out *decimal.Decimal
	for _, c := range caps {
		if c != nil && c.IsPositive() && (out == nil || c.LessThan(*out)) {
			out = c
		}
	}
	return out
}

// Reader reads trading policies and keeps each app's newest one for the cache time.
type Reader struct {
	db  bun.IDB
	ttl time.Duration
	now func() time.Time

	mu   sync.Mutex
	apps map[int]kept
}

// kept is one app's policy and when it was read.
type kept struct {
	policy Policy
	at     time.Time
}

// New returns a reader on db that keeps each app's policy for ttl; a ttl of zero reads every time.
func New(db bun.IDB, ttl time.Duration) *Reader {
	return &Reader{db: db, ttl: ttl, now: time.Now, apps: map[int]kept{}}
}

// For returns the app's policy in force, the zero Policy when it saved none, reading it again once the kept one is older than the cache time.
func (r *Reader) For(ctx context.Context, appID int) (Policy, error) {
	r.mu.Lock()
	k, ok := r.apps[appID]
	r.mu.Unlock()
	if ok && r.now().Sub(k.at) < r.ttl {
		return k.policy, nil
	}
	policy, err := r.read(ctx, appID)
	if err != nil {
		return Policy{}, err
	}
	r.mu.Lock()
	r.apps[appID] = kept{policy: policy, at: r.now()}
	r.mu.Unlock()
	return policy, nil
}

// read loads the app's highest policy version with one query; no row is the zero Policy.
func (r *Reader) read(ctx context.Context, appID int) (Policy, error) {
	var row Policy
	err := r.db.NewSelect().Model(&row).Where("app_id = ?", appID).OrderExpr("version DESC").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{}, fmt.Errorf("tradepolicy: read policy of app %d: %w", appID, err)
	}
	return row, nil
}

// Tier is what a KYC tier lets its customers trade: spot, perps and the highest leverage, nil for no cap.
type Tier struct {
	SpotEnabled  bool             `bun:"spot_enabled"`
	PerpsEnabled bool             `bun:"perps_enabled"`
	MaxLeverage  *decimal.Decimal `bun:"max_leverage"`
}

// TierFor returns the customer's tier in its newest version already in force; a tier with no row allows both products with no cap.
func TierFor(ctx context.Context, db bun.IDB, appID int, tier int16) (Tier, error) {
	var row Tier
	err := db.NewSelect().Table("tier_limit").Column("spot_enabled", "perps_enabled", "max_leverage").
		Where("app_id = ?", appID).
		Where("tier = ?", tier).
		Where("effective_at <= now()").
		OrderExpr("version DESC").
		Limit(1).
		Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return Tier{SpotEnabled: true, PerpsEnabled: true}, nil
	}
	return row, err
}
