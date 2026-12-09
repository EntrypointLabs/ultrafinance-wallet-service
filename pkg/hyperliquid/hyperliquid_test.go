// Tests the wallet's Hyperliquid client: typed-data hashes and signatures against the official
// SDK's vectors, the /exchange body a signed transfer produces, the account readers, all
// against an httptest server standing in for Hyperliquid, and the trading action checks.

package hyperliquid

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	rhl "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"go.uber.org/zap"
)

// sdkKey is the private key the official Hyperliquid Python SDK uses in its signing tests.
const sdkKey = "0123456789012345678901234567890123456789012345678901234567890123"

// keySigner is a test signer that signs typed data with a private key held in memory.
type keySigner struct{ hex string }

// SignTypedData hashes the typed data the way eth_signTypedData_v4 does and signs it with the test key.
func (k keySigner) SignTypedData(_ context.Context, _ string, payload []byte) ([]byte, error) {
	hash, err := typedDataHash(payload)
	if err != nil {
		return nil, err
	}
	key, err := crypto.HexToECDSA(k.hex)
	if err != nil {
		return nil, err
	}
	return crypto.Sign(hash, key)
}

// typedDataHash returns the EIP-712 digest of a typed-data JSON payload.
func typedDataHash(payload []byte) ([]byte, error) {
	var td apitypes.TypedData
	if err := json.Unmarshal(payload, &td); err != nil {
		return nil, err
	}
	hash, _, err := apitypes.TypedDataAndHash(td)
	return hash, err
}

// fakeHL is a stand-in Hyperliquid server that records /exchange bodies and answers /info from fixtures.
type fakeHL struct {
	mu       sync.Mutex
	exchange []map[string]any
	info     map[string]string
	reply    string
}

// ServeHTTP records the request and returns the canned reply for its path and type.
func (f *fakeHL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/exchange" {
		f.exchange = append(f.exchange, body)
		_, _ = io.WriteString(w, f.reply)
		return
	}
	kind, _ := body["type"].(string)
	if dex, _ := body["dex"].(string); dex != "" {
		kind += ":" + dex
	}
	_, _ = io.WriteString(w, f.info[kind])
}

// newTestClient builds a client against a fake server; mainnet picks which host list the server's host is put in.
func newTestClient(t *testing.T, f *fakeHL, mainnet bool) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	host := strings.Split(strings.TrimPrefix(srv.URL, "https://"), ":")[0]
	cfg := Config{
		APIURL: srv.URL, MainnetHosts: []string{"api.hyperliquid.xyz"}, TestnetHosts: []string{host},
		MaxSlippage: 0.03, MaxResponseBytes: 1 << 20, CandleInterval: "1m", CandleLookback: time.Hour,
	}
	if mainnet {
		cfg.MainnetHosts, cfg.TestnetHosts = []string{host}, []string{"api.hyperliquid-testnet.xyz"}
	}
	c, err := New(cfg, venue.HTTP{Base: srv.Client().Transport, Timeout: 5 * time.Second}, keySigner{hex: sdkKey}, zap.NewNop())
	require.NoError(t, err)
	return c
}

