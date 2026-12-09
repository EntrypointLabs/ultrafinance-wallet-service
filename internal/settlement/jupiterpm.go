// Jupiter prediction market orders, read from Jupiter's history of each jupiter_pm account (GET /history). A buy's
// deposit moves into the position at cost; its fill adds the contracts and returns the unspent deposit; a sale, a
// claimed payout or a lost position releases cost and realises the rest as pnl. Each history event is settled once.

package settlement

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the stream Jupiter prediction markets are settled on, the history page size, the most pages read in one go, and the decimals of Jupiter's micro amounts.
const (
	StreamJupiterPM = "jupiter_pm"
	pmPage          = 100
	pmMaxPages      = 1000
	pmMicroDigits   = 6
)

// These are the history event types settlement books.
const (
	pmOrderCreated  = "order_created"
	pmOrderFilled   = "order_filled"
	pmOrderClosed   = "order_closed"
	pmOrderFailed   = "order_failed"
	pmPayoutClaimed = "payout_claimed"
	pmPositionLost  = "position_lost"
)

// PredictionEvent is one Jupiter prediction market history event: USD amounts in micro USD, FilledMicro in micro contracts, Transfer in the deposit token's units, empty when not given.
type PredictionEvent struct {
	ID          string
	Type        string
	Time        time.Time
	Signature   string
	Owner       string
	Order       string
	Position    string
	Market      string
	IsBuy       bool
	IsYes       bool
	Filled      string
	FilledMicro string
	AvgPriceUSD string
	DepositUSD  string
	FeeUSD      string
	NetUSD      string
	PayoutUSD   string
	Transfer    string
}

// PredictionVenue reads one Jupiter prediction market account's history at or after a time, oldest first; JupiterPMAPI is one.
type PredictionVenue interface {
	History(ctx context.Context, owner string, since time.Time) ([]PredictionEvent, error)
}

// JupiterPMAPI reads history from Jupiter's prediction market API at Base (JUPITER_PM_API_URL) with Key (JUPITER_API_KEY); a nil HTTP uses a client with a timeout.
type JupiterPMAPI struct {
	Base string
	Key  string
	HTTP *http.Client
}

// pmHistoryPage is one page of Jupiter's prediction market history, newest first.
type pmHistoryPage struct {
	Data []struct {
		ID                   int64  `json:"id"`
		EventType            string `json:"eventType"`
		Signature            string `json:"signature"`
		Timestamp            int64  `json:"timestamp"`
		OwnerPubkey          string `json:"ownerPubkey"`
		OrderPubkey          string `json:"orderPubkey"`
		PositionPubkey       string `json:"positionPubkey"`
		MarketID             string `json:"marketId"`
		IsBuy                bool   `json:"isBuy"`
		IsYes                bool   `json:"isYes"`
		FilledContractsDec   string `json:"filledContractsDecimal"`
		FilledContractsMicro string `json:"filledContractsMicro"`
		AvgFillPriceUsd      string `json:"avgFillPriceUsd"`
		DepositAmountUsd     string `json:"depositAmountUsd"`
		FeeUsd               string `json:"feeUsd"`
		NetProceedsUsd       string `json:"netProceedsUsd"`
		PayoutAmountUsd      string `json:"payoutAmountUsd"`
		TransferAmountToken  string `json:"transferAmountToken"`
	} `json:"data"`
	Pagination struct {
		HasNext bool `json:"hasNext"`
	} `json:"pagination"`
}

