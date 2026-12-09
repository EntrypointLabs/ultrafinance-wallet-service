// Package settlement is the settlement worker: each pass settles every funded Hyperliquid account (and Phoenix and
// Solana wallet accounts when their readers are set) under its own lock, reading each stream from its cursor and
// posting realised pnl and fees keyed by the venue's ids. The cursor only moves past posted events; a refused post
// stalls its stream with one alert.
package settlement

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// These are the streams a cursor is kept for, the venue the worker reads, the actor it posts as, and how many back-to-back closed periods an event is moved past.
const (
	StreamFills         = "fills"
	StreamFunding       = "funding"
	StreamLedgerUpdates = "ledger_updates"
	venueHyperliquid    = "hyperliquid"
	venuePhoenix        = "phoenix"
	venueJupiter        = "jupiter"
	venueWorld          = "world"
	venueJupiterPM      = "jupiter_pm"
	sideBuy             = "buy"
	sideSell            = "sell"
	actorID             = "settlement-worker"
	unitUSDC            = "USDC"
	maxPeriodHops       = 100
	sideLong            = "long"
	sideShort           = "short"
)

var ErrNoBuilder = errors.New("settlement: no builder wallet")

// Venue reads one account's realised history; *hyperliquid.Client is one.
type Venue interface {
	Fills(ctx context.Context, account string, start, end time.Time) ([]hyperliquid.Fill, error)
	FundingPayments(ctx context.Context, account string, start, end time.Time) ([]hyperliquid.Funding, error)
	LedgerUpdates(ctx context.Context, account string, start, end time.Time) ([]hyperliquid.LedgerUpdate, error)
}

// Alerter tells staff about a settlement stream the ledger stopped.
type Alerter interface {
	SettlementStalled(ctx context.Context, s Stall) error
}

// Stall is a settlement stream stopped at an event the ledger refused to post.
type Stall struct {
	AppID          int
	VenueAccountID uuid.UUID
	CustomerID     uuid.UUID
	Stream         string
	Ref            string
	Cause          string
}

// Worker posts realised trading results for every funded venue account.
type Worker struct {
	db            *bun.DB
	venue         Venue
	chain         string
	log           *zap.Logger
	alerts        Alerter
	phoenix       PhoenixVenue
	solana        SolanaHistory
	solanaChain   string
	worldPrograms []string
	pmPrograms    []string
	predictions   PredictionVenue
}

// book is one venue the worker settles: the chain its USDC is on, the streams it reads, and whether only activated accounts count.
type book struct {
	venue     string
	chain     string
	streams   []string
	activated bool
}

// account is one venue account being settled, with the asset and the two ledger accounts its results move between.
type account struct {
	va      model.VenueAccount
	asset   model.Asset
	holding model.LedgerAccount
	balance model.LedgerAccount
}

// event is one venue record turned into what to post: a signed pnl, the venue's fee and the business's builder fee,
// in base units, a Solana swap, or a Phoenix collateral move.
type event struct {
	at         int64
	ref        string
	pnl        model.Amount
	fee        model.Amount
	builder    model.Amount
	swap       *swap
	collateral *collateral
	fill       *fillTrade
}

// fillTrade is what a fill traded: market, size, price, notional in USDC base units, when known its side, order id, fee in decimal USDC and the position before it, and the side a liquidation closed.
type fillTrade struct {
	symbol        string
	size          string
	price         string
	notional      model.Amount
	side          string
	orderID       string
	fee           string
	startPosition *string
	liquidated    string
}

// venueFill is one settled fill's trade, written once with its posts.
type venueFill struct {
	bun.BaseModel `bun:"table:venue_fill,alias:venue_fill"`

	AppID          int          `bun:"app_id,pk"`
	ExternalRef    string       `bun:"external_ref,pk"`
	VenueAccountID uuid.UUID    `bun:"venue_account_id"`
	CustomerID     uuid.UUID    `bun:"customer_id"`
	Venue          string       `bun:"venue"`
	Symbol         string       `bun:"symbol"`
	Size           string       `bun:"size"`
	Price          string       `bun:"price"`
	Notional       model.Amount `bun:"notional"`
	Side           *string      `bun:"side"`
	OrderID        *string      `bun:"order_id"`
	Fee            *string      `bun:"fee"`
	StartPosition  *string      `bun:"start_position"`
	FilledAt       time.Time    `bun:"filled_at"`
}

