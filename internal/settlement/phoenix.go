// Phoenix perp trades, posted like Hyperliquid fills: realised pnl as trade_settlement and the fee as venue_fee on the
// customer's Phoenix collateral. Collateral deposits and withdrawals are venue_transfer and settled funding payments
// trade_settlement, keyed by market, subaccount and time; a trade Phoenix made to liquidate the trader is also a liquidation.
// PhoenixAPI reads the histories newest first back to the cursor, settled collateral and the open positions.

package settlement

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are how many records are asked for per page, the most pages read back in one go, the most of a reply that is read and how long a request may take.
const (
	phoenixPage     = 100
	phoenixMaxPages = 1000
	phoenixMaxReply = 32 << 20
	phoenixTimeout  = 30 * time.Second
)

// These are what Phoenix's collateral history says about a USDC move: its asset index for USDC (the quote asset),
// the categories booked, the cross-margin subaccount, and the decimals of its native units. The decimals are
// taken from rise-public's collateral-history-v2 fixture and are still to be checked against one real deposit.
const (
	phoenixUSDCAsset        = 4294967295
	phoenixDeposit          = "deposit"
	phoenixWithdrawal       = "withdrawal"
	phoenixCrossMargin      = 0
	PhoenixCollateralDigits = 6
)

// PhoenixTrade is one Phoenix fill: pnl and fee in decimal USDC (a negative fee is a rebate), size in signed base units, and Liquidated the side a liquidation of the trader closed.
type PhoenixTrade struct {
	ID          string
	Time        time.Time
	RealizedPnl string
	Fee         string
	Symbol      string
	Size        string
	Price       string
	Liquidated  string
}

// These are the prefix of the instructions Phoenix liquidates a trader with and the liquidity of the trader it closes.
const (
	phoenixLiquidatePrefix = "Liquidate"
	phoenixTaker           = "taker"
)

// PhoenixCollateral is one USDC collateral move of a Phoenix account's cross-margin trader: Amount is in Phoenix's
// native units, positive into Phoenix and negative out of it; Ref names it uniquely for the account.
type PhoenixCollateral struct {
	Ref    string
	Time   time.Time
	Amount int64
}

// PhoenixFunding is one funding payment Phoenix settled into a trader's collateral: Payment is decimal USDC,
// positive when received and negative when paid; Ref names it uniquely for the trader by market, subaccount and time.
type PhoenixFunding struct {
	Ref     string
	Time    time.Time
	Payment string
}

// PhoenixVenue reads one Phoenix account's trades, USDC collateral moves and settled funding at or after a time; PhoenixAPI is one.
type PhoenixVenue interface {
	Trades(ctx context.Context, account string, since time.Time) ([]PhoenixTrade, error)
	Collateral(ctx context.Context, account string, since time.Time) ([]PhoenixCollateral, error)
	Funding(ctx context.Context, account string, since time.Time) ([]PhoenixFunding, error)
}

// PhoenixAPI reads trade, collateral and funding history from Phoenix's API at Base (PHOENIX_API_URL) for the trader at PDAIndex of each account; a nil HTTP uses a client with a timeout.
type PhoenixAPI struct {
	Base     string
	PDAIndex int
	HTTP     *http.Client
}

// phoenixPaging is the part of every Phoenix history page that says whether older records follow and where.
type phoenixPaging struct {
	HasMore    bool    `json:"hasMore"`
	NextCursor *string `json:"nextCursor"`
}

// next returns the cursor of the page after this one, and false when this page is the last.
func (pg phoenixPaging) next() (string, bool) {
	if !pg.HasMore || pg.NextCursor == nil {
		return "", false
	}
	return *pg.NextCursor, true
}

// phoenixHistoryPage is a page of one of Phoenix's histories, which says where the next page starts.
type phoenixHistoryPage interface {
	next() (string, bool)
}

// phoenixTradePage is one page of Phoenix's trade history.
type phoenixTradePage struct {
	Data []struct {
		Timestamp     string  `json:"timestamp"`
		Fees          string  `json:"fees"`
		FillID        *string `json:"fillId"`
		Signature     *string `json:"signature"`
		RealizedPnl   string  `json:"realizedPnl"`
		MarketSymbol  string  `json:"marketSymbol"`
		BaseLotsDelta string  `json:"baseLotsDelta"`
		Price         string  `json:"price"`
		BaseBefore    string  `json:"baseLotsBefore"`
		Instruction   string  `json:"instructionType"`
		Liquidity     string  `json:"liquidity"`
	} `json:"data"`
	phoenixPaging
}

