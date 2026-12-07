// Checks a trading action the routing service wants the customer's wallet to sign and builds the message for it.
// The action arrives already packed with msgpack, exactly as Hyperliquid hashes it. We read it from those same bytes
// into strict shapes for orders, cancels, modifies and leverage, refusing any other type, any field we do not know,
// repeated keys at any depth and trailing bytes; then hash the bytes with the nonce into the "Agent" message the
// routing service's client builds, so what we check is exactly what gets signed. An order action may name one
// builder and its fee, never sub-builders; whether that builder and fee are the right ones is the signer's check.

package hyperliquid

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	rhl "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/shopspring/decimal"
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// maxTradeActionBytes caps the size of a packed trading action we will read.
const maxTradeActionBytes = 64 << 10

// maxTradeDepth caps how deeply maps and lists may nest inside a trading action.
const maxTradeDepth = 8

// SpotAssetOffset is where Hyperliquid's spot asset numbers start; every lower number is a perpetual.
const SpotAssetOffset = 10_000

// TradeActionTypes are the only trading actions a customer's wallet signs: placing, cancelling and changing orders, and leverage.
var TradeActionTypes = []string{"order", "cancel", "cancelByCloid", "modify", "batchModify", "updateLeverage"}

// These are the order groupings, time-in-force values and trigger kinds Hyperliquid accepts.
var (
	orderGroupings = []string{"na", "normalTpsl", "positionTpsl"}
	timesInForce   = []string{"Alo", "Ioc", "Gtc"}
	triggerKinds   = []string{"tp", "sl"}
)

var ErrNotTradeAction = errors.New("hyperliquid: not a trading action the customer's wallet may sign")

var ErrBadTradeNonce = errors.New("hyperliquid: nonce must be a millisecond time within two days before and one day after now")

// MaxBuilderFeeTenthBps is the highest builder fee Hyperliquid allows on perps, in tenths of a basis point (0.1%).
const MaxBuilderFeeTenthBps = 100

// TradeBuilderFee is the builder an order action names and the fee it charges, in tenths of a basis point.
type TradeBuilderFee struct {
	Address string
	Fee     int
}

// TradeOrder is one order inside an order, modify or batchModify action; Oid names the order a modify replaces.
type TradeOrder struct {
	Oid        string
	Asset      int
	IsBuy      bool
	Price      decimal.Decimal
	Size       decimal.Decimal
	ReduceOnly bool
	Trigger    *TradeTrigger
}

// TradeTrigger is the trigger of a stop or take-profit order: the price that fires it and which kind it is.
type TradeTrigger struct {
	IsMarket  bool
	TriggerPx decimal.Decimal
	Kind      string
}

// TradeLeverage is an updateLeverage action: the asset, cross or isolated margin, and the new leverage.
type TradeLeverage struct {
	Asset    int
	IsCross  bool
	Leverage int
}

// TradeAction is a checked trading action, what it asks for, and the message the customer's wallet signs for it.
type TradeAction struct {
	Type         string
	Nonce        int64
	ConnectionID string
	TypedData    []byte
	Orders       []TradeOrder
	Leverage     *TradeLeverage
	Builder      *TradeBuilderFee
}

// TradeAction checks packed, the msgpack bytes of one trading action, and nonce, and returns the Agent message to sign.
func (c *Client) TradeAction(packed []byte, nonce int64, now time.Time) (TradeAction, error) {
	if nonce < now.Add(-48*time.Hour).UnixMilli() || nonce > now.Add(24*time.Hour).UnixMilli() {
		return TradeAction{}, ErrBadTradeNonce
	}
	out, err := readTradeAction(packed)
	if err != nil {
		return TradeAction{}, err
	}
	hash := rhl.PackedActionHash(packed, "", nonce)
	payload, err := rhl.PhantomAgentTypedData(hash, c.mainnet)
	if err != nil {
		return TradeAction{}, err
	}
	out.Nonce, out.ConnectionID, out.TypedData = nonce, hexutil.Encode(hash), payload
	return out, nil
}