// History pages back through an owner's history until it reaches events older than since and returns each event once, oldest first, failing past pmMaxPages.
func (j JupiterPMAPI) History(ctx context.Context, owner string, since time.Time) ([]PredictionEvent, error) {
	var out []PredictionEvent
	seen := map[string]bool{}
	for page := range pmMaxPages {
		q := url.Values{}
		q.Set("ownerPubkey", owner)
		q.Set("start", strconv.Itoa(page*pmPage))
		q.Set("end", strconv.Itoa((page+1)*pmPage))
		var reply pmHistoryPage
		if err := venueGet(ctx, j.HTTP, "jupiter_pm", j.Base, "/history", q, map[string]string{"x-api-key": j.Key}, &reply); err != nil {
			return nil, err
		}
		older := false
		for _, d := range reply.Data {
			at := time.Unix(d.Timestamp, 0).UTC()
			id := strconv.FormatInt(d.ID, 10)
			if at.Before(since) {
				older = true
				continue
			}
			if seen[id] || d.OwnerPubkey != owner {
				continue
			}
			seen[id] = true
			out = append(out, PredictionEvent{
				ID: id, Type: d.EventType, Time: at, Signature: d.Signature, Owner: d.OwnerPubkey, Order: d.OrderPubkey,
				Position: d.PositionPubkey, Market: d.MarketID, IsBuy: d.IsBuy, IsYes: d.IsYes, Filled: d.FilledContractsDec,
				FilledMicro: d.FilledContractsMicro, AvgPriceUSD: d.AvgFillPriceUsd, DepositUSD: d.DepositAmountUsd,
				FeeUSD: d.FeeUsd, NetUSD: d.NetProceedsUsd, PayoutUSD: d.PayoutAmountUsd, Transfer: d.TransferAmountToken,
			})
		}
		if older || !reply.Pagination.HasNext || len(reply.Data) == 0 {
			slices.SortFunc(out, func(a, b PredictionEvent) int {
				ai, _ := strconv.ParseInt(a.ID, 10, 64)
				bi, _ := strconv.ParseInt(b.ID, 10, 64)
				return int(ai - bi)
			})
			return out, nil
		}
	}
	return nil, fmt.Errorf("settlement: jupiter_pm history is longer than %d pages", pmMaxPages)
}

// prediction is what one history event does to a position: the contracts it adds or sells, whether it settles it all, and for a closed buy the order to check for a fill.
type prediction struct {
	id       string
	kind     string
	position string
	gained   model.Amount
	sold     model.Amount
	all      bool
	refundOf string
}

// predictionRecord is one settled history event, written once with its posts.
type predictionRecord struct {
	bun.BaseModel `bun:"table:prediction_event,alias:prediction_event"`

	AppID          int          `bun:"app_id,pk"`
	VenueAccountID uuid.UUID    `bun:"venue_account_id,pk"`
	EventID        string       `bun:"event_id,pk"`
	CustomerID     uuid.UUID    `bun:"customer_id"`
	EventType      string       `bun:"event_type"`
	Position       string       `bun:"position"`
	USDCChange     model.Amount `bun:"usdc_change"`
	CostChange     model.Amount `bun:"cost_change"`
	Pnl            model.Amount `bun:"pnl"`
	OccurredAt     time.Time    `bun:"occurred_at"`
}

// WithPredictions makes the worker settle Jupiter prediction market accounts from p, in USDC on the Solana chain WithSolana or WithPhoenix set.
func (w *Worker) WithPredictions(p PredictionVenue) *Worker {
	w.predictions = p
	return w
}

// readPredictions reads an account's history since the cursor and turns each event into what to post.
func (w *Worker) readPredictions(ctx context.Context, acc account, since time.Time) ([]event, error) {
	history, err := w.predictions.History(ctx, acc.va.AccountAddress, since)
	if err != nil {
		return nil, err
	}
	return convert(history, func(p PredictionEvent) (event, error) { return w.predictionEvent(p, acc) })
}

// predictionEvent turns one history event into the cash it moves for a position and, for a fill, what it traded; other events, or ones whose cash is not given, post nothing.
func (w *Worker) predictionEvent(p PredictionEvent, acc account) (event, error) {
	zero := model.NewAmount(0)
	e := event{at: p.Time.UnixMilli(), ref: "jpm:" + p.ID, pnl: zero, fee: zero, builder: zero}
	pred := &prediction{id: p.ID, kind: p.Type, position: p.Position, gained: zero, sold: zero}
	var cash string
	switch {
	case p.Type == pmOrderCreated && p.IsBuy:
		cash = "-" + p.DepositUSD
	case p.Type == pmOrderFilled:
		fill, err := pmFill(p, acc)
		if err != nil {
			return event{}, err
		}
		e.fill = fill
		filled, err := microAmount(p.FilledMicro)
		if err != nil {
			return event{}, err
		}
		cash = p.NetUSD
		pred.sold = filled
		if p.IsBuy {
			cash, pred.gained, pred.sold = p.Transfer, filled, zero
		}
	case p.Type == pmPayoutClaimed:
		cash, pred.all = p.PayoutUSD, true
	case p.Type == pmPositionLost:
		cash, pred.all = "0", true
	case (p.Type == pmOrderClosed || p.Type == pmOrderFailed) && p.IsBuy:
		cash, pred.refundOf = p.Transfer, p.Order
	default:
		return e, nil
	}
	if cash == "" || cash == "-" {
		w.log.Info("settlement: jupiter_pm event moves no cash Jupiter states; booking nothing for it",
			zap.String("event_id", p.ID), zap.String("type", p.Type))
		return e, nil
	}
	usdc, err := microUSD(cash, acc.asset.Decimals)
	if err != nil {
		return event{}, err
	}
	if len(p.Position) < 32 || len(p.Position) > 44 {
		return event{}, fmt.Errorf("%w: jupiter_pm event %s names no position", ErrUnreadableSwap, p.ID)
	}
	e.swap = &swap{signature: p.Signature, venue: venueJupiterPM, usdc: usdc, fee: zero, prediction: pred}
	return e, nil
}