// TestHyperliquid covers signing, submission and the account readers.
func TestHyperliquid(t *testing.T) {
	ctx := context.Background()
	key, err := crypto.HexToECDSA(sdkKey)
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey).Hex()
	const dest = "0x5e9ee1089755c3435139848e47e6635505d5a13a"
	const nonce int64 = 1687816341423

	t.Run("usdSend matches the SDK signature vector", func(t *testing.T) {
		c := newTestClient(t, &fakeHL{}, false)
		a, err := c.UsdSend(sender, dest, "1", nonce)
		require.NoError(t, err)
		sig, err := c.Sign(ctx, a)
		require.NoError(t, err)
		assert.Equal(t, "0x637b37dd731507cdd24f46532ca8ba6eec616952c56218baeff04144e4a77073", sig.R)
		assert.Equal(t, "0x11a6a24900e6e314136d2592e2f8d502cd89b7c15b198e1bee043c9589f9fad7", sig.S)
		assert.Equal(t, 27, sig.V)
	})

	t.Run("every action signs typed data that recovers the sender", func(t *testing.T) {
		for _, mainnet := range []bool{false, true} {
			c := newTestClient(t, &fakeHL{}, mainnet)
			actions := []func() (Action, error){
				func() (Action, error) { return c.UsdSend(sender, dest, "1.5", nonce) },
				func() (Action, error) {
					return c.SpotSend(sender, dest, "USDC:0xeb62eee3685fc4c43992febcd9e75443", "2", nonce)
				},
				func() (Action, error) { return c.Withdraw(sender, dest, "3", nonce) },
				func() (Action, error) {
					return c.SendAsset(SendAssetRequest{From: sender, Destination: dest, SourceDex: "", DestinationDex: "spot", Token: "USDC:0xeb62eee3685fc4c43992febcd9e75443", Amount: "4", Nonce: nonce})
				},
			}
			for _, build := range actions {
				a, err := build()
				require.NoError(t, err)
				payload, err := a.TypedData()
				require.NoError(t, err)
				hash, err := typedDataHash(payload)
				require.NoError(t, err)
				raw, err := keySigner{hex: sdkKey}.SignTypedData(ctx, sender, payload)
				require.NoError(t, err)
				pub, err := crypto.SigToPub(hash, raw)
				require.NoError(t, err)
				assert.Equal(t, common.HexToAddress(sender), crypto.PubkeyToAddress(*pub))
				var td apitypes.TypedData
				require.NoError(t, json.Unmarshal(payload, &td))
				assert.True(t, strings.HasPrefix(td.PrimaryType, "HyperliquidTransaction:"))
				assert.Equal(t, "HyperliquidSignTransaction", td.Domain.Name)
				wantChain := map[bool]string{true: "Mainnet", false: "Testnet"}[mainnet]
				assert.Equal(t, wantChain, td.Message["hyperliquidChain"])
			}
		}
	})

	t.Run("sendToEvmWithData signs Circle's field list for EVM and Solana recipients", func(t *testing.T) {
		c := newTestClient(t, &fakeHL{}, true)
		reqs := []SendToEvmRequest{
			{From: sender, Amount: "10", SourceDex: SourceDexPerp, Recipient: "0x5E9EE1089755C3435139848E47E6635505D5A13A", Encoding: EncodingHex, DestinationDomain: 6, GasLimit: 200000, Nonce: nonce},
			{From: sender, Amount: "10", SourceDex: SourceDexSpot, Recipient: "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", Encoding: EncodingBase58, DestinationDomain: 5, GasLimit: 200000, HookData: "0x636374702d666f7277617264", Nonce: nonce},
		}
		for _, r := range reqs {
			a, err := c.SendToEvmWithData(r)
			require.NoError(t, err)
			payload, err := a.TypedData()
			require.NoError(t, err)
			hash, err := typedDataHash(payload)
			require.NoError(t, err)
			raw, err := keySigner{hex: sdkKey}.SignTypedData(ctx, sender, payload)
			require.NoError(t, err)
			pub, err := crypto.SigToPub(hash, raw)
			require.NoError(t, err)
			assert.Equal(t, common.HexToAddress(sender), crypto.PubkeyToAddress(*pub))
			var td apitypes.TypedData
			require.NoError(t, json.Unmarshal(payload, &td))
			assert.Equal(t, "HyperliquidTransaction:SendToEvmWithData", td.PrimaryType)
			names := make([]string, 0, len(td.Types[td.PrimaryType]))
			for _, f := range td.Types[td.PrimaryType] {
				names = append(names, f.Name+":"+f.Type)
			}
			assert.Equal(t, []string{
				"hyperliquidChain:string", "token:string", "amount:string", "sourceDex:string", "destinationRecipient:string",
				"addressEncoding:string", "destinationChainId:uint32", "gasLimit:uint64", "data:bytes", "nonce:uint64",
			}, names)
			body := a.Body()
			assert.Equal(t, "sendToEvmWithData", body["type"])
			assert.Equal(t, r.Encoding, body["addressEncoding"])
		}
		a, err := c.SendToEvmWithData(reqs[0])
		require.NoError(t, err)
		assert.Equal(t, "0x5e9ee1089755c3435139848e47e6635505d5a13a", a.Body()["destinationRecipient"])
		assert.Equal(t, "0x", a.Body()["data"])
	})

	t.Run("sendToEvmWithData refuses bad recipients, dex, gas and hook data", func(t *testing.T) {
		c := newTestClient(t, &fakeHL{}, false)
		good := SendToEvmRequest{From: sender, Amount: "1", Recipient: dest, Encoding: EncodingHex, DestinationDomain: 6, GasLimit: 1, Nonce: nonce}
		bad := []func(r SendToEvmRequest) SendToEvmRequest{
			func(r SendToEvmRequest) SendToEvmRequest { r.Encoding = EncodingBase58; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.Encoding = "utf8"; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.Recipient = "nope"; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.SourceDex = "margin"; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.GasLimit = 0; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.HookData = "zz"; return r },
			func(r SendToEvmRequest) SendToEvmRequest { r.Amount = "0"; return r },
		}
		for _, mutate := range bad {
			_, err := c.SendToEvmWithData(mutate(good))
			assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		}
	})

	t.Run("submit posts the action, nonce and signature", func(t *testing.T) {
		f := &fakeHL{reply: `{"status":"ok","response":{"type":"default"}}`}
		c := newTestClient(t, f, false)
		a, err := c.UsdSend(sender, dest, "1", nonce)
		require.NoError(t, err)
		require.NoError(t, c.SignAndSubmit(ctx, a))
		require.Len(t, f.exchange, 1)
		body := f.exchange[0]
		assert.EqualValues(t, nonce, body["nonce"])
		action := body["action"].(map[string]any)
		assert.Equal(t, "usdSend", action["type"])
		assert.Equal(t, TestnetSignatureChain, action["signatureChainId"])
		assert.Equal(t, dest, action["destination"])
		assert.EqualValues(t, nonce, action["time"])
		assert.Contains(t, body["signature"], "r")
	})

	t.Run("a refused action is ErrRejected", func(t *testing.T) {
		c := newTestClient(t, &fakeHL{reply: `{"status":"err","response":"Insufficient balance"}`}, false)
		a, err := c.UsdSend(sender, dest, "1", nonce)
		require.NoError(t, err)
		err = c.SignAndSubmit(ctx, a)
		require.ErrorIs(t, err, venue.ErrRejected)
		assert.Contains(t, err.Error(), "Insufficient balance")
	})

	t.Run("bad inputs are refused before signing", func(t *testing.T) {
		c := newTestClient(t, &fakeHL{}, false)
		for _, amount := range []string{"", "0", "-1", "1e3", "1.", ".5", "abc"} {
			_, err := c.UsdSend(sender, dest, amount, nonce)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, amount)
		}
		_, err := c.UsdSend(sender, "nope", "1", nonce)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.UsdSend(sender, dest, "1", 0)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.SpotSend(sender, dest, "", "1", nonce)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	t.Run("readers decode Hyperliquid's records with stable external refs", func(t *testing.T) {
		f := &fakeHL{info: map[string]string{
			"userRole":                    `{"role":"missing"}`,
			"userFillsByTime":             `[{"coin":"ETH","px":"3000","sz":"0.1","side":"A","time":1700000000000,"startPosition":"0.1","dir":"Close Long","closedPnl":"12.5","hash":"0xabc","oid":1,"crossed":true,"fee":"0.3","feeToken":"USDC","tid":99}]`,
			"userFunding":                 `[{"time":1700000000000,"hash":"0x0000000000000000000000000000000000000000000000000000000000000000","delta":{"type":"funding","coin":"ETH","usdc":"-0.01","szi":"0.1","fundingRate":"0.0000125"}}]`,
			"userNonFundingLedgerUpdates": `[{"time":1700000000000,"hash":"0xdef","delta":{"type":"send","usdc":"5"}}]`,
		}}
		c := newTestClient(t, f, false)
		exists, err := c.AccountExists(ctx, dest)
		require.NoError(t, err)
		assert.False(t, exists)
		fills, err := c.Fills(ctx, dest, time.UnixMilli(0), time.Time{})
		require.NoError(t, err)
		require.Len(t, fills, 1)
		assert.Equal(t, "12.5", fills[0].ClosedPnl)
		assert.Equal(t, "hl:fill:99", fills[0].ExternalRef())
		funding, err := c.FundingPayments(ctx, dest, time.UnixMilli(0), time.Time{})
		require.NoError(t, err)
		assert.Equal(t, "hl:funding:1700000000000:ETH", funding[0].ExternalRef())
		updates, err := c.LedgerUpdates(ctx, dest, time.UnixMilli(0), time.Time{})
		require.NoError(t, err)
		assert.Equal(t, "send", updates[0].Type())
		assert.Equal(t, "hl:ledger:0xdef:send", updates[0].ExternalRef())
	})
}