// venueLiquidation is one fill a venue made to close a customer's position by force, written once with the fill.
type venueLiquidation struct {
	bun.BaseModel `bun:"table:venue_liquidation,alias:venue_liquidation"`

	AppID          int          `bun:"app_id,pk"`
	ExternalRef    string       `bun:"external_ref,pk"`
	VenueAccountID uuid.UUID    `bun:"venue_account_id"`
	CustomerID     uuid.UUID    `bun:"customer_id"`
	Venue          string       `bun:"venue"`
	Symbol         string       `bun:"symbol"`
	Side           string       `bun:"side"`
	Size           string       `bun:"size"`
	Price          string       `bun:"price"`
	Notional       model.Amount `bun:"notional"`
	LiquidatedAt   time.Time    `bun:"liquidated_at"`
}

// newFillTrade reads a fill's market, unsigned size and price and works out its notional in base units rounded down, or nil when the venue gave none of them.
func newFillTrade(symbol, size, price string, decimals int16) (*fillTrade, error) {
	if symbol == "" || size == "" || price == "" {
		return nil, nil
	}
	size = strings.TrimPrefix(size, "-")
	notional, err := model.NotionalDown(size, price, decimals)
	if err != nil {
		return nil, fmt.Errorf("settlement: fill: %w", err)
	}
	return &fillTrade{symbol: symbol, size: size, price: price, notional: notional}, nil
}

// liquidationSide names the side of the position a liquidation closed from the position before it: "short" when it was negative, else "long".
func liquidationSide(before string) string {
	if strings.HasPrefix(before, "-") {
		return sideShort
	}
	return sideLong
}

// transferDelta is the part of a non-funding ledger update that says who paid what fee.
type transferDelta struct {
	Type string `json:"type"`
	User string `json:"user"`
	Fee  string `json:"fee"`
}

// New returns a worker that writes through db, a uf_app connection, and reads USDC on the HyperCore chain.
func New(db *bun.DB, venue Venue, hyperCoreChain string, log *zap.Logger) *Worker {
	if log == nil {
		log = zap.NewNop()
	}
	return &Worker{db: db, venue: venue, chain: hyperCoreChain, log: log}
}

// WithAlerter makes the worker tell staff, through a, about each stream the ledger stops.
func (w *Worker) WithAlerter(a Alerter) *Worker {
	w.alerts = a
	return w
}

// RunOnce settles every funded account another replica is not already settling and returns how many events it posted.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	posted := 0
	for _, b := range w.books() {
		n, err := w.runBook(ctx, b)
		posted += n
		if err != nil {
			return posted, err
		}
	}
	return posted, nil
}

// books lists the venues this worker settles: Hyperliquid always, Phoenix, the Solana wallet and Jupiter prediction markets when their readers are set.
func (w *Worker) books() []book {
	out := []book{{venue: venueHyperliquid, chain: w.chain, streams: []string{StreamFills, StreamFunding, StreamLedgerUpdates}, activated: true}}
	if w.phoenix != nil {
		out = append(out, book{venue: venuePhoenix, chain: w.solanaChain, streams: []string{StreamPhoenixTrades, StreamPhoenixCollateral, StreamPhoenixFunding}})
	}
	if w.solana != nil {
		out = append(out, book{venue: venueJupiter, chain: w.solanaChain, streams: []string{StreamSolanaSwaps}})
	}
	if w.predictions != nil && w.solanaChain != "" {
		out = append(out, book{venue: venueJupiterPM, chain: w.solanaChain, streams: []string{StreamJupiterPM}})
	}
	return out
}