// pmFill reads what an order fill traded as <market>:YES or :NO, with its contracts, average price, fee, side and order account.
func pmFill(p PredictionEvent, acc account) (*fillTrade, error) {
	price, err := microDecimal(p.AvgPriceUSD)
	if err != nil {
		return nil, err
	}
	outcome := ":NO"
	if p.IsYes {
		outcome = ":YES"
	}
	fill, err := newFillTrade(p.Market+outcome, p.Filled, price.String(), acc.asset.Decimals)
	if err != nil || fill == nil {
		return fill, err
	}
	fee, err := microDecimal(p.FeeUSD)
	if err != nil {
		return nil, err
	}
	fill.side, fill.orderID, fill.fee = sideSell, p.Order, fee.String()
	if p.IsBuy {
		fill.side = sideBuy
	}
	return fill, nil
}

// microDecimal reads a micro amount (1000000 is one) as a decimal; empty is zero.
func microDecimal(s string) (decimal.Decimal, error) {
	if s == "" {
		return decimal.Zero, nil
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, fmt.Errorf("settlement: jupiter_pm amount %q: %w", s, err)
	}
	return d.Shift(-pmMicroDigits), nil
}

// microUSD reads a signed micro USD amount into base units of a USDC with the given decimals, rounded toward zero.
func microUSD(s string, decimals int16) (model.Amount, error) {
	d, err := microDecimal(s)
	if err != nil {
		return model.Amount{}, err
	}
	return model.ParseUnitsDown(d.String(), decimals)
}

// microAmount reads a whole number of micro units; empty is zero.
func microAmount(s string) (model.Amount, error) {
	if s == "" {
		return model.NewAmount(0), nil
	}
	return model.ParseAmount(s)
}

// applyPrediction moves a deposit into the position's cost, or releases cost for cash coming back, and returns the cost moved and the pnl; a closed buy whose order filled moves nothing.
func (w *Worker) applyPrediction(ctx context.Context, tx bun.Tx, va model.VenueAccount, s *swap, held map[string]*position) (model.Amount, model.Amount, error) {
	p, zero := s.prediction, model.NewAmount(0)
	pos := held[p.position]
	if p.refundOf != "" {
		filled, err := tx.NewSelect().Table("venue_fill").Where("app_id = ?", va.AppID).
			Where("venue_account_id = ?", va.ID).Where("order_id = ?", p.refundOf).Exists(ctx)
		if err != nil {
			return zero, zero, fmt.Errorf("settlement: read jupiter_pm order fills: %w", err)
		}
		if filled {
			w.log.Info("settlement: jupiter_pm order closed after its fill returned the unspent deposit; booking nothing",
				zap.String("event_id", p.id), zap.String("order", p.refundOf))
			s.usdc = zero
			return zero, zero, nil
		}
	}
	if s.usdc.Sign() < 0 {
		pos.Cost = pos.Cost.Add(s.usdc.Neg())
		return s.usdc.Neg(), zero, nil
	}
	pos.Quantity = pos.Quantity.Add(p.gained)
	var released model.Amount
	var err error
	switch {
	case p.all:
		released, err = release(pos, pos.Quantity)
	case p.sold.Sign() > 0:
		released, err = release(pos, p.sold)
	default:
		released = s.usdc
		if released.Cmp(pos.Cost) > 0 {
			released = pos.Cost
		}
		pos.Cost = pos.Cost.Sub(released)
	}
	if err != nil {
		return zero, zero, err
	}
	return released.Neg(), s.usdc.Sub(released), nil
}
