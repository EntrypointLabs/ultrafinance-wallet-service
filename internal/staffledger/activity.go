// A business's trading activity and its coins per network, read on the app's own connection. Activity comes from
// what settlement recorded: Hyperliquid and Phoenix fills in the ledger with what they traded in venue_fill, and
// Solana swaps in solana_trade. Fills settled before venue_fill existed carry no volume. Networks sum the app's
// wallet and venue holdings per chain.

package staffledger

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the product of a venue this service does not know and the longest activity window, in days.
const (
	productOther    = "other"
	maxActivityDays = 400
)

// venueProducts names the product each venue's trades are charged as.
var venueProducts = map[string]string{
	"hyperliquid": "perps",
	"phoenix":     "perps",
	"jupiter":     "spot",
	"jupiter_pm":  "predictions",
	"world":       "predictions",
}

// fillRefPrefixes start the external reference of every ledger post that settles one venue fill.
var fillRefPrefixes = []string{"hl:fill:", "phx:trade:"}

// fillEntry is one ledger entry of a settled fill, with the venue of the account it landed on when that is a venue account.
type fillEntry struct {
	TransactionID uuid.UUID    `bun:"transaction_id"`
	Kind          string       `bun:"kind"`
	CustomerID    uuid.UUID    `bun:"customer_id"`
	ExternalRef   string       `bun:"external_ref"`
	EffectiveAt   time.Time    `bun:"effective_at"`
	AccountKind   string       `bun:"account_kind"`
	Direction     string       `bun:"direction"`
	Amount        model.Amount `bun:"amount"`
	Venue         *string      `bun:"venue"`
}

// fillRow is what one settled fill traded, in USDC base units.
type fillRow struct {
	ExternalRef string       `bun:"external_ref"`
	CustomerID  uuid.UUID    `bun:"customer_id"`
	Venue       string       `bun:"venue"`
	Notional    model.Amount `bun:"notional"`
	FilledAt    time.Time    `bun:"filled_at"`
}

// swapRow is one settled Solana swap and the venue it was recorded on.
type swapRow struct {
	CustomerID uuid.UUID    `bun:"customer_id"`
	Signature  string       `bun:"signature"`
	CreatedAt  time.Time    `bun:"created_at"`
	USDCChange model.Amount `bun:"usdc_change"`
	Fee        model.Amount `bun:"fee"`
	Venue      string       `bun:"venue"`
}

// trade is one settled fill or swap with what it moved and earned; volume is nil when the venue did not report it.
type trade struct {
	ref       string
	customer  uuid.UUID
	venue     string
	at        time.Time
	volume    *model.Amount
	fees      model.Amount
	venueFees model.Amount
}

// tally adds up trades into the figures one row of the activity reply shows.
type tally struct {
	trades    map[string]bool
	traders   map[uuid.UUID]bool
	volume    model.Amount
	noVolume  bool
	fees      model.Amount
	venueFees model.Amount
}

// newTally returns an empty tally.
func newTally() *tally {
	return &tally{trades: map[string]bool{}, traders: map[uuid.UUID]bool{}, volume: model.NewAmount(0), fees: model.NewAmount(0), venueFees: model.NewAmount(0)}
}

// add counts one trade.
func (t *tally) add(tr trade) {
	t.trades[tr.ref] = true
	t.traders[tr.customer] = true
	t.fees = t.fees.Add(tr.fees)
	t.venueFees = t.venueFees.Add(tr.venueFees)
	if tr.volume == nil {
		t.noVolume = true
		return
	}
	t.volume = t.volume.Add(*tr.volume)
}

// figures returns the tally as reply figures, with no volume when any trade in it had none.
func (t *tally) figures() activityFigures {
	out := activityFigures{Trades: len(t.trades), Traders: len(t.traders), Fees: t.fees, VenueFees: t.venueFees}
	if !t.noVolume {
		volume := t.volume
		out.Volume = &volume
	}
	return out
}

// ProductOf returns the product a venue's trades count as.
func ProductOf(venue string) string {
	if p, ok := venueProducts[venue]; ok {
		return p
	}
	return productOther
}

// TradingActivity returns the business's settled trades from from up to to, in total, per product, per venue and per UTC day.
func (s *Statements) TradingActivity(ctx context.Context, appID int, from, to time.Time) (activityReply, error) {
	fills, err := s.fills(ctx, appID, from, to)
	if err != nil {
		return activityReply{}, err
	}
	swaps, err := s.swaps(ctx, appID, from, to)
	if err != nil {
		return activityReply{}, err
	}
	return summarise(from, to, append(fills, swaps...)), nil
}

