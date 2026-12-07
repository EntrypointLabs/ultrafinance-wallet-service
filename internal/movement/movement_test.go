// Checks the pieces of package movement that the allocation tests do not reach: matching a ledger update to a
// send, a full batch of stuck movements never blocks the next ones and backs off, a worker whose gate refuses
// leaves the movement untouched, and the list and get routes, which page newest first and hide other apps' rows.

package movement

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// refusingGate refuses every signing request, as a paused app would.
type refusingGate struct{}

// Check always refuses.
func (refusingGate) Check(context.Context, bun.IDB, model.Movement, model.MovementLeg, signing.Party, bool) error {
	return signing.ErrSigningPaused
}

// sendUpdate builds one "send" ledger update; a negative nonce leaves the nonce out.
func sendUpdate(t *testing.T, hash, to, amount string, nonce int64) hyperliquid.LedgerUpdate {
	t.Helper()
	delta := map[string]any{"type": "send", "user": "0xSender", "destination": to, "amount": amount}
	if nonce >= 0 {
		delta["nonce"] = nonce
	}
	raw, err := json.Marshal(delta)
	require.NoError(t, err)
	return hyperliquid.LedgerUpdate{Time: 1, Hash: hash, Delta: raw}
}

// TestFindSend matches by nonce when the update has one, and by destination and amount only when exactly one nonce-less update fits.
func TestFindSend(t *testing.T) {
	oneHalf := model.NewAmount(1_500_000)
	ref, ok, err := findSend([]hyperliquid.LedgerUpdate{sendUpdate(t, "0xH1", "0xAB", "1.5", 7)}, "0xab", oneHalf, 6, 7)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "hl:0xsender:7", ref)
	_, ok, err = findSend([]hyperliquid.LedgerUpdate{sendUpdate(t, "0xH1", "0xab", "1.5", 7)}, "0xab", oneHalf, 6, 8)
	require.NoError(t, err)
	require.False(t, ok)

	ref, ok, err = findSend([]hyperliquid.LedgerUpdate{sendUpdate(t, "0xH2", "0xab", "1.50", -1)}, "0xAB", oneHalf, 6, 9)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "0xh2", ref)
	_, ok, err = findSend([]hyperliquid.LedgerUpdate{sendUpdate(t, "0xH2", "0xab", "1.5", -1)}, "0xcd", oneHalf, 6, 9)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = findSend([]hyperliquid.LedgerUpdate{sendUpdate(t, "0xH2", "0xab", "1.5", -1)}, "0xab", model.NewAmount(1_500_001), 6, 9)
	require.NoError(t, err)
	require.False(t, ok)

	two := []hyperliquid.LedgerUpdate{sendUpdate(t, "0xH3", "0xab", "1.5", -1), sendUpdate(t, "0xH4", "0xab", "1.5", -1)}
	_, ok, err = findSend(two, "0xab", oneHalf, 6, 9)
	require.ErrorIs(t, err, ErrLandedAmbiguous)
	require.False(t, ok)
}

// recordingGate refuses every signing request and records which movements asked.
type recordingGate struct {
	mu   sync.Mutex
	seen map[uuid.UUID]int
}

// Check records the movement and refuses.
func (g *recordingGate) Check(_ context.Context, _ bun.IDB, mv model.Movement, _ model.MovementLeg, _ signing.Party, _ bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen[mv.ID]++
	return signing.ErrSigningPaused
}

