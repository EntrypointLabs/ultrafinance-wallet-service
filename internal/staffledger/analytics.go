// A business's open interest, liquidations and signup cohorts, read on the app's own connection. Open interest comes
// from the daily readings the open interest worker writes, liquidations from what settlement recorded, and cohorts
// from each customer's signup time and the trades recorded in venue_fill and solana_trade.

package staffledger

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are how many markets and recent liquidations a reply lists, the decimals of USDC and the cohort periods.
const (
	topMarkets   = 10
	recentLiqs   = 20
	usdcDecimals = 6
	periodWeek   = "week"
	periodMonth  = "month"
)

// interestRow is one venue's or market's reading on one UTC day.
type interestRow struct {
	Venue     string       `bun:"venue"`
	Symbol    string       `bun:"symbol"`
	Day       time.Time    `bun:"day"`
	Long      model.Amount `bun:"long_notional"`
	Short     model.Amount `bun:"short_notional"`
	Positions int          `bun:"positions"`
	TakenAt   time.Time    `bun:"taken_at"`
}

// figures returns the row's long, short and positions.
func (r interestRow) figures() interestFigures {
	return interestFigures{Long: r.Long, Short: r.Short, Positions: r.Positions}
}

// add returns the figures with other's added.
func (f interestFigures) add(other interestFigures) interestFigures {
	return interestFigures{Long: f.Long.Add(other.Long), Short: f.Short.Add(other.Short), Positions: f.Positions + other.Positions}
}

// zeroInterest returns figures with nothing open.
func zeroInterest() interestFigures {
	return interestFigures{Long: model.NewAmount(0), Short: model.NewAmount(0)}
}

// OpenInterest returns the latest reading of each venue with its biggest markets, and every UTC day from from up to to that was read.
func (s *Statements) OpenInterest(ctx context.Context, appID int, from, to time.Time) (openInterestReply, error) {
	out := openInterestReply{From: from, To: to, Now: zeroInterest(), Venues: []interestVenueView{}, Markets: []interestMarketView{}, Days: []interestDayView{}}
	var days []interestRow
	err := s.db.NewRaw(`
		SELECT d.venue, d.day, d.long_notional, d.short_notional, d.positions, d.taken_at
		FROM open_interest_day AS d
		WHERE d.app_id = ? AND d.day >= ? AND d.day < ?
		ORDER BY d.day, d.venue`, appID, from, to).Scan(ctx, &days)
	if err != nil {
		return out, err
	}
	for _, r := range days {
		date := r.Day.Format(time.DateOnly)
		if n := len(out.Days); n == 0 || out.Days[n-1].Date != date {
			out.Days = append(out.Days, interestDayView{Date: date, Venues: []interestVenueView{}, interestFigures: zeroInterest()})
		}
		d := &out.Days[len(out.Days)-1]
		d.Venues = append(d.Venues, interestVenueView{Venue: r.Venue, TakenAt: r.TakenAt, interestFigures: r.figures()})
		d.interestFigures = d.add(r.figures())
	}
	var lastDays []interestRow
	err = s.db.NewRaw(`
		SELECT d.venue, max(d.day) AS day
		FROM open_interest_day AS d
		WHERE d.app_id = ?
		GROUP BY d.venue
		ORDER BY d.venue`, appID).Scan(ctx, &lastDays)
	if err != nil {
		return out, err
	}
	for _, last := range lastDays {
		var r interestRow
		err := s.db.NewRaw(`
			SELECT d.venue, d.day, d.long_notional, d.short_notional, d.positions, d.taken_at
			FROM open_interest_day AS d
			WHERE d.app_id = ? AND d.venue = ? AND d.day = ?`, appID, last.Venue, last.Day).Scan(ctx, &r)
		if err != nil {
			return out, err
		}
		out.Venues = append(out.Venues, interestVenueView{Venue: r.Venue, TakenAt: r.TakenAt, interestFigures: r.figures()})
		out.Now = out.Now.add(r.figures())
		if out.AsOf == nil || r.TakenAt.After(*out.AsOf) {
			at := r.TakenAt
			out.AsOf = &at
		}
		var markets []interestRow
		err = s.db.NewRaw(`
			SELECT m.venue, m.symbol, m.day, m.long_notional, m.short_notional, m.positions, m.taken_at
			FROM open_interest_market AS m
			WHERE m.app_id = ? AND m.venue = ? AND m.day = ? AND m.positions > 0`, appID, r.Venue, r.Day).Scan(ctx, &markets)
		if err != nil {
			return out, err
		}
		for _, m := range markets {
			out.Markets = append(out.Markets, interestMarketView{Venue: m.Venue, Symbol: m.Symbol, interestFigures: m.figures()})
		}
	}
	slices.SortFunc(out.Markets, func(a, b interestMarketView) int {
		return cmp.Or(b.Long.Add(b.Short).Cmp(a.Long.Add(a.Short)), cmp.Compare(a.Venue, b.Venue), cmp.Compare(a.Symbol, b.Symbol))
	})
	out.Markets = out.Markets[:min(len(out.Markets), topMarkets)]
	return out, nil
}