// readTradeAction checks the shape of packed and decodes it strictly into the action it describes.
func readTradeAction(packed []byte) (TradeAction, error) {
	if len(packed) == 0 || len(packed) > maxTradeActionBytes {
		return TradeAction{}, fmt.Errorf("%w: action must be 1 to %d bytes", ErrNotTradeAction, maxTradeActionBytes)
	}
	r := bytes.NewReader(packed)
	if err := checkDistinctKeys(msgpack.NewDecoder(r), 0); err != nil {
		return TradeAction{}, err
	}
	if r.Len() != 0 {
		return TradeAction{}, fmt.Errorf("%w: action has trailing bytes", ErrNotTradeAction)
	}
	var head struct {
		Type string `msgpack:"type"`
	}
	if err := msgpack.Unmarshal(packed, &head); err != nil || !slices.Contains(TradeActionTypes, head.Type) {
		return TradeAction{}, fmt.Errorf("%w: %q", ErrNotTradeAction, head.Type)
	}
	out := TradeAction{Type: head.Type}
	var err error
	switch head.Type {
	case "order":
		var a struct {
			Type     string       `msgpack:"type"`
			Orders   []orderWire  `msgpack:"orders"`
			Grouping string       `msgpack:"grouping"`
			Builder  *builderWire `msgpack:"builder"`
		}
		if err = strictDecode(packed, &a); err == nil {
			if !slices.Contains(orderGroupings, a.Grouping) || len(a.Orders) == 0 {
				return out, fmt.Errorf("%w: order needs a known grouping and at least one order", ErrNotTradeAction)
			}
			if out.Builder, err = readBuilder(a.Builder); err != nil {
				return out, err
			}
			out.Orders, err = readOrders(a.Orders)
		}
	case "modify":
		var a struct {
			Type  string    `msgpack:"type"`
			Oid   any       `msgpack:"oid"`
			Order orderWire `msgpack:"order"`
		}
		if err = strictDecode(packed, &a); err == nil {
			out.Orders, err = readModifies([]any{a.Oid}, []orderWire{a.Order})
		}
	case "batchModify":
		var a struct {
			Type     string `msgpack:"type"`
			Modifies []struct {
				Oid   any       `msgpack:"oid"`
				Order orderWire `msgpack:"order"`
			} `msgpack:"modifies"`
		}
		if err = strictDecode(packed, &a); err == nil {
			oids := make([]any, 0, len(a.Modifies))
			orders := make([]orderWire, 0, len(a.Modifies))
			for _, m := range a.Modifies {
				oids = append(oids, m.Oid)
				orders = append(orders, m.Order)
			}
			if len(orders) == 0 {
				return out, fmt.Errorf("%w: batchModify has no orders", ErrNotTradeAction)
			}
			out.Orders, err = readModifies(oids, orders)
		}
	case "updateLeverage":
		var a struct {
			Type     string `msgpack:"type"`
			Asset    int    `msgpack:"asset"`
			IsCross  bool   `msgpack:"isCross"`
			Leverage int    `msgpack:"leverage"`
		}
		if err = strictDecode(packed, &a); err == nil {
			if a.Asset < 0 || a.Leverage < 1 {
				return out, fmt.Errorf("%w: leverage must be at least 1 on a real asset", ErrNotTradeAction)
			}
			out.Leverage = &TradeLeverage{Asset: a.Asset, IsCross: a.IsCross, Leverage: a.Leverage}
		}
	case "cancel":
		var a struct {
			Type    string `msgpack:"type"`
			Cancels []struct {
				Asset int   `msgpack:"a"`
				Oid   int64 `msgpack:"o"`
			} `msgpack:"cancels"`
		}
		err = strictDecode(packed, &a)
	case "cancelByCloid":
		var a struct {
			Type    string `msgpack:"type"`
			Cancels []struct {
				Asset int    `msgpack:"asset"`
				Cloid string `msgpack:"cloid"`
			} `msgpack:"cancels"`
		}
		err = strictDecode(packed, &a)
	}
	return out, err
}

// orderWire is one order in the exact shape Hyperliquid reads it.
type orderWire struct {
	Asset      int    `msgpack:"a"`
	IsBuy      bool   `msgpack:"b"`
	Price      string `msgpack:"p"`
	Size       string `msgpack:"s"`
	ReduceOnly bool   `msgpack:"r"`
	OrderType  struct {
		Limit *struct {
			Tif string `msgpack:"tif"`
		} `msgpack:"limit"`
		Trigger *struct {
			IsMarket  bool   `msgpack:"isMarket"`
			TriggerPx string `msgpack:"triggerPx"`
			Tpsl      string `msgpack:"tpsl"`
		} `msgpack:"trigger"`
	} `msgpack:"t"`
	Cloid string `msgpack:"c"`
}

// builderWire is the builder an order action names, in the exact shape Hyperliquid reads it; sub-builders are refused.
type builderWire struct {
	Address string `msgpack:"b"`
	Fee     int    `msgpack:"f"`
}

// readBuilder checks the builder of an order action: a lower-case address and a fee from 1 to the perps maximum.
func readBuilder(w *builderWire) (*TradeBuilderFee, error) {
	if w == nil {
		return nil, nil
	}
	if !common.IsHexAddress(w.Address) || w.Address != strings.ToLower(w.Address) || w.Fee < 1 || w.Fee > MaxBuilderFeeTenthBps {
		return nil, fmt.Errorf("%w: builder needs a lower-case address and a fee of 1 to %d tenths of a basis point", ErrNotTradeAction, MaxBuilderFeeTenthBps)
	}
	return &TradeBuilderFee{Address: w.Address, Fee: w.Fee}, nil
}