// runBook settles every account of one venue, each under its own advisory lock, and returns how many events it posted.
func (w *Worker) runBook(ctx context.Context, b book) (int, error) {
	asset, err := store.USDC(ctx, w.db, b.chain)
	if err != nil {
		return 0, fmt.Errorf("settlement: read %s USDC: %w", b.chain, err)
	}
	var accounts []model.VenueAccount
	q := w.db.NewSelect().Model(&accounts).Where("venue = ?", b.venue)
	if b.activated {
		q = q.Where("activated_at is not null")
	}
	if err := q.Order("app_id", "id").Scan(ctx); err != nil {
		return 0, fmt.Errorf("settlement: list venue accounts: %w", err)
	}
	posted := 0
	for _, va := range accounts {
		_, err := lock.TryAdvisory(ctx, w.db, "settlement:"+va.ID.String(), func(ctx context.Context) error {
			n, err := w.settle(ctx, va, asset, b.streams)
			posted += n
			return err
		})
		if err != nil {
			w.log.Warn("settlement: account not fully settled", zap.Stringer("venue_account_id", va.ID), zap.Error(err))
		}
	}
	return posted, nil
}

// settle posts each stream of one account from its cursor, so one stopped stream does not hold up the others, and returns how many events it posted.
func (w *Worker) settle(ctx context.Context, va model.VenueAccount, asset model.Asset, streams []string) (int, error) {
	acc, err := w.accounts(ctx, va, asset)
	if err != nil {
		return 0, err
	}
	posted := 0
	var errs []error
	for _, stream := range streams {
		n, err := w.settleStream(ctx, acc, stream)
		posted += n
		if err != nil {
			errs = append(errs, fmt.Errorf("settlement: %s: %w", stream, err))
		}
	}
	return posted, errors.Join(errs...)
}

// accounts finds or opens the customer's venue holding and balance accounts.
func (w *Worker) accounts(ctx context.Context, va model.VenueAccount, asset model.Asset) (account, error) {
	holding, err := ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountVenueHolding, Unit: unitUSDC, AssetID: &asset.ID, AppID: &va.AppID, VenueAccountID: &va.ID,
	})
	if err != nil {
		return account{}, err
	}
	balance, err := ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountCustomerBalance, Unit: unitUSDC, AppID: &va.AppID, CustomerID: &va.CustomerID,
	})
	return account{va: va, asset: asset, holding: holding, balance: balance}, err
}

// settleStream reads one stream since its cursor, posts each event in time order, and moves the cursor to the last one posted.
func (w *Worker) settleStream(ctx context.Context, acc account, stream string) (int, error) {
	since, err := w.cursor(ctx, acc.va, stream)
	if err != nil {
		return 0, err
	}
	events, err := w.read(ctx, acc, stream, time.UnixMilli(since))
	if err != nil {
		return 0, err
	}
	slices.SortStableFunc(events, func(a, b event) int { return cmp.Compare(a.at, b.at) })
	posted, reached := 0, since
	var postErr error
	var refused event
	for _, e := range events {
		if postErr = w.post(ctx, acc, e); postErr != nil {
			refused = e
			break
		}
		posted++
		reached = max(reached, e.at)
	}
	if reached > since {
		if err := w.saveCursor(ctx, acc.va, stream, reached); err != nil {
			return posted, err
		}
	}
	switch {
	case postErr == nil:
		return posted, w.clearStall(ctx, acc.va, stream)
	case ledger.Refused(postErr) || errors.Is(postErr, ErrNoBuilder) || errors.Is(postErr, ErrUnreadableSwap):
		return posted, errors.Join(postErr, w.stall(ctx, acc.va, stream, since, externalRef(refused, acc), postErr))
	}
	return posted, postErr
}

// stall marks a stream stopped at ref and alerts staff the first time that event stops it.
func (w *Worker) stall(ctx context.Context, va model.VenueAccount, stream string, since int64, ref string, cause error) error {
	now, why := time.Now().UTC(), cause.Error()
	c := model.VenueSettlementCursor{
		AppID: va.AppID, VenueAccountID: va.ID, Stream: stream, SyncedToMS: since,
		StalledRef: &ref, StalledError: &why, StalledAt: &now,
	}
	res, err := w.db.NewInsert().Model(&c).
		On("conflict (app_id, venue_account_id, stream) do update").
		Set("stalled_ref = excluded.stalled_ref").
		Set("stalled_error = excluded.stalled_error").
		Set("stalled_at = excluded.stalled_at").
		Set("updated_at = now()").
		Where("venue_settlement_cursor.stalled_ref is distinct from excluded.stalled_ref").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("settlement: mark stall: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 || w.alerts == nil {
		return err
	}
	s := Stall{AppID: va.AppID, VenueAccountID: va.ID, CustomerID: va.CustomerID, Stream: stream, Ref: ref, Cause: why}
	if err := w.alerts.SettlementStalled(ctx, s); err != nil {
		w.log.Error("settlement: stall alert not sent", zap.String("ref", ref), zap.Error(err))
	}
	return nil
}