// liquidationRow is one recorded liquidation fill.
type liquidationRow struct {
	VenueAccountID uuid.UUID    `bun:"venue_account_id"`
	CustomerID     uuid.UUID    `bun:"customer_id"`
	Venue          string       `bun:"venue"`
	Symbol         string       `bun:"symbol"`
	Side           string       `bun:"side"`
	Size           string       `bun:"size"`
	Notional       model.Amount `bun:"notional"`
	LiquidatedAt   time.Time    `bun:"liquidated_at"`
}

// liquidation is one liquidation: the fills a venue made at one moment to close one account's position in one market.
type liquidation struct {
	account  uuid.UUID
	customer uuid.UUID
	venue    string
	symbol   string
	side     string
	at       time.Time
	size     decimal.Decimal
	notional model.Amount
}

// add counts one liquidation in the figures.
func (f *liquidationFigures) add(l liquidation) {
	f.Count++
	if l.side == "short" {
		f.Short = f.Short.Add(l.notional)
		return
	}
	f.Long = f.Long.Add(l.notional)
}

// newLiquidationFigures returns figures with no liquidations.
func newLiquidationFigures() liquidationFigures {
	return liquidationFigures{Long: model.NewAmount(0), Short: model.NewAmount(0)}
}

// Liquidations returns the business's liquidations from from up to to in total, per venue, per market, per UTC day, and the latest ones.
func (s *Statements) Liquidations(ctx context.Context, appID int, from, to time.Time) (liquidationsReply, error) {
	out := liquidationsReply{From: from, To: to, Total: newLiquidationFigures(), Venues: []liquidationVenueView{}, Markets: []liquidationMarketView{}, Days: []liquidationDayView{}, Recent: []liquidationView{}}
	var rows []liquidationRow
	err := s.db.NewRaw(`
		SELECT l.venue_account_id, l.customer_id, l.venue, l.symbol, l.side, l.size, l.notional, l.liquidated_at
		FROM venue_liquidation AS l
		WHERE l.app_id = ? AND l.liquidated_at >= ? AND l.liquidated_at < ?
		ORDER BY l.liquidated_at`, appID, from, to).Scan(ctx, &rows)
	if err != nil {
		return out, err
	}
	events, err := foldLiquidations(rows)
	if err != nil {
		return out, err
	}
	venues := map[string]*liquidationVenueView{}
	markets := map[[2]string]*liquidationMarketView{}
	for _, l := range events {
		out.Total.add(l)
		if venues[l.venue] == nil {
			venues[l.venue] = &liquidationVenueView{Venue: l.venue, liquidationFigures: newLiquidationFigures()}
		}
		venues[l.venue].add(l)
		key := [2]string{l.venue, l.symbol}
		if markets[key] == nil {
			markets[key] = &liquidationMarketView{Venue: l.venue, Symbol: l.symbol, liquidationFigures: newLiquidationFigures()}
		}
		markets[key].add(l)
		date := l.at.UTC().Format(time.DateOnly)
		if n := len(out.Days); n == 0 || out.Days[n-1].Date != date {
			out.Days = append(out.Days, liquidationDayView{Date: date, liquidationFigures: newLiquidationFigures()})
		}
		out.Days[len(out.Days)-1].add(l)
	}
	for _, v := range venues {
		out.Venues = append(out.Venues, *v)
	}
	slices.SortFunc(out.Venues, func(a, b liquidationVenueView) int { return cmp.Compare(a.Venue, b.Venue) })
	for _, m := range markets {
		out.Markets = append(out.Markets, *m)
	}
	slices.SortFunc(out.Markets, func(a, b liquidationMarketView) int {
		return cmp.Or(b.Long.Add(b.Short).Cmp(a.Long.Add(a.Short)), cmp.Compare(a.Venue, b.Venue), cmp.Compare(a.Symbol, b.Symbol))
	})
	out.Markets = out.Markets[:min(len(out.Markets), topMarkets)]
	for i := len(events) - 1; i >= 0 && len(out.Recent) < recentLiqs; i-- {
		out.Recent = append(out.Recent, events[i].view())
	}
	return out, nil
}