// testLimit is a limit order's time in force.
type testLimit struct {
	Tif string `msgpack:"tif"`
}

// testTrigger is a trigger order's firing price and kind.
type testTrigger struct {
	IsMarket  bool   `msgpack:"isMarket"`
	TriggerPx string `msgpack:"triggerPx"`
	Tpsl      string `msgpack:"tpsl"`
}

// testOrderType is exactly one of a limit or a trigger.
type testOrderType struct {
	Limit   *testLimit   `msgpack:"limit,omitempty"`
	Trigger *testTrigger `msgpack:"trigger,omitempty"`
}

// testWire is one order in the shape Hyperliquid reads it.
type testWire struct {
	Asset      int           `msgpack:"a"`
	IsBuy      bool          `msgpack:"b"`
	Price      string        `msgpack:"p"`
	Size       string        `msgpack:"s"`
	ReduceOnly bool          `msgpack:"r"`
	OrderType  testOrderType `msgpack:"t"`
	Cloid      string        `msgpack:"c,omitempty"`
}

// testOrder is an order action packed the way the routing service packs its actions.
type testOrder struct {
	Type     string     `msgpack:"type"`
	Orders   []testWire `msgpack:"orders"`
	Grouping string     `msgpack:"grouping"`
}

// gtcBuy is a resting limit buy of size 1 at price on asset.
func gtcBuy(asset int, price string) testWire {
	return testWire{Asset: asset, IsBuy: true, Price: price, Size: "1", OrderType: testOrderType{Limit: &testLimit{Tif: "Gtc"}}}
}

