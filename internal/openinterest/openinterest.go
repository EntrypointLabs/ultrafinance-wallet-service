// Package openinterest is the open interest worker: it reads every customer venue account's open perp positions and
// writes, per business, venue and UTC day, the total and per-market figures. Each business and venue is read at most once
// per interval under an advisory lock and only written when every account was read, so a failing venue keeps the last
// good reading; writing the same reading again changes nothing.
package openinterest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
)

// These are the venues read, and the decimals of the USDC notional is written in.
const (
	VenueHyperliquid = "hyperliquid"
	VenuePhoenix     = "phoenix"
	usdcDecimals     = 6
)

// Position is one open perp position: its market, whether it is long, and its notional in USDC base units.
type Position struct {
	Symbol   string
	Long     bool
	Notional model.Amount
}

// Reader reads the open perp positions of one account on one venue.
type Reader interface {
	Positions(ctx context.Context, account string) ([]Position, error)
}

// AccountStates reads an account's state on Hyperliquid; the wallet's Hyperliquid client is one.
type AccountStates interface {
	Balances(ctx context.Context, account string) (venue.AccountState, error)
}

// Hyperliquid reads positions from Hyperliquid's account state, valuing each at its mark price.
type Hyperliquid struct {
	States AccountStates
}

// Positions returns the account's open Hyperliquid positions.
func (h Hyperliquid) Positions(ctx context.Context, account string) ([]Position, error) {
	st, err := h.States.Balances(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]Position, 0, len(st.Positions))
	for _, p := range st.Positions {
		if p.MarkPrice == "" {
			continue
		}
		notional, err := model.NotionalDown(p.Size, p.MarkPrice, usdcDecimals)
		if err != nil {
			return nil, fmt.Errorf("openinterest: hyperliquid %s: %w", p.Symbol, err)
		}
		out = append(out, Position{Symbol: p.Symbol, Long: p.Side == venue.Buy, Notional: notional})
	}
	return out, nil
}

// PhoenixPositions reads a Phoenix trader's positions; settlement.PhoenixAPI is one.
type PhoenixPositions interface {
	Positions(ctx context.Context, account string) ([]settlement.PhoenixPosition, error)
}

// Phoenix reads positions from Phoenix's trader state, valued as Phoenix values them.
type Phoenix struct {
	Venue PhoenixPositions
}

// Positions returns the trader's open Phoenix positions over all its subaccounts.
func (p Phoenix) Positions(ctx context.Context, account string) ([]Position, error) {
	held, err := p.Venue.Positions(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]Position, 0, len(held))
	for _, h := range held {
		if h.Value.IsZero() {
			continue
		}
		notional, err := model.ParseUnitsDown(h.Value.Abs().String(), usdcDecimals)
		if err != nil {
			return nil, fmt.Errorf("openinterest: phoenix %s: %w", h.Symbol, err)
		}
		out = append(out, Position{Symbol: h.Symbol, Long: h.Value.IsPositive(), Notional: notional})
	}
	return out, nil
}

// figures are open positions added up: long and short notional and how many positions.
type figures struct {
	Long      model.Amount `bun:"long_notional"`
	Short     model.Amount `bun:"short_notional"`
	Positions int          `bun:"positions"`
}

// add counts one position.
func (f *figures) add(p Position) {
	f.Positions++
	if p.Long {
		f.Long = f.Long.Add(p.Notional)
		return
	}
	f.Short = f.Short.Add(p.Notional)
}

// newFigures returns figures with nothing open.
func newFigures() figures {
	return figures{Long: model.NewAmount(0), Short: model.NewAmount(0)}
}

// dayRow is one business's open interest on one venue for one UTC day.
type dayRow struct {
	bun.BaseModel `bun:"table:open_interest_day,alias:open_interest_day"`

	AppID int       `bun:"app_id,pk"`
	Venue string    `bun:"venue,pk"`
	Day   time.Time `bun:"day,pk,type:date"`
	figures
	TakenAt time.Time `bun:"taken_at"`
}

// marketRow is one market of a dayRow.
type marketRow struct {
	bun.BaseModel `bun:"table:open_interest_market,alias:open_interest_market"`

	AppID  int       `bun:"app_id,pk"`
	Venue  string    `bun:"venue,pk"`
	Symbol string    `bun:"symbol,pk"`
	Day    time.Time `bun:"day,pk,type:date"`
	figures
	TakenAt time.Time `bun:"taken_at"`
}

// Worker writes each business's open interest per venue at most once per interval.
type Worker struct {
	db      *bun.DB
	readers map[string]Reader
	every   time.Duration
	log     *zap.Logger
	now     func() time.Time
}