// CustomerVolumes returns the USDC each given customer traded from from up to to; a customer with a fill settled before fills recorded what they traded gets nil.
func (s *Statements) CustomerVolumes(ctx context.Context, appID int, customerIDs []uuid.UUID, from, to time.Time) (map[uuid.UUID]*model.Amount, error) {
	fills, err := s.fills(ctx, appID, from, to)
	if err != nil {
		return nil, err
	}
	swaps, err := s.swaps(ctx, appID, from, to)
	if err != nil {
		return nil, err
	}
	byCustomer := make(map[uuid.UUID]*tally, len(customerIDs))
	for _, id := range customerIDs {
		byCustomer[id] = newTally()
	}
	for _, tr := range append(fills, swaps...) {
		if t, ok := byCustomer[tr.customer]; ok {
			t.add(tr)
		}
	}
	out := make(map[uuid.UUID]*model.Amount, len(byCustomer))
	for id, t := range byCustomer {
		out[id] = t.figures().Volume
	}
	return out, nil
}

// fills reads the ledger posts of the business's venue fills in the window and folds them into one trade per fill.
func (s *Statements) fills(ctx context.Context, appID int, from, to time.Time) ([]trade, error) {
	var rows []fillEntry
	err := s.db.NewRaw(`
		SELECT t.id AS transaction_id, t.kind, t.customer_id, t.external_ref, t.effective_at,
		       a.kind AS account_kind, e.direction, e.amount, va.venue
		FROM ledger_transaction AS t
		JOIN ledger_entry AS e ON e.ledger_transaction_id = t.id
		JOIN ledger_account AS a ON a.id = e.ledger_account_id
		LEFT JOIN venue_account AS va ON va.app_id = a.app_id AND va.id = a.venue_account_id
		WHERE t.app_id = ?
		  AND t.kind IN (?)
		  AND t.effective_at >= ? AND t.effective_at < ?
		  AND (starts_with(t.external_ref, ?) OR starts_with(t.external_ref, ?))
		ORDER BY t.effective_at`,
		appID, bun.In([]string{ledger.KindBusinessFee, ledger.KindVenueFee, ledger.KindTradeSettlement}),
		from, to, fillRefPrefixes[0], fillRefPrefixes[1]).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	trades := foldFills(rows)
	refs := make([]string, 0, len(trades))
	for _, tr := range trades {
		refs = append(refs, tr.ref)
	}
	var traded []fillRow
	err = s.db.NewRaw(`
		SELECT f.external_ref, f.customer_id, f.venue, f.notional, f.filled_at
		FROM venue_fill AS f
		WHERE f.app_id = ?
		  AND ((f.filled_at >= ? AND f.filled_at < ?) OR f.external_ref = ANY(?))
		ORDER BY f.filled_at`,
		appID, from, to, pgdialect.Array(refs)).Scan(ctx, &traded)
	if err != nil {
		return nil, err
	}
	return withVolume(trades, traded, from, to), nil
}

// withVolume gives each fill the notional venue_fill holds for it, and adds the recorded fills in the window that
// posted nothing to the ledger, such as a fee-free opening fill, as trades with no fees.
func withVolume(trades []trade, traded []fillRow, from, to time.Time) []trade {
	byRef := map[string]fillRow{}
	for _, f := range traded {
		byRef[f.ExternalRef] = f
	}
	for i := range trades {
		if f, ok := byRef[trades[i].ref]; ok {
			volume := f.Notional
			trades[i].volume = &volume
			delete(byRef, trades[i].ref)
		}
	}
	for _, f := range traded {
		if _, ok := byRef[f.ExternalRef]; !ok || f.FilledAt.Before(from) || !f.FilledAt.Before(to) {
			continue
		}
		volume := f.Notional
		trades = append(trades, trade{ref: f.ExternalRef, customer: f.CustomerID, venue: f.Venue, at: f.FilledAt, volume: &volume, fees: model.NewAmount(0), venueFees: model.NewAmount(0)})
	}
	return trades
}