// validTrade packs a well-formed action of each trading type.
func validTrade(t *testing.T, typ string) []byte {
	t.Helper()
	switch typ {
	case "order":
		return packed(t, testOrder{Type: "order", Orders: []testWire{gtcBuy(1, "100")}, Grouping: "na"})
	case "modify":
		return packed(t, map[string]any{"type": "modify", "oid": 7, "order": gtcBuy(1, "100")})
	case "batchModify":
		return packed(t, map[string]any{"type": "batchModify", "modifies": []map[string]any{{"oid": 7, "order": gtcBuy(1, "100")}}})
	case "cancel":
		return packed(t, map[string]any{"type": "cancel", "cancels": []map[string]any{{"a": 1, "o": 7}}})
	case "cancelByCloid":
		return packed(t, map[string]any{"type": "cancelByCloid", "cancels": []map[string]any{{"asset": 1, "cloid": "0x01"}}})
	case "updateLeverage":
		return packed(t, map[string]any{"type": "updateLeverage", "asset": 1, "isCross": true, "leverage": 5})
	}
	return packed(t, map[string]any{"type": typ})
}

// packed encodes v with msgpack the way Hyperliquid hashes actions.
func packed(t *testing.T, v any) []byte {
	t.Helper()
	b, err := rhl.PackAction(v)
	require.NoError(t, err)
	return b
}