// clearStall marks a stream running again once every event it read was posted.
func (w *Worker) clearStall(ctx context.Context, va model.VenueAccount, stream string) error {
	_, err := w.db.NewUpdate().Model((*model.VenueSettlementCursor)(nil)).
		Set("stalled_ref = null").Set("stalled_error = null").Set("stalled_at = null").Set("updated_at = now()").
		Where("app_id = ?", va.AppID).Where("venue_account_id = ?", va.ID).Where("stream = ?", stream).
		Where("stalled_ref is not null").Exec(ctx)
	if err != nil {
		return fmt.Errorf("settlement: clear stall: %w", err)
	}
	return nil
}

// Stalled lists up to limit streams the ledger has stopped, oldest stall first.
func Stalled(ctx context.Context, db bun.IDB, limit int) ([]model.VenueSettlementCursor, error) {
	var rows []model.VenueSettlementCursor
	err := db.NewSelect().Model(&rows).Where("stalled_ref is not null").
		Order("stalled_at", "app_id", "venue_account_id", "stream").Limit(int64(limit)).Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlement: list stalls: %w", err)
	}
	return rows, nil
}

// externalRef is the reference an event is posted under: the venue's id for it and the account address, lower
// cased on Hyperliquid and kept as it is on Solana, where base58 is case sensitive.
func externalRef(e event, acc account) string {
	if acc.va.Venue != venueHyperliquid {
		return e.ref + ":" + acc.va.AccountAddress
	}
	return e.ref + ":" + strings.ToLower(acc.va.AccountAddress)
}

// read fetches one stream from the venue and turns each record into an event.
func (w *Worker) read(ctx context.Context, acc account, stream string, since time.Time) ([]event, error) {
	address := acc.va.AccountAddress
	switch stream {
	case StreamFills:
		fills, err := w.venue.Fills(ctx, address, since, time.Time{})
		if err != nil {
			return nil, err
		}
		return convert(fills, func(f hyperliquid.Fill) (event, error) { return fillEvent(f, acc) })
	case StreamFunding:
		payments, err := w.venue.FundingPayments(ctx, address, since, time.Time{})
		if err != nil {
			return nil, err
		}
		return convert(payments, func(f hyperliquid.Funding) (event, error) {
			return pnlEvent(f.Time, f.ExternalRef(), f.Delta.Usdc, acc)
		})
	case StreamPhoenixTrades:
		trades, err := w.phoenix.Trades(ctx, address, since)
		if err != nil {
			return nil, err
		}
		return convert(trades, func(t PhoenixTrade) (event, error) { return phoenixEvent(t, acc) })
	case StreamPhoenixCollateral:
		moves, err := w.phoenix.Collateral(ctx, address, since)
		if err != nil {
			return nil, err
		}
		return convert(moves, func(m PhoenixCollateral) (event, error) { return collateralEvent(m, acc) })
	case StreamPhoenixFunding:
		payments, err := w.phoenix.Funding(ctx, address, since)
		if err != nil {
			return nil, err
		}
		return convert(payments, func(f PhoenixFunding) (event, error) { return fundingEvent(f, acc) })
	case StreamSolanaSwaps:
		return w.readSwaps(ctx, acc, since)
	case StreamJupiterPM:
		return w.readPredictions(ctx, acc, since)
	}
	updates, err := w.venue.LedgerUpdates(ctx, address, since, time.Time{})
	if err != nil {
		return nil, err
	}
	return convert(updates, func(u hyperliquid.LedgerUpdate) (event, error) { return updateEvent(u, acc) })
}

