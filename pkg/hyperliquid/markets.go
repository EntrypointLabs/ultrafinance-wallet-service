// Reads Hyperliquid's perpetual markets with their live mid prices, the leverage a customer's account has set on one
// of them, and one of its resting orders, for the checks the trade signer makes before a customer's wallet signs an
// order. On Hyperliquid's own exchange a perpetual's asset number is its place in the list; on a builder exchange
// (HIP-3) it is 100000 + the exchange's index * 10000 + its place, and its name carries the exchange, as in xyz:TSLA.

package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/shopspring/decimal"
)

// These are where builder perpetual (HIP-3) asset numbers start and how many numbers each builder exchange is given.
const (
	BuilderPerpOffset = 100_000
	BuilderPerpStride = 10_000
)

// PerpMarket is one Hyperliquid perpetual: asset number, coin name, venue leverage cap, whether delisted, and mid price (mark when no mid, else zero).
type PerpMarket struct {
	Asset       int
	Name        string
	MaxLeverage int
	Delisted    bool
	Mid         decimal.Decimal
}

// PerpDex is one perpetuals exchange on Hyperliquid: index 0 is Hyperliquid's own, with no name, and every higher index a builder's.
type PerpDex struct {
	Index int
	Name  string
}

// PerpDexIndex returns the index of the perpetuals exchange an asset number belongs to: 0 below BuilderPerpOffset.
func PerpDexIndex(asset int) int {
	if asset < BuilderPerpOffset {
		return 0
	}
	return (asset - BuilderPerpOffset) / BuilderPerpStride
}

// PerpDexs lists Hyperliquid's perpetuals exchanges by index, its own first; an index Hyperliquid leaves empty is left out.
func (c *Client) PerpDexs(ctx context.Context) ([]PerpDex, error) {
	var raw []*struct {
		Name string `json:"name"`
	}
	if err := c.info(ctx, map[string]any{"type": "perpDexs"}, &raw); err != nil {
		return nil, err
	}
	out := []PerpDex{{Index: 0}}
	for i, d := range raw {
		if i > 0 && d != nil && d.Name != "" {
			out = append(out, PerpDex{Index: i, Name: d.Name})
		}
	}
	return out, nil
}

// PerpMarkets returns every perpetual of one exchange in asset-number order with its live mid price.
func (c *Client) PerpMarkets(ctx context.Context, dex PerpDex) ([]PerpMarket, error) {
	req := map[string]any{"type": "metaAndAssetCtxs"}
	first := 0
	if dex.Index > 0 {
		req["dex"], first = dex.Name, BuilderPerpOffset+dex.Index*BuilderPerpStride
	}
	var raw []json.RawMessage
	if err := c.info(ctx, req, &raw); err != nil {
		return nil, err
	}
	if len(raw) != 2 {
		return nil, fmt.Errorf("%w: hyperliquid metaAndAssetCtxs: unexpected shape", venue.ErrUpstream)
	}
	var meta struct {
		Universe []struct {
			Name        string `json:"name"`
			MaxLeverage int    `json:"maxLeverage"`
			IsDelisted  bool   `json:"isDelisted"`
		} `json:"universe"`
	}
	var ctxs []struct {
		MidPx  *string `json:"midPx"`
		MarkPx string  `json:"markPx"`
	}
	if json.Unmarshal(raw[0], &meta) != nil || json.Unmarshal(raw[1], &ctxs) != nil {
		return nil, fmt.Errorf("%w: hyperliquid metaAndAssetCtxs: decode", venue.ErrUpstream)
	}
	out := make([]PerpMarket, 0, len(meta.Universe))
	for i, u := range meta.Universe {
		m := PerpMarket{Asset: first + i, Name: u.Name, MaxLeverage: u.MaxLeverage, Delisted: u.IsDelisted}
		if i < len(ctxs) {
			m.Mid = midOf(ctxs[i].MidPx, ctxs[i].MarkPx)
		}
		out = append(out, m)
	}
	return out, nil
}

// midOf returns the mid price when given, else the mark price, else zero.
func midOf(mid *string, mark string) decimal.Decimal {
	for _, s := range []string{deref(mid), mark} {
		if d, err := decimal.NewFromString(s); err == nil && d.IsPositive() {
			return d
		}
	}
	return decimal.Zero
}

// deref returns the text s points at, or nothing.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ActiveLeverage returns the leverage an account currently has set on a perpetual, named by its coin.
func (c *Client) ActiveLeverage(ctx context.Context, account, coin string) (int, error) {
	var reply struct {
		Leverage struct {
			Value int `json:"value"`
		} `json:"leverage"`
	}
	if err := c.info(ctx, map[string]any{"type": "activeAssetData", "user": account, "coin": coin}, &reply); err != nil {
		return 0, err
	}
	if reply.Leverage.Value < 1 {
		return 0, fmt.Errorf("%w: hyperliquid activeAssetData: no leverage for %s", venue.ErrUpstream, coin)
	}
	return reply.Leverage.Value, nil
}

// RestingOrder is one of an account's orders as Hyperliquid reports it: its market, side, size still open and whether it rests on the book.
type RestingOrder struct {
	Coin  string
	IsBuy bool
	Size  decimal.Decimal
	Open  bool
}

// OrderStatus returns an account's order named by its number or client order id; an order Hyperliquid does not know is returned not open.
func (c *Client) OrderStatus(ctx context.Context, account, oid string) (RestingOrder, error) {
	var id any = oid
	if n, err := strconv.ParseUint(oid, 10, 64); err == nil {
		id = n
	}
	var reply struct {
		Status string `json:"status"`
		Order  struct {
			Status string `json:"status"`
			Order  struct {
				Coin string `json:"coin"`
				Side string `json:"side"`
				Sz   string `json:"sz"`
			} `json:"order"`
		} `json:"order"`
	}
	if err := c.info(ctx, map[string]any{"type": "orderStatus", "user": account, "oid": id}, &reply); err != nil {
		return RestingOrder{}, err
	}
	if reply.Status != "order" {
		return RestingOrder{}, nil
	}
	o := reply.Order.Order
	size, err := decimal.NewFromString(o.Sz)
	if err != nil {
		return RestingOrder{}, fmt.Errorf("%w: hyperliquid orderStatus: size %q", venue.ErrUpstream, o.Sz)
	}
	return RestingOrder{Coin: o.Coin, IsBuy: o.Side == "B", Size: size, Open: reply.Order.Status == "open"}, nil
}