// readOrders turns wire orders into checked orders with positive prices and sizes and exactly one order kind each.
func readOrders(in []orderWire) ([]TradeOrder, error) {
	out := make([]TradeOrder, 0, len(in))
	for _, w := range in {
		price, perr := decimal.NewFromString(w.Price)
		size, serr := decimal.NewFromString(w.Size)
		if perr != nil || serr != nil || !price.IsPositive() || !size.IsPositive() || w.Asset < 0 {
			return nil, fmt.Errorf("%w: order needs a positive price and size on a real asset", ErrNotTradeAction)
		}
		o := TradeOrder{Asset: w.Asset, IsBuy: w.IsBuy, Price: price, Size: size, ReduceOnly: w.ReduceOnly}
		limit, trigger := w.OrderType.Limit, w.OrderType.Trigger
		switch {
		case limit != nil && trigger == nil:
			if !slices.Contains(timesInForce, limit.Tif) {
				return nil, fmt.Errorf("%w: unknown time in force %q", ErrNotTradeAction, limit.Tif)
			}
		case trigger != nil && limit == nil:
			px, err := decimal.NewFromString(trigger.TriggerPx)
			if err != nil || !px.IsPositive() || !slices.Contains(triggerKinds, trigger.Tpsl) {
				return nil, fmt.Errorf("%w: trigger needs a positive price and tp or sl", ErrNotTradeAction)
			}
			o.Trigger = &TradeTrigger{IsMarket: trigger.IsMarket, TriggerPx: px, Kind: trigger.Tpsl}
		default:
			return nil, fmt.Errorf("%w: order must be exactly one of limit or trigger", ErrNotTradeAction)
		}
		out = append(out, o)
	}
	return out, nil
}

// readModifies checks the new orders of a modify and names on each the order it replaces, by number or client id.
func readModifies(oids []any, in []orderWire) ([]TradeOrder, error) {
	out, err := readOrders(in)
	if err != nil {
		return nil, err
	}
	for i, oid := range oids {
		switch v := oid.(type) {
		case string:
			if !cloidPattern.MatchString(v) {
				return nil, fmt.Errorf("%w: modify needs an order number or a 16-byte client order id", ErrNotTradeAction)
			}
			out[i].Oid = strings.ToLower(v)
		case int8, int16, int32, int64, uint8, uint16, uint32, uint64:
			n, err := strconv.ParseUint(fmt.Sprint(v), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: modify needs a non-negative order number", ErrNotTradeAction)
			}
			out[i].Oid = strconv.FormatUint(n, 10)
		default:
			return nil, fmt.Errorf("%w: modify needs an order number or a 16-byte client order id", ErrNotTradeAction)
		}
	}
	return out, nil
}

// cloidPattern matches a client order id: 0x and 32 hex digits.
var cloidPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{32}$`)

// strictDecode decodes packed into v, refusing any field v does not name.
func strictDecode(packed []byte, v any) error {
	dec := msgpack.NewDecoder(bytes.NewReader(packed))
	dec.DisallowUnknownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", ErrNotTradeAction, err)
	}
	return nil
}

// checkDistinctKeys walks one msgpack value and refuses maps whose keys are not distinct strings, at any depth.
func checkDistinctKeys(dec *msgpack.Decoder, depth int) error {
	if depth > maxTradeDepth {
		return fmt.Errorf("%w: action nests too deeply", ErrNotTradeAction)
	}
	code, err := dec.PeekCode()
	if err != nil {
		return fmt.Errorf("%w: action is not valid msgpack", ErrNotTradeAction)
	}
	switch {
	case msgpcode.IsFixedMap(code) || code == msgpcode.Map16 || code == msgpcode.Map32:
		n, err := dec.DecodeMapLen()
		if err != nil || (depth == 0 && n < 1) {
			return fmt.Errorf("%w: action is not a msgpack map", ErrNotTradeAction)
		}
		seen := map[string]bool{}
		for range n {
			key, err := dec.DecodeString()
			if err != nil || seen[key] {
				return fmt.Errorf("%w: action keys must be distinct strings", ErrNotTradeAction)
			}
			seen[key] = true
			if err := checkDistinctKeys(dec, depth+1); err != nil {
				return err
			}
		}
	case depth == 0:
		return fmt.Errorf("%w: action is not a msgpack map", ErrNotTradeAction)
	case msgpcode.IsFixedArray(code) || code == msgpcode.Array16 || code == msgpcode.Array32:
		n, err := dec.DecodeArrayLen()
		if err != nil {
			return fmt.Errorf("%w: action is not valid msgpack", ErrNotTradeAction)
		}
		for range n {
			if err := checkDistinctKeys(dec, depth+1); err != nil {
				return err
			}
		}
	default:
		if err := dec.Skip(); err != nil {
			return fmt.Errorf("%w: action is not valid msgpack", ErrNotTradeAction)
		}
	}
	return nil
}