// msgpackRaw embeds already packed bytes as one value inside a larger packed value.
func msgpackRaw(b []byte) msgpack.RawMessage {
	return msgpack.RawMessage(b)
}

// rawMap packs a msgpack map from key and value pairs in the order given, repeated keys included.
func rawMap(t *testing.T, pairs ...string) []byte {
	t.Helper()
	var buf strings.Builder
	enc := msgpack.NewEncoder(&buf)
	require.NoError(t, enc.EncodeMapLen(len(pairs)/2))
	for _, p := range pairs {
		require.NoError(t, enc.EncodeString(p))
	}
	return []byte(buf.String())
}

// TestTradeAction checks only trading actions are accepted and that the message signed is Hyperliquid's Agent message for them.
func TestTradeAction(t *testing.T) {
	now := time.UnixMilli(1_750_000_000_000)
	nonce := now.UnixMilli()
	for _, mainnet := range []bool{false, true} {
		c := newTestClient(t, &fakeHL{}, mainnet)
		order := validTrade(t, "order")
		got, err := c.TradeAction(order, nonce, now)
		require.NoError(t, err)
		hash := rhl.PackedActionHash(order, "", nonce)
		want, err := rhl.PhantomAgentTypedData(hash, mainnet)
		require.NoError(t, err)
		assert.Equal(t, "order", got.Type)
		assert.Equal(t, hexutil.Encode(hash), got.ConnectionID)
		assert.JSONEq(t, string(want), string(got.TypedData))
		var td apitypes.TypedData
		require.NoError(t, json.Unmarshal(got.TypedData, &td))
		assert.Equal(t, "Agent", td.PrimaryType)
		assert.Equal(t, "Exchange", td.Domain.Name)
		assert.EqualValues(t, 1337, (*big.Int)(td.Domain.ChainId).Int64())
		source := map[bool]string{true: "a", false: "b"}[mainnet]
		assert.Equal(t, source, td.Message["source"])
	}

	c := newTestClient(t, &fakeHL{}, false)
	for _, typ := range TradeActionTypes {
		_, err := c.TradeAction(validTrade(t, typ), nonce, now)
		assert.NoError(t, err, typ)
	}
	got, err := c.TradeAction(packed(t, testOrder{Type: "order", Grouping: "normalTpsl", Orders: []testWire{gtcBuy(3, "101.5"), {Asset: 1, Price: "95", Size: "1", ReduceOnly: true, OrderType: testOrderType{Trigger: &testTrigger{IsMarket: true, TriggerPx: "96", Tpsl: "sl"}}}}}), nonce, now)
	require.NoError(t, err)
	require.Len(t, got.Orders, 2)
	assert.Equal(t, 3, got.Orders[0].Asset)
	assert.True(t, got.Orders[0].Price.Equal(decimal.RequireFromString("101.5")))
	assert.Nil(t, got.Orders[0].Trigger)
	require.NotNil(t, got.Orders[1].Trigger)
	assert.Equal(t, "sl", got.Orders[1].Trigger.Kind)
	assert.True(t, got.Orders[1].ReduceOnly)
	lev, err := c.TradeAction(validTrade(t, "updateLeverage"), nonce, now)
	require.NoError(t, err)
	assert.Equal(t, &TradeLeverage{Asset: 1, IsCross: true, Leverage: 5}, lev.Leverage)
	mod, err := c.TradeAction(validTrade(t, "modify"), nonce, now)
	require.NoError(t, err)
	assert.Equal(t, "7", mod.Orders[0].Oid, "a modify names the order it replaces")
	cloid := "0x000102030405060708090A0B0C0D0E0F"
	batch, err := c.TradeAction(packed(t, map[string]any{"type": "batchModify", "modifies": []map[string]any{{"oid": cloid, "order": gtcBuy(1, "100")}}}), nonce, now)
	require.NoError(t, err)
	assert.Equal(t, strings.ToLower(cloid), batch.Orders[0].Oid)

	withOrder := func(w testWire) []byte {
		return packed(t, testOrder{Type: "order", Orders: []testWire{w}, Grouping: "na"})
	}
	bothKinds := gtcBuy(1, "100")
	bothKinds.OrderType.Trigger = &testTrigger{TriggerPx: "1", Tpsl: "tp"}
	zeroSize := gtcBuy(1, "100")
	zeroSize.Size = "0"
	badTif := gtcBuy(1, "100")
	badTif.OrderType.Limit.Tif = "Forever"
	refused := map[string][]byte{
		"withdraw":              validTrade(t, "withdraw3"),
		"usdSend":               validTrade(t, "usdSend"),
		"vault transfer":        validTrade(t, "vaultTransfer"),
		"sub-account move":      validTrade(t, "subAccountTransfer"),
		"approve agent":         validTrade(t, "approveAgent"),
		"no type":               rawMap(t, "grouping", "na"),
		"repeated type key":     rawMap(t, "type", "order", "type", "withdraw3"),
		"trailing bytes":        append(validTrade(t, "order"), 0xc0),
		"not a map":             packed(t, []string{"order"}),
		"empty":                 {},
		"too large":             make([]byte, maxTradeActionBytes+1),
		"builder fee":           packed(t, map[string]any{"type": "order", "orders": []testWire{gtcBuy(1, "100")}, "grouping": "na", "builder": map[string]any{"b": "0x01", "f": 100}}),
		"unknown order field":   packed(t, map[string]any{"type": "order", "orders": []map[string]any{{"a": 1, "b": true, "p": "1", "s": "1", "r": false, "t": map[string]any{"limit": map[string]any{"tif": "Gtc"}}, "x": 1}}, "grouping": "na"}),
		"repeated nested key":   packed(t, map[string]any{"type": "order", "orders": []any{msgpackRaw(rawMap(t, "p", "1", "p", "2"))}, "grouping": "na"}),
		"limit and trigger":     withOrder(bothKinds),
		"zero size":             withOrder(zeroSize),
		"unknown time in force": withOrder(badTif),
		"unknown grouping":      packed(t, testOrder{Type: "order", Orders: []testWire{gtcBuy(1, "100")}, Grouping: "all"}),
		"no orders":             packed(t, testOrder{Type: "order", Grouping: "na"}),
		"zero leverage":         packed(t, map[string]any{"type": "updateLeverage", "asset": 1, "isCross": true, "leverage": 0}),
		"modify of a bad cloid": packed(t, map[string]any{"type": "modify", "oid": "0x01", "order": gtcBuy(1, "100")}),
		"modify of no order":    packed(t, map[string]any{"type": "modify", "oid": -1, "order": gtcBuy(1, "100")}),
	}
	for name, action := range refused {
		_, err := c.TradeAction(action, nonce, now)
		assert.ErrorIs(t, err, ErrNotTradeAction, name)
	}
	for _, n := range []int64{0, now.Add(-49 * time.Hour).UnixMilli(), now.Add(25 * time.Hour).UnixMilli()} {
		_, err := c.TradeAction(validTrade(t, "order"), n, now)
		assert.ErrorIs(t, err, ErrBadTradeNonce)
	}
}