// foldFills merges the entries of each fill's posts into one trade, keyed by the fill's reference without a date suffix.
func foldFills(rows []fillEntry) []trade {
	byRef := map[string]*trade{}
	var order []string
	for _, r := range rows {
		ref, _, _ := strings.Cut(r.ExternalRef, "@")
		tr, ok := byRef[ref]
		if !ok {
			tr = &trade{ref: ref, customer: r.CustomerID, at: r.EffectiveAt, fees: model.NewAmount(0), venueFees: model.NewAmount(0)}
			byRef[ref] = tr
			order = append(order, ref)
		}
		if r.Venue != nil {
			tr.venue = *r.Venue
		}
		switch {
		case r.Kind == ledger.KindBusinessFee && r.AccountKind == ledger.AccountBusinessFeeRevenue && r.Direction == ledger.Credit:
			tr.fees = tr.fees.Add(r.Amount)
		case r.Kind == ledger.KindVenueFee && r.AccountKind == ledger.AccountVenueHolding:
			tr.venueFees = tr.venueFees.Add(r.Amount)
		}
	}
	out := make([]trade, 0, len(order))
	for _, ref := range order {
		out = append(out, *byRef[ref])
	}
	return out
}

// swaps reads the business's settled Solana swaps in the window as trades whose volume is the USDC they moved.
func (s *Statements) swaps(ctx context.Context, appID int, from, to time.Time) ([]trade, error) {
	var rows []swapRow
	err := s.db.NewRaw(`
		SELECT st.customer_id, st.signature, st.created_at, st.usdc_change, st.fee, va.venue
		FROM solana_trade AS st
		JOIN venue_account AS va ON va.app_id = st.app_id AND va.id = st.venue_account_id
		WHERE st.app_id = ? AND st.created_at >= ? AND st.created_at < ?
		ORDER BY st.created_at`, appID, from, to).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	out := make([]trade, 0, len(rows))
	for _, r := range rows {
		volume := r.USDCChange
		if volume.Sign() < 0 {
			volume = volume.Neg()
		}
		out = append(out, trade{ref: "sol:" + r.Signature, customer: r.CustomerID, venue: r.Venue, at: r.CreatedAt, volume: &volume, fees: r.Fee, venueFees: model.NewAmount(0)})
	}
	return out, nil
}

// summarise adds the trades up in total, per product, per venue and per UTC day, each list sorted by name or date.
func summarise(from, to time.Time, trades []trade) activityReply {
	everyone := newTally()
	products := map[string]*tally{}
	venues := map[string]*tally{}
	days := map[string]*tally{}
	dayProducts := map[string]map[string]*tally{}
	for _, tr := range trades {
		product := ProductOf(tr.venue)
		day := tr.at.UTC().Format(time.DateOnly)
		everyone.add(tr)
		tallyOf(products, product).add(tr)
		tallyOf(venues, tr.venue).add(tr)
		tallyOf(days, day).add(tr)
		if dayProducts[day] == nil {
			dayProducts[day] = map[string]*tally{}
		}
		tallyOf(dayProducts[day], product).add(tr)
	}
	out := activityReply{From: from, To: to, Traders: len(everyone.traders), Products: productViews(products), Venues: []venueActivityView{}, Days: []dayActivityView{}}
	for _, venue := range sortedKeys(venues) {
		out.Venues = append(out.Venues, venueActivityView{Venue: venue, Product: ProductOf(venue), activityFigures: venues[venue].figures()})
	}
	for _, day := range sortedKeys(days) {
		out.Days = append(out.Days, dayActivityView{Date: day, Traders: len(days[day].traders), Products: productViews(dayProducts[day])})
	}
	return out
}

// tallyOf returns the named tally, adding an empty one when it is missing.
func tallyOf(m map[string]*tally, name string) *tally {
	if m[name] == nil {
		m[name] = newTally()
	}
	return m[name]
}

// productViews lists product tallies sorted by product.
func productViews(m map[string]*tally) []productActivityView {
	out := make([]productActivityView, 0, len(m))
	for _, product := range sortedKeys(m) {
		out = append(out, productActivityView{Product: product, activityFigures: m[product].figures()})
	}
	return out
}

// sortedKeys returns a map's keys in order.
func sortedKeys(m map[string]*tally) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Networks returns what the business's customer wallets, venue accounts and deposit addresses hold, per chain and unit.
func (s *Statements) Networks(ctx context.Context, appID int) ([]networkView, error) {
	rows := []networkView{}
	err := s.db.NewRaw(`
		SELECT s.chain_id, a.unit, s.decimals, sum(b.balance) AS held
		FROM ledger_account AS a
		JOIN account_balance AS b ON b.ledger_account_id = a.id
		JOIN asset AS s ON s.id = a.asset_id
		WHERE a.app_id = ? AND a.kind IN (?)
		GROUP BY s.chain_id, a.unit, s.decimals
		ORDER BY s.chain_id, a.unit`,
		appID, bun.In([]string{ledger.AccountWalletHolding, ledger.AccountVenueHolding})).Scan(ctx, &rows)
	return rows, err
}