// TestStuckMovementsDoNotBlockTheRest refuses every send and checks the next pass reaches the movement behind a full batch of stuck ones, which wait out their back-off.
func TestStuckMovementsDoNotBlockTheRest(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	address := "0x00000000000000000000000000000000000000c1"
	privy := "privy-till"
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "till",
		Address: &address, PrivyWalletID: &privy, Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d1"}
	_, err = d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
	require.NoError(t, err)
	var ids []uuid.UUID
	for _, key := range []string{"a", "b", "c"} {
		m := model.Movement{
			AppID: &app.AppID, CustomerID: &customer.ID, Kind: KindFundCustomer, AssetID: assets.USDCHyperCore,
			Amount: model.NewAmount(5), Route: RouteHyperCoreAction, FromPlatformWalletID: &till.ID, ToVenueAccountID: &va.ID, IdempotencyKey: key,
		}
		_, err := d.Admin.NewInsert().Model(&m).Returning("*").Exec(ctx)
		require.NoError(t, err)
		ids = append(ids, m.ID)
	}

	gate := &recordingGate{seen: map[uuid.UUID]int{}}
	w := NewWorker(d.App.DB, nil, gate, nil, zap.NewNop())
	w.batch = 2
	for range 2 {
		_, err := w.RunOnce(ctx)
		require.NoError(t, err)
	}
	require.Equal(t, 1, gate.seen[ids[0]])
	require.Equal(t, 1, gate.seen[ids[1]])
	require.Equal(t, 1, gate.seen[ids[2]], "the movement behind a full batch of stuck ones gets its turn")

	_, err = w.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, gate.seen[ids[0]], "a movement inside its back-off is not tried again")
	_, err = d.Admin.NewUpdate().Table("work_backoff").Set("next_attempt_at = now() - interval '1 second'").Where("true").Exec(ctx)
	require.NoError(t, err)
	_, err = w.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, gate.seen[ids[0]])
}

// TestRoutesAndRefusedGate lists and reads movements over HTTP and checks a refused gate writes nothing.
func TestRoutesAndRefusedGate(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	other := testdb.App(t, d.Admin)
	customer := testdb.Customer(t, d.Admin, app)
	address := "0x00000000000000000000000000000000000000c1"
	privy := "privy-till"
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "till",
		Address: &address, PrivyWalletID: &privy, Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	va := model.VenueAccount{AppID: app.AppID, CustomerID: customer.ID, Venue: "hyperliquid", AccountAddress: "0x00000000000000000000000000000000000000d1"}
	_, err = d.Admin.NewInsert().Model(&va).Returning("*").Exec(ctx)
	require.NoError(t, err)
	var ids []string
	for _, key := range []string{"a", "b", "c"} {
		m := model.Movement{
			AppID: &app.AppID, CustomerID: &customer.ID, Kind: KindFundCustomer, AssetID: assets.USDCHyperCore,
			Amount: model.NewAmount(5), Route: RouteHyperCoreAction, FromPlatformWalletID: &till.ID, ToVenueAccountID: &va.ID, IdempotencyKey: key,
		}
		_, err := d.Admin.NewInsert().Model(&m).Returning("*").Exec(ctx)
		require.NoError(t, err)
		ids = append(ids, m.ID.String())
	}

	w := NewWorker(d.App.DB, nil, refusingGate{}, nil, zap.NewNop())
	_, err = w.RunOnce(ctx)
	require.NoError(t, err)
	var status string
	require.NoError(t, d.Admin.NewSelect().Model((*model.Movement)(nil)).Column("status").Where("idempotency_key = 'a'").Scan(ctx, &status))
	require.Equal(t, StatusRequested, status)
	legs, err := d.Admin.NewSelect().Model((*model.MovementLeg)(nil)).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, legs)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	appID := app.AppID
	caller := func(*gin.Context) (Caller, error) {
		return Caller{AppID: appID, Actor: audit.Actor{Type: audit.ActorAPIKey}}, nil
	}
	key := kitkey.Row{AppID: appID, Kind: kitkey.KindSecret, Scopes: []string{kitkey.ScopeMovementsRead}}
	Module(caller)(httpapi.Deps{DB: d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}, httpapi.Routes{API: r.Group("/v1", apikey.Attach(apikey.KeyCaller{Key: key}))})
	get := func(url string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		return rec
	}
	rec := get("/v1/movements?limit=2&customer_id=" + customer.ID.String())
	require.Equal(t, http.StatusOK, rec.Code)
	var page httpapi.List[View]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 2)
	require.Equal(t, ids[2], page.Items[0].ID.String())
	require.Equal(t, ids[1], page.Next)
	require.Equal(t, http.StatusOK, get("/v1/movements/"+ids[0]).Code)
	require.Equal(t, http.StatusBadRequest, get("/v1/movements?customer_id=nope").Code)
	appID = other.AppID
	require.Equal(t, http.StatusNotFound, get("/v1/movements/"+ids[0]).Code)
}