// TestPerpMarkets checks perpetuals come back in asset order with their mid, or mark when no mid, builder exchanges
// are listed by index and their perpetuals numbered from 100000 + index * 10000, and an account's leverage on a coin is read.
func TestPerpMarkets(t *testing.T) {
	f := &fakeHL{info: map[string]string{
		"metaAndAssetCtxs":     `[{"universe":[{"name":"BTC","maxLeverage":40},{"name":"OLD","maxLeverage":3,"isDelisted":true}]},[{"midPx":"100.5","markPx":"100"},{"midPx":null,"markPx":"2"}]]`,
		"activeAssetData":      `{"user":"0x1","coin":"BTC","leverage":{"type":"cross","value":7}}`,
		"perpDexs":             `[null,{"name":"xyz","fullName":"XYZ"},null,{"name":"flx"}]`,
		"metaAndAssetCtxs:flx": `[{"universe":[{"name":"flx:GOLD","maxLeverage":10},{"name":"flx:TSLA","maxLeverage":5}]},[{"midPx":"1","markPx":"1"},{"midPx":"400","markPx":"401"}]]`,
	}}
	c := newTestClient(t, f, false)
	dexes, err := c.PerpDexs(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []PerpDex{{Index: 0}, {Index: 1, Name: "xyz"}, {Index: 3, Name: "flx"}}, dexes)
	builder, err := c.PerpMarkets(context.Background(), dexes[2])
	require.NoError(t, err)
	require.Len(t, builder, 2)
	assert.Equal(t, PerpMarket{Asset: 130_001, Name: "flx:TSLA", MaxLeverage: 5, Mid: decimal.NewFromInt(400)}, builder[1])
	assert.Equal(t, 3, PerpDexIndex(builder[1].Asset))
	assert.Equal(t, 0, PerpDexIndex(SpotAssetOffset+5))
	markets, err := c.PerpMarkets(context.Background(), PerpDex{})
	require.NoError(t, err)
	require.Len(t, markets, 2)
	assert.Equal(t, "BTC", markets[0].Name)
	assert.Equal(t, 40, markets[0].MaxLeverage)
	assert.True(t, markets[0].Mid.Equal(decimal.RequireFromString("100.5")))
	assert.True(t, markets[1].Delisted)
	assert.True(t, markets[1].Mid.Equal(decimal.NewFromInt(2)))
	lev, err := c.ActiveLeverage(context.Background(), "0x1", "BTC")
	require.NoError(t, err)
	assert.Equal(t, 7, lev)
	f.info["activeAssetData"] = `{}`
	_, err = c.ActiveLeverage(context.Background(), "0x1", "BTC")
	require.Error(t, err)
}