// New returns a worker that reads each venue through its reader and writes through db, a uf_app connection, at most once per every.
func New(db *bun.DB, readers map[string]Reader, every time.Duration, log *zap.Logger) *Worker {
	if log == nil {
		log = zap.NewNop()
	}
	return &Worker{db: db, readers: readers, every: every, log: log, now: func() time.Time { return time.Now().UTC() }}
}

// WithClock makes the worker read the time from now.
func (w *Worker) WithClock(now func() time.Time) *Worker {
	w.now = now
	return w
}

// RunOnce reads every business and venue due a reading and returns how many it wrote.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	written := 0
	for _, name := range slices.Sorted(maps.Keys(w.readers)) {
		var accounts []model.VenueAccount
		q := w.db.NewSelect().Model(&accounts).Where("venue = ?", name)
		if name == VenueHyperliquid {
			q = q.Where("activated_at is not null")
		}
		if err := q.Order("app_id", "id").Scan(ctx); err != nil {
			return written, fmt.Errorf("openinterest: list %s accounts: %w", name, err)
		}
		byApp := map[int][]model.VenueAccount{}
		for _, va := range accounts {
			byApp[va.AppID] = append(byApp[va.AppID], va)
		}
		for _, appID := range slices.Sorted(maps.Keys(byApp)) {
			_, err := lock.TryAdvisory(ctx, w.db, "openinterest:"+name+":"+strconv.Itoa(appID), func(ctx context.Context) error {
				wrote, err := w.snapshot(ctx, appID, name, byApp[appID])
				if wrote {
					written++
				}
				return err
			})
			if err != nil {
				w.log.Warn("openinterest: not read", zap.Int("app_id", appID), zap.String("venue", name), zap.Error(err))
			}
		}
	}
	return written, nil
}

// snapshot reads one business's accounts on one venue and writes the day's figures, unless they were read less than an interval ago.
func (w *Worker) snapshot(ctx context.Context, appID int, name string, accounts []model.VenueAccount) (bool, error) {
	now := w.now()
	day := now.Truncate(24 * time.Hour)
	var last []time.Time
	err := w.db.NewSelect().Table("open_interest_day").Column("taken_at").
		Where("app_id = ?", appID).Where("venue = ?", name).Where("day = ?", day).Scan(ctx, &last)
	if err != nil {
		return false, fmt.Errorf("openinterest: read last reading: %w", err)
	}
	if len(last) > 0 && now.Sub(last[0]) < w.every {
		return false, nil
	}
	total := newFigures()
	markets := map[string]*figures{}
	for _, va := range accounts {
		positions, err := w.readers[name].Positions(ctx, va.AccountAddress)
		if err != nil {
			return false, fmt.Errorf("openinterest: read %s: %w", va.ID, err)
		}
		for _, p := range positions {
			total.add(p)
			if markets[p.Symbol] == nil {
				f := newFigures()
				markets[p.Symbol] = &f
			}
			markets[p.Symbol].add(p)
		}
	}
	return true, w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row := dayRow{AppID: appID, Venue: name, Day: day, figures: total, TakenAt: now}
		_, err := tx.NewInsert().Model(&row).On("conflict (app_id, venue, day) do update").
			Set("long_notional = excluded.long_notional").Set("short_notional = excluded.short_notional").
			Set("positions = excluded.positions").Set("taken_at = excluded.taken_at").Exec(ctx)
		if err != nil {
			return fmt.Errorf("openinterest: write day: %w", err)
		}
		_, err = tx.NewUpdate().Model((*marketRow)(nil)).
			Set("long_notional = 0").Set("short_notional = 0").Set("positions = 0").Set("taken_at = ?", now).
			Where("app_id = ?", appID).Where("venue = ?", name).Where("day = ?", day).Exec(ctx)
		if err != nil {
			return fmt.Errorf("openinterest: clear markets: %w", err)
		}
		for _, symbol := range slices.Sorted(maps.Keys(markets)) {
			m := marketRow{AppID: appID, Venue: name, Symbol: symbol, Day: day, figures: *markets[symbol], TakenAt: now}
			_, err := tx.NewInsert().Model(&m).On("conflict (app_id, venue, symbol, day) do update").
				Set("long_notional = excluded.long_notional").Set("short_notional = excluded.short_notional").
				Set("positions = excluded.positions").Set("taken_at = excluded.taken_at").Exec(ctx)
			if err != nil {
				return fmt.Errorf("openinterest: write market %s: %w", symbol, err)
			}
		}
		return nil
	})
}