// foldLiquidations merges the fills of each liquidation, in time order, into one liquidation each.
func foldLiquidations(rows []liquidationRow) ([]liquidation, error) {
	type key struct {
		account uuid.UUID
		symbol  string
		at      time.Time
	}
	byKey := map[key]int{}
	var out []liquidation
	for _, r := range rows {
		size, err := decimal.NewFromString(r.Size)
		if err != nil {
			return nil, err
		}
		k := key{r.VenueAccountID, r.Symbol, r.LiquidatedAt.UTC()}
		i, ok := byKey[k]
		if !ok {
			byKey[k] = len(out)
			out = append(out, liquidation{account: r.VenueAccountID, customer: r.CustomerID, venue: r.Venue, symbol: r.Symbol, side: r.Side, at: r.LiquidatedAt, size: size, notional: r.Notional})
			continue
		}
		out[i].size = out[i].size.Add(size)
		out[i].notional = out[i].notional.Add(r.Notional)
	}
	return out, nil
}

// view returns the liquidation as a reply row, its price the notional over the size.
func (l liquidation) view() liquidationView {
	price := decimal.Zero
	if l.size.IsPositive() {
		price = decimal.NewFromBigInt(l.notional.BigInt(), -usdcDecimals).DivRound(l.size, usdcDecimals)
	}
	return liquidationView{
		CustomerID: l.customer, Venue: l.venue, Symbol: l.symbol, Side: l.side, Size: l.size.String(),
		Price: price.String(), Notional: l.notional, LiquidatedAt: l.at.UTC(),
	}
}

// signup is one customer and when they signed up.
type signup struct {
	ID        uuid.UUID `bun:"id"`
	CreatedAt time.Time `bun:"created_at"`
}

// traded is one recorded trade of a customer: when and the USDC it traded, in base units.
type traded struct {
	CustomerID uuid.UUID    `bun:"customer_id"`
	At         time.Time    `bun:"at"`
	Volume     model.Amount `bun:"volume"`
}

// periodStart returns the start of the UTC week, from Monday, or month that holds t.
func periodStart(t time.Time, period string) time.Time {
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	if period == periodMonth {
		return day.AddDate(0, 0, 1-day.Day())
	}
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

// nextPeriod returns the start of the period after the one starting at start.
func nextPeriod(start time.Time, period string) time.Time {
	if period == periodMonth {
		return start.AddDate(0, 1, 0)
	}
	return start.AddDate(0, 0, 7)
}

// Cohorts groups customers by signup week or month and counts who of each traded in every later period, from venue_fill and solana_trade.
func (s *Statements) Cohorts(ctx context.Context, appID int, from, to time.Time, period string) (cohortsReply, error) {
	start := periodStart(from, period)
	out := cohortsReply{From: start, To: to, Period: period, Cohorts: []cohortView{}}
	var signups []signup
	err := s.db.NewRaw(`
		SELECT c.id, c.created_at
		FROM customer AS c
		WHERE c.app_id = ? AND c.created_at >= ? AND c.created_at < ?`, appID, start, to).Scan(ctx, &signups)
	if err != nil {
		return out, err
	}
	var fills []traded
	err = s.db.NewRaw(`
		SELECT f.customer_id, f.filled_at AS at, f.notional AS volume
		FROM venue_fill AS f
		WHERE f.app_id = ? AND f.filled_at >= ? AND f.filled_at < ?`, appID, start, to).Scan(ctx, &fills)
	if err != nil {
		return out, err
	}
	var swaps []traded
	err = s.db.NewRaw(`
		SELECT st.customer_id, st.created_at AS at, abs(st.usdc_change) AS volume
		FROM solana_trade AS st
		WHERE st.app_id = ? AND st.created_at >= ? AND st.created_at < ?`, appID, start, to).Scan(ctx, &swaps)
	if err != nil {
		return out, err
	}
	var starts []time.Time
	for p := start; p.Before(to); p = nextPeriod(p, period) {
		starts = append(starts, p)
	}
	index := func(t time.Time) int {
		at := periodStart(t.UTC(), period)
		return slices.IndexFunc(starts, func(p time.Time) bool { return p.Equal(at) })
	}
	cohortOf := map[uuid.UUID]int{}
	for i, p := range starts {
		out.Cohorts = append(out.Cohorts, cohortView{Start: p.Format(time.DateOnly), Volume: model.NewAmount(0), Active: make([]int, len(starts)-i)})
	}
	for _, c := range signups {
		i := index(c.CreatedAt)
		cohortOf[c.ID] = i
		out.Cohorts[i].Customers++
	}
	type active struct {
		customer uuid.UUID
		period   int
	}
	traders, seen := map[uuid.UUID]bool{}, map[active]bool{}
	for _, t := range append(fills, swaps...) {
		i, ok := cohortOf[t.CustomerID]
		if !ok {
			continue
		}
		c := &out.Cohorts[i]
		c.Volume = c.Volume.Add(t.Volume)
		if !traders[t.CustomerID] {
			traders[t.CustomerID] = true
			c.Traders++
		}
		k := index(t.At) - i
		if k < 0 || seen[active{t.CustomerID, k}] {
			continue
		}
		seen[active{t.CustomerID, k}] = true
		c.Active[k]++
	}
	return out, nil
}