// phoenixCollateralPage is one page of Phoenix's collateral history (collateral-history-v2).
type phoenixCollateralPage struct {
	Data []struct {
		Slot                  int64   `json:"slot"`
		SlotIndex             int32   `json:"slotIndex"`
		EventIndex            int32   `json:"eventIndex"`
		TraderSubaccountIndex int32   `json:"traderSubaccountIndex"`
		AssetIndex            int64   `json:"assetIndex"`
		Category              string  `json:"category"`
		Amount                int64   `json:"amount"`
		Signature             *string `json:"signature"`
		Timestamp             string  `json:"timestamp"`
	} `json:"data"`
	phoenixPaging
}

// phoenixFundingPage is one page of Phoenix's funding history: each settled funding payment, signed, in decimal USDC.
type phoenixFundingPage struct {
	Events []struct {
		Timestamp       string `json:"timestamp"`
		Symbol          string `json:"symbol"`
		SubaccountIndex int    `json:"subaccountIndex"`
		FundingPayment  string `json:"fundingPayment"`
	} `json:"events"`
	phoenixPaging
}

// history pages back through one of an account's histories at path, newest first, handing each page to keep, until
// keep reports it reached records older than the cursor or Phoenix has no older page. Past phoenixMaxPages it fails
// rather than return only the newest records, so the stream books nothing and keeps its cursor for the next round.
func history[P phoenixHistoryPage](ctx context.Context, p PhoenixAPI, path, cursorParam, account string, keep func(P) (bool, error)) error {
	cursor := ""
	for range phoenixMaxPages {
		var page P
		if err := p.page(ctx, path, cursorParam, account, cursor, &page); err != nil {
			return err
		}
		older, err := keep(page)
		if err != nil {
			return err
		}
		next, ok := page.next()
		if older || !ok {
			return nil
		}
		cursor = next
	}
	return fmt.Errorf("settlement: phoenix %s is longer than %d pages", path, phoenixMaxPages)
}