// convert turns every venue record into an event, stopping at the first one that cannot be read.
func convert[T any](rows []T, fn func(T) (event, error)) ([]event, error) {
	out := make([]event, 0, len(rows))
	for _, r := range rows {
		e, err := fn(r)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// pnlEvent is a record that only realises a signed pnl in decimal USDC, such as a funding payment, with no fee.
func pnlEvent(at int64, ref, amount string, acc account) (event, error) {
	pnl, err := model.ParseUnitsDown(amount, acc.asset.Decimals)
	zero := model.NewAmount(0)
	return event{at: at, ref: ref, pnl: pnl, fee: zero, builder: zero}, err
}

// fillEvent reads a fill's realised pnl and USDC fee, splits the builder fee out of the venue's, and folds a rebate into the pnl.
func fillEvent(f hyperliquid.Fill, acc account) (event, error) {
	pnl, err := model.ParseUnitsDown(f.ClosedPnl, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	fee, builder := model.NewAmount(0), model.NewAmount(0)
	if f.FeeToken == "" || f.FeeToken == unitUSDC {
		if fee, err = model.ParseUnitsDown(f.Fee, acc.asset.Decimals); err != nil {
			return event{}, err
		}
		if f.BuilderFee != "" {
			if builder, err = model.ParseUnitsDown(f.BuilderFee, acc.asset.Decimals); err != nil {
				return event{}, err
			}
			if builder.Sign() < 0 {
				return event{}, fmt.Errorf("settlement: fill %s has a negative builder fee", f.ExternalRef())
			}
			fee = fee.Sub(builder)
		}
	}
	pnl, fee = foldRebate(pnl, fee)
	traded, err := newFillTrade(f.Coin, f.Sz, f.Px, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	if traded != nil {
		traded.side = map[string]string{"B": sideBuy, "A": sideSell}[f.Side]
		traded.startPosition = ledger.Nullable(f.StartPosition)
		if f.Oid > 0 {
			traded.orderID = strconv.FormatInt(f.Oid, 10)
		}
		if f.FeeToken == "" || f.FeeToken == unitUSDC {
			traded.fee = f.Fee
		}
		if f.Liquidation != nil && strings.EqualFold(f.Liquidation.LiquidatedUser, acc.va.AccountAddress) {
			traded.liquidated = liquidationSide(f.StartPosition)
		}
	}
	return event{at: f.Time, ref: f.ExternalRef(), pnl: pnl, fee: fee, builder: builder, fill: traded}, nil
}

// foldRebate adds a negative fee, a maker rebate, to the pnl and leaves no fee.
func foldRebate(pnl, fee model.Amount) (model.Amount, model.Amount) {
	if fee.Sign() < 0 {
		return pnl.Sub(fee), model.NewAmount(0)
	}
	return pnl, fee
}

// updateEvent reads the fee an account paid on a transfer it sent; any other update posts nothing.
func updateEvent(u hyperliquid.LedgerUpdate, acc account) (event, error) {
	e := event{at: u.Time, ref: u.ExternalRef(), pnl: model.NewAmount(0), fee: model.NewAmount(0), builder: model.NewAmount(0)}
	var d transferDelta
	if err := json.Unmarshal(u.Delta, &d); err != nil {
		return event{}, fmt.Errorf("settlement: ledger update %s: %w", u.Hash, err)
	}
	if d.Fee == "" || (d.User != "" && !strings.EqualFold(d.User, acc.va.AccountAddress)) {
		return e, nil
	}
	fee, err := model.ParseUnitsDown(d.Fee, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	if fee.Sign() > 0 {
		e.fee = fee
	}
	return e, nil
}

// post writes an event's trade_settlement, venue_fee and business_fee together, each once, at the date effectiveAt gives it.
func (w *Worker) post(ctx context.Context, acc account, e event) error {
	if e.swap != nil {
		return w.postSwap(ctx, acc, e)
	}
	if e.collateral != nil {
		return w.postCollateral(ctx, acc, e)
	}
	if e.pnl.Sign() == 0 && e.fee.Sign() <= 0 && e.builder.Sign() <= 0 {
		return w.recordFill(ctx, w.db, acc, acc.va, e)
	}
	var business []ledger.Entry
	if e.builder.Sign() > 0 {
		revenue, holding, err := w.builderAccounts(ctx, acc)
		if err != nil {
			return err
		}
		business = []ledger.Entry{
			{AccountID: acc.balance.ID, Direction: ledger.Debit, Amount: e.builder},
			{AccountID: revenue.ID, Direction: ledger.Credit, Amount: e.builder},
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: e.builder},
			{AccountID: acc.holding.ID, Direction: ledger.Credit, Amount: e.builder},
		}
	}
	return w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := w.recordFill(ctx, tx, acc, acc.va, e); err != nil {
			return err
		}
		if len(business) > 0 {
			if err := w.postEntries(ctx, tx, acc, ledger.KindBusinessFee, e, business); err != nil {
				return err
			}
		}
		if e.pnl.Sign() != 0 {
			debit, credit, amount := acc.holding, acc.balance, e.pnl
			if e.pnl.Sign() < 0 {
				debit, credit, amount = acc.balance, acc.holding, e.pnl.Neg()
			}
			if err := w.postOne(ctx, tx, acc, ledger.KindTradeSettlement, e, debit, credit, amount); err != nil {
				return err
			}
		}
		if e.fee.Sign() > 0 {
			return w.postOne(ctx, tx, acc, ledger.KindVenueFee, e, acc.balance, acc.holding, e.fee)
		}
		return nil
	})
}

// recordFill writes what a fill event traded on the venue account va, and the liquidation when the venue closed the position by force, once per fill however often it is settled; other events write nothing.
func (w *Worker) recordFill(ctx context.Context, db bun.IDB, acc account, va model.VenueAccount, e event) error {
	if e.fill == nil {
		return nil
	}
	row := venueFill{
		AppID: va.AppID, ExternalRef: externalRef(e, acc), VenueAccountID: va.ID, CustomerID: va.CustomerID,
		Venue: va.Venue, Symbol: e.fill.symbol, Size: e.fill.size, Price: e.fill.price, Notional: e.fill.notional,
		Side: ledger.Nullable(e.fill.side), OrderID: ledger.Nullable(e.fill.orderID), Fee: ledger.Nullable(e.fill.fee), StartPosition: e.fill.startPosition, FilledAt: time.UnixMilli(e.at).UTC(),
	}
	if _, err := db.NewInsert().Model(&row).On("conflict (app_id, external_ref) do nothing").Exec(ctx); err != nil {
		return fmt.Errorf("settlement: record fill: %w", err)
	}
	if e.fill.liquidated == "" {
		return nil
	}
	liq := venueLiquidation{
		AppID: row.AppID, ExternalRef: row.ExternalRef, VenueAccountID: row.VenueAccountID, CustomerID: row.CustomerID,
		Venue: row.Venue, Symbol: row.Symbol, Side: e.fill.liquidated, Size: row.Size, Price: row.Price, Notional: row.Notional,
		LiquidatedAt: row.FilledAt,
	}
	if _, err := db.NewInsert().Model(&liq).On("conflict (app_id, external_ref) do nothing").Exec(ctx); err != nil {
		return fmt.Errorf("settlement: record liquidation: %w", err)
	}
	return nil
}

// postOne posts one kind for an event, keyed by the venue's id for it and the account address; an event dated
// in a period that is no longer open is posted at the start of the next open one, with its venue time kept in
// the external reference.
func (w *Worker) postOne(ctx context.Context, tx bun.IDB, acc account, kind string, e event, debit, credit model.LedgerAccount, amount model.Amount) error {
	return w.postEntries(ctx, tx, acc, kind, e, []ledger.Entry{
		{AccountID: debit.ID, Direction: ledger.Debit, Amount: amount},
		{AccountID: credit.ID, Direction: ledger.Credit, Amount: amount},
	})
}

// postEntries posts one kind for an event with the given entries, keyed and dated as postOne describes.
func (w *Worker) postEntries(ctx context.Context, tx bun.IDB, acc account, kind string, e event, entries []ledger.Entry) error {
	ref := externalRef(e, acc)
	key := ledger.Key(kind, ref)
	venueAt := time.UnixMilli(e.at).UTC()
	at, err := effectiveAt(ctx, tx, key, venueAt)
	if err != nil {
		return err
	}
	posted := ref
	if !at.Equal(venueAt) {
		posted = ref + "@" + strconv.FormatInt(e.at, 10)
	}
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: kind, AppID: &acc.va.AppID, CustomerID: &acc.va.CustomerID, IdempotencyKey: key,
		ActorType: ledger.ActorSystem, ActorID: actorID, ExternalRef: posted, EffectiveAt: &at, Entries: entries,
	})
	return err
}