// TestOrderStatus checks an account's order is read with its market, side and size left, and an unknown one comes back not open.
func TestOrderStatus(t *testing.T) {
	f := &fakeHL{info: map[string]string{
		"orderStatus": `{"status":"order","order":{"order":{"coin":"BTC","side":"B","limitPx":"100","sz":"0.4","oid":7,"origSz":"1"},"status":"open","statusTimestamp":1}}`,
	}}
	c := newTestClient(t, f, false)
	got, err := c.OrderStatus(context.Background(), "0x1", "7")
	require.NoError(t, err)
	assert.Equal(t, RestingOrder{Coin: "BTC", IsBuy: true, Size: decimal.RequireFromString("0.4"), Open: true}, got)
	f.info["orderStatus"] = `{"status":"unknownOid"}`
	got, err = c.OrderStatus(context.Background(), "0x1", "8")
	require.NoError(t, err)
	assert.False(t, got.Open)
}

// TestBuilderFee checks the builder field an order may carry, the approval a customer signs, the claim the builder signs and the readers.
func TestBuilderFee(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_750_000_000_000)
	nonce := now.UnixMilli()
	f := &fakeHL{info: map[string]string{}, reply: `{"status":"ok","response":{"type":"default"}}`}
	c := newTestClient(t, f, false)
	builder := "0x5e9ee1089755c3435139848e47e6635505d5a13a"
	order := func(b any) []byte {
		return packed(t, map[string]any{"type": "order", "orders": []testWire{gtcBuy(0, "100")}, "grouping": "na", "builder": b})
	}

	got, err := c.TradeAction(order(map[string]any{"b": builder, "f": 50}), nonce, now)
	require.NoError(t, err)
	require.Equal(t, &TradeBuilderFee{Address: builder, Fee: 50}, got.Builder)
	got, err = c.TradeAction(validTrade(t, "order"), nonce, now)
	require.NoError(t, err)
	require.Nil(t, got.Builder)
	for name, b := range map[string]any{
		"upper case":   map[string]any{"b": "0x" + strings.ToUpper(builder[2:]), "f": 10},
		"not hex":      map[string]any{"b": "0xnope", "f": 10},
		"zero fee":     map[string]any{"b": builder, "f": 0},
		"above perps":  map[string]any{"b": builder, "f": MaxBuilderFeeTenthBps + 1},
		"extra field":  map[string]any{"b": builder, "f": 10, "s": "x"},
		"not a struct": "x",
	} {
		_, err := c.TradeAction(order(b), nonce, now)
		require.ErrorIs(t, err, ErrNotTradeAction, name)
	}

	assert.Equal(t, "0.1%", FeeRatePercent(100))
	assert.Equal(t, "0.05%", FeeRatePercent(50))
	assert.Equal(t, "0.001%", FeeRatePercent(1))
	a, err := c.ApproveBuilderFee(builder, strings.ToUpper(builder[:2])+builder[2:], 100, nonce)
	require.NoError(t, err)
	td, err := a.TypedData()
	require.NoError(t, err)
	var typed apitypes.TypedData
	require.NoError(t, json.Unmarshal(td, &typed))
	assert.Equal(t, "HyperliquidTransaction:ApproveBuilderFee", typed.PrimaryType)
	assert.Equal(t, "0.1%", typed.Message["maxFeeRate"])
	assert.Equal(t, builder, typed.Message["builder"])
	assert.Equal(t, "Testnet", typed.Message["hyperliquidChain"])
	_, err = c.ApproveBuilderFee(builder, "nope", 100, nonce)
	require.Error(t, err)
	_, err = c.ApproveBuilderFee(builder, builder, 101, nonce)
	require.Error(t, err)

	claim, err := c.ClaimRewards(builder, nonce)
	require.NoError(t, err)
	hash := rhl.PackedActionHash(packed(t, map[string]any{"type": "claimRewards"}), "", nonce)
	assert.Equal(t, hexutil.Encode(hash), claim.ConnectionID)
	want, err := rhl.PhantomAgentTypedData(hash, false)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(claim.TypedData))
	sig, err := keySigner{hex: sdkKey}.SignTypedData(ctx, builder, claim.TypedData)
	require.NoError(t, err)
	split, err := SplitSignature(sig)
	require.NoError(t, err)
	require.NoError(t, c.SubmitL1(ctx, claim, split))
	require.Len(t, f.exchange, 1)
	assert.Equal(t, map[string]any{"type": "claimRewards"}, f.exchange[0]["action"])
	assert.EqualValues(t, nonce, f.exchange[0]["nonce"])
	assert.Contains(t, f.exchange[0], "vaultAddress")
	_, err = c.ClaimRewards("nope", nonce)
	require.Error(t, err)

	f.info["maxBuilderFee"] = `40`
	have, err := c.MaxBuilderFee(ctx, builder, builder)
	require.NoError(t, err)
	assert.Equal(t, 40, have)
	f.info["referral"] = `{"unclaimedRewards":"12.5"}`
	rewards, err := c.UnclaimedRewards(ctx, builder)
	require.NoError(t, err)
	assert.Equal(t, "12.5", rewards)
	f.info["referral"] = `{}`
	rewards, err = c.UnclaimedRewards(ctx, builder)
	require.NoError(t, err)
	assert.Equal(t, "0", rewards)
}