// Trades pages back through an account's trade history until it reaches trades older than since.
func (p PhoenixAPI) Trades(ctx context.Context, account string, since time.Time) ([]PhoenixTrade, error) {
	var out []PhoenixTrade
	err := history(ctx, p, "trades-history", "cursor", account, func(page phoenixTradePage) (bool, error) {
		older := false
		for _, t := range page.Data {
			at, err := parseVenueTime(t.Timestamp)
			if err != nil {
				return false, err
			}
			if at.Before(since) {
				older = true
				continue
			}
			id := ""
			switch {
			case t.FillID != nil:
				id = *t.FillID
			case t.Signature != nil:
				id = *t.Signature
			default:
				return false, fmt.Errorf("settlement: phoenix trade at %s has no fill id or signature", t.Timestamp)
			}
			trade := PhoenixTrade{ID: id, Time: at, RealizedPnl: t.RealizedPnl, Fee: t.Fees, Symbol: t.MarketSymbol, Size: t.BaseLotsDelta, Price: t.Price}
			if strings.HasPrefix(t.Instruction, phoenixLiquidatePrefix) && t.Liquidity == phoenixTaker {
				trade.Liquidated = liquidationSide(t.BaseBefore)
			}
			out = append(out, trade)
		}
		return older, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Collateral pages back through an account's collateral history until it reaches moves older than since, keeping
// only USDC deposits and withdrawals of the cross-margin trader; transfers, swaps and liquidations are left out.
func (p PhoenixAPI) Collateral(ctx context.Context, account string, since time.Time) ([]PhoenixCollateral, error) {
	var out []PhoenixCollateral
	err := history(ctx, p, "collateral-history-v2", "nextCursor", account, func(page phoenixCollateralPage) (bool, error) {
		older := false
		for _, m := range page.Data {
			at, err := parseVenueTime(m.Timestamp)
			if err != nil {
				return false, err
			}
			if at.Before(since) {
				older = true
				continue
			}
			if (m.Category != phoenixDeposit && m.Category != phoenixWithdrawal) || m.AssetIndex != phoenixUSDCAsset || m.TraderSubaccountIndex != phoenixCrossMargin {
				continue
			}
			ref := fmt.Sprintf("%d:%d:%d", m.Slot, m.SlotIndex, m.EventIndex)
			if m.Signature != nil && *m.Signature != "" {
				ref = fmt.Sprintf("%s:%d", *m.Signature, m.EventIndex)
			}
			out = append(out, PhoenixCollateral{Ref: ref, Time: at, Amount: m.Amount})
		}
		return older, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Funding pages back through an account's funding history until it reaches payments older than since, over every
// subaccount, naming each by its market, subaccount and settlement time in milliseconds.
func (p PhoenixAPI) Funding(ctx context.Context, account string, since time.Time) ([]PhoenixFunding, error) {
	var out []PhoenixFunding
	err := history(ctx, p, "funding-history", "cursor", account, func(page phoenixFundingPage) (bool, error) {
		older := false
		for _, e := range page.Events {
			at, err := parseVenueTime(e.Timestamp)
			if err != nil {
				return false, err
			}
			if at.Before(since) {
				older = true
				continue
			}
			ref := fmt.Sprintf("%s:%d:%d", e.Symbol, e.SubaccountIndex, at.UnixMilli())
			out = append(out, PhoenixFunding{Ref: ref, Time: at, Payment: e.FundingPayment})
		}
		return older, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PhoenixBalance is the settled USDC of a Phoenix trader, added up over all its subaccounts (cross margin and
// isolated), and the slot Phoenix read it at. Collateral is decimal USDC: deposits less withdrawals, plus realised
// pnl and settled funding, less fees. Unrealised pnl and funding not yet settled are not in it.
type PhoenixBalance struct {
	Collateral decimal.Decimal
	Slot       uint64
}

// phoenixTraderState is each subaccount's collateral and signed open position values from Phoenix's /v1/trader/state reply.
type phoenixTraderState struct {
	Slot     uint64 `json:"slot"`
	Snapshot struct {
		Subaccounts []struct {
			SubaccountIndex int    `json:"subaccountIndex"`
			Collateral      string `json:"collateral"`
			Margin          *struct {
				Positions map[string]struct {
					PositionValue struct {
						UI string `json:"ui"`
					} `json:"positionValue"`
				} `json:"positions"`
			} `json:"margin"`
		} `json:"subaccounts"`
	} `json:"snapshot"`
}

// PhoenixPosition is one open position of a Phoenix trader in one subaccount: its market and its decimal USD value, negative for a short.
type PhoenixPosition struct {
	Symbol string
	Value  decimal.Decimal
}

// traderState reads a trader's state from /v1/trader/state.
func (p PhoenixAPI) traderState(ctx context.Context, account string) (phoenixTraderState, error) {
	q := url.Values{}
	q.Set("traderPdaIndex", strconv.Itoa(p.PDAIndex))
	var st phoenixTraderState
	err := p.get(ctx, "/v1/trader/state/"+url.PathEscape(account), q, &st)
	return st, err
}

// Positions reads a trader's open positions over all its subaccounts from /v1/trader/state, refusing a value it cannot read.
func (p PhoenixAPI) Positions(ctx context.Context, account string) ([]PhoenixPosition, error) {
	st, err := p.traderState(ctx, account)
	if err != nil {
		return nil, err
	}
	out := []PhoenixPosition{}
	for _, sa := range st.Snapshot.Subaccounts {
		if sa.Margin == nil {
			continue
		}
		for symbol, pos := range sa.Margin.Positions {
			v, err := decimal.NewFromString(pos.PositionValue.UI)
			if err != nil {
				return nil, fmt.Errorf("settlement: phoenix subaccount %d %s position value %q: %w", sa.SubaccountIndex, symbol, pos.PositionValue.UI, err)
			}
			out = append(out, PhoenixPosition{Symbol: symbol, Value: v})
		}
	}
	return out, nil
}

// Balance reads a trader's settled USDC collateral over all its subaccounts from /v1/trader/state.
func (p PhoenixAPI) Balance(ctx context.Context, account string) (PhoenixBalance, error) {
	st, err := p.traderState(ctx, account)
	if err != nil {
		return PhoenixBalance{}, err
	}
	total := decimal.Zero
	for _, sa := range st.Snapshot.Subaccounts {
		c, err := decimal.NewFromString(sa.Collateral)
		if err != nil {
			return PhoenixBalance{}, fmt.Errorf("settlement: phoenix subaccount %d collateral %q: %w", sa.SubaccountIndex, sa.Collateral, err)
		}
		total = total.Add(c)
	}
	return PhoenixBalance{Collateral: total, Slot: st.Slot}, nil
}

// page fetches into out one page of an account's history at /v1/trader/{account}/{path}, starting at cursor, sent as cursorParam, when it is set.
func (p PhoenixAPI) page(ctx context.Context, path, cursorParam, account, cursor string, out any) error {
	q := url.Values{}
	q.Set("pdaIndex", strconv.Itoa(p.PDAIndex))
	q.Set("limit", strconv.Itoa(phoenixPage))
	if cursor != "" {
		q.Set(cursorParam, cursor)
	}
	return p.get(ctx, "/v1/trader/"+url.PathEscape(account)+"/"+path, q, out)
}

// get fetches one JSON reply of Phoenix's API at path with query q into out.
func (p PhoenixAPI) get(ctx context.Context, path string, q url.Values, out any) error {
	return venueGet(ctx, p.HTTP, "phoenix", p.Base, path, q, nil, out)
}

// venueGet fetches one capped JSON reply from a venue's API at base and path into out, naming the venue in errors.
func venueGet(ctx context.Context, client *http.Client, name, base, path string, q url.Values, headers map[string]string, out any) error {
	u, err := venue.RequestURL(base, path, q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("settlement: build %s request: %w", name, venue.RedactURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if client == nil {
		client = &http.Client{Timeout: phoenixTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("settlement: %s %s: %w", name, path, venue.RedactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("settlement: %s %s: status %d", name, path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, phoenixMaxReply)).Decode(out); err != nil {
		return fmt.Errorf("settlement: decode %s %s: %w", name, path, err)
	}
	return nil
}

// parseVenueTime reads a time written as RFC 3339 or as milliseconds since the epoch.
func parseVenueTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("settlement: venue time %q: %w", s, err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

// phoenixEvent reads a trade's realised pnl and USDC fee and folds a rebate into the pnl.
func phoenixEvent(t PhoenixTrade, acc account) (event, error) {
	pnl, err := model.ParseUnitsDown(t.RealizedPnl, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	fee, err := model.ParseUnitsDown(t.Fee, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	pnl, fee = foldRebate(pnl, fee)
	traded, err := newFillTrade(t.Symbol, t.Size, t.Price, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	if traded != nil {
		traded.side, traded.fee = sideBuy, t.Fee
		if strings.HasPrefix(t.Size, "-") {
			traded.side = sideSell
		}
		traded.liquidated = t.Liquidated
	}
	return event{at: t.Time.UnixMilli(), ref: "phx:trade:" + t.ID, pnl: pnl, fee: fee, builder: model.NewAmount(0), fill: traded}, nil
}

// fundingEvent reads a settled Phoenix funding payment as a signed pnl, received is a profit and paid a loss.
func fundingEvent(f PhoenixFunding, acc account) (event, error) {
	return pnlEvent(f.Time.UnixMilli(), "phx:funding:"+f.Ref, f.Payment, acc)
}

// collateral is one Phoenix collateral move to book: how much USDC, in the asset's base units, and which way.
type collateral struct {
	amount   model.Amount
	withdraw bool
}

// collateralEvent reads a Phoenix collateral move into base units of the account's USDC, its sign the direction; a zero move posts nothing.
func collateralEvent(m PhoenixCollateral, acc account) (event, error) {
	zero := model.NewAmount(0)
	e := event{at: m.Time.UnixMilli(), ref: m.Ref, pnl: zero, fee: zero, builder: zero}
	if m.Amount == 0 {
		return e, nil
	}
	amount, err := model.ParseUnitsDown(decimal.New(m.Amount, -PhoenixCollateralDigits).Abs().String(), acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	e.collateral = &collateral{amount: amount, withdraw: m.Amount < 0}
	return e, nil
}

// postCollateral books a Phoenix collateral move as a venue_transfer between the Solana wallet holding and the
// Phoenix holding, keyed by the venue account, the direction and the move's ref, so reading it again posts nothing.
func (w *Worker) postCollateral(ctx context.Context, acc account, e event) error {
	if e.collateral.amount.Sign() <= 0 {
		return nil
	}
	return w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := ledger.PostVenueCollateral(ctx, tx, ledger.VenueCollateral{
			Venue: acc.va, AssetID: acc.asset.ID, Amount: e.collateral.amount, Withdraw: e.collateral.withdraw, Ref: e.ref,
		})
		return err
	})
}