// builderAccounts finds or opens the business's fee revenue and the builder wallet's HyperCore USDC holding; a
// builder fee with no builder wallet on record is refused, which stalls the stream and alerts staff.
func (w *Worker) builderAccounts(ctx context.Context, acc account) (model.LedgerAccount, model.LedgerAccount, error) {
	var builder model.PlatformWallet
	err := w.db.NewSelect().Model(&builder).Where("role = 'builder'").Where("status IN ('active','paused')").Limit(1).Scan(ctx)
	if err != nil {
		return model.LedgerAccount{}, model.LedgerAccount{}, fmt.Errorf("%w: builder fee on a fill but no builder wallet: %v", ErrNoBuilder, err)
	}
	revenue, err := ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountBusinessFeeRevenue, Unit: unitUSDC, AppID: &acc.va.AppID,
	})
	if err != nil {
		return revenue, model.LedgerAccount{}, err
	}
	holding, err := ledger.EnsureAccount(ctx, w.db, ledger.AccountKey{
		Kind: ledger.AccountWalletHolding, Unit: unitUSDC, AssetID: &acc.asset.ID, PlatformWalletID: &builder.ID,
	})
	return revenue, holding, err
}

// effectiveAt returns the date a post is made at. Once posted, the ledger's own date is reused, so a retry sends the
// same request; before that it is the venue time, moved past every period that is closing or closed around it.
func effectiveAt(ctx context.Context, db bun.IDB, key string, venueAt time.Time) (time.Time, error) {
	var posted []time.Time
	err := db.NewSelect().Table("ledger_transaction").Column("effective_at").Where("idempotency_key = ?", key).Scan(ctx, &posted)
	if err != nil {
		return time.Time{}, fmt.Errorf("settlement: read posted date: %w", err)
	}
	if len(posted) > 0 {
		return posted[0].UTC(), nil
	}
	at := venueAt
	for range maxPeriodHops {
		var ends []time.Time
		err := db.NewSelect().Table("accounting_period").Column("ends_at").
			Where("status <> 'open'").Where("starts_at <= ?", at).Where("ends_at > ?", at).Scan(ctx, &ends)
		if err != nil {
			return time.Time{}, fmt.Errorf("settlement: read periods: %w", err)
		}
		if len(ends) == 0 {
			return at, nil
		}
		at = ends[0].UTC()
	}
	return at, nil
}

// cursor returns the venue time a stream was posted up to, or the account's creation time on its first pass.
func (w *Worker) cursor(ctx context.Context, va model.VenueAccount, stream string) (int64, error) {
	var c model.VenueSettlementCursor
	err := w.db.NewSelect().Model(&c).
		Where("app_id = ?", va.AppID).Where("venue_account_id = ?", va.ID).Where("stream = ?", stream).Scan(ctx)
	if err == nil {
		return c.SyncedToMS, nil
	}
	if err = store.Wrap(err); errors.Is(err, store.ErrNotFound) {
		return va.CreatedAt.UnixMilli(), nil
	}
	return 0, err
}

// saveCursor moves a stream's cursor forward to ms, never back.
func (w *Worker) saveCursor(ctx context.Context, va model.VenueAccount, stream string, ms int64) error {
	c := model.VenueSettlementCursor{AppID: va.AppID, VenueAccountID: va.ID, Stream: stream, SyncedToMS: ms}
	_, err := w.db.NewInsert().Model(&c).
		On("conflict (app_id, venue_account_id, stream) do update").
		Set("synced_to_ms = greatest(venue_settlement_cursor.synced_to_ms, excluded.synced_to_ms)").
		Set("updated_at = now()").Exec(ctx)
	if err != nil {
		return fmt.Errorf("settlement: save cursor: %w", err)
	}
	return nil
}
