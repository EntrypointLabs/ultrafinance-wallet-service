// Checks the wiring that decides who may call what: /v1 refuses publishable and unscoped keys and test keys on every write, /admin/v1 inactive staff,
// the vendoring routes other services (routing reaches only the account lookup), unknown businesses and writes without
// wallet:write or a retry key; callers share no retry answer; the login check refuses unsafe roles; every changing route
// is audited or has a reviewed reason. Needs POSTGRES_TEST_DSN.

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/payout"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// testConfig returns the server settings the router and retry-key check need in tests.
func testConfig() config.Config {
	return config.Config{
		Server: config.Server{
			RateLimitRPS: 10000, RateLimitBurst: 10000, RequestTimeout: 5 * time.Second, MaxBodyBytes: 1 << 20,
			IdempotencyTTL: time.Hour, IdempotencyLock: time.Minute,
		},
		Secrets:   config.Secrets{IdempotencyKey: "test-hmac-key"},
		Vendoring: config.Vendoring{Issuer: "ultrafinance-vendoring-service"},
		Routing:   config.Routing{Issuer: "ultrafinance-routing-service"},
	}
}

// TestVendoringPayoutDestinations checks vendoring alone adds and removes a business's payout destinations, with
// wallet:write and a retry key, that a replay changes nothing, and that each change is audited as vendoring.
func TestVendoringPayoutDestinations(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	testdb.Seed(t, d.Admin)
	biz := testdb.App(t, d.Admin)
	user := testdb.ConsoleUser(t, d.Admin)
	signers, verifier := testdb.ServiceSigners(t, "ultrafinance-vendoring-service", "ultrafinance-routing-service")
	vendoring, routing := signers[0], signers[1]
	e := routerWith(t, d, httpapi.Guards{Service: gin.HandlersChain{auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead)}})
	send := func(from *auth.Signer, method, path, key, body string, scopes ...string) *httptest.ResponseRecorder {
		token, err := from.ServiceTokenWithScopes("wallet", scopes...)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}
	rw := []string{httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite}
	base := "/internal/v1/apps/" + strconv.Itoa(biz.AppID) + "/payout-destinations"
	body := `{"kind":"usdc","label":"Ops","chain_id":"` + testdb.ChainBase + `","address":"0xABCDEF0000000000000000000000000000000001","requested_by":"` + user.ID.String() + `"}`
	require.Equal(t, http.StatusForbidden, send(routing, http.MethodPost, base, "d1", body, rw...).Code, "routing may not add destinations")
	require.Equal(t, http.StatusForbidden, send(vendoring, http.MethodPost, base, "d1", body, httpapi.ScopeInternalRead).Code, "adding needs wallet:write")
	require.Equal(t, http.StatusBadRequest, send(vendoring, http.MethodPost, base, "", body, rw...).Code, "adding needs a retry key")
	require.Equal(t, http.StatusBadRequest, send(vendoring, http.MethodPost, base, "d0", `{"kind":"usdc","label":"Ops"}`, rw...).Code, "adding needs requested_by")
	require.Equal(t, http.StatusNotFound, send(vendoring, http.MethodPost, "/internal/v1/apps/999999999/payout-destinations", "d1", body, rw...).Code)
	stranger := strings.Replace(body, user.ID.String(), uuid.NewString(), 1)
	require.Equal(t, http.StatusUnprocessableEntity, send(vendoring, http.MethodPost, base, "d3", stranger, rw...).Code, "requested_by must be a console user")
	created := send(vendoring, http.MethodPost, base, "d1", body, rw...)
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	replay := send(vendoring, http.MethodPost, base, "d1", body, rw...)
	require.Equal(t, created.Code, replay.Code)
	require.JSONEq(t, created.Body.String(), replay.Body.String())
	again := send(vendoring, http.MethodPost, base, "d2", body, rw...)
	require.Equal(t, http.StatusOK, again.Code, "the live destination is found, not made twice")
	var dest payout.DestinationView
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &dest))
	require.Equal(t, "0xabcdef0000000000000000000000000000000001", *dest.Address)
	one := base + "/" + dest.ID.String()
	require.Equal(t, http.StatusForbidden, send(routing, http.MethodDelete, one, "r1", "", rw...).Code, "routing may not remove destinations")
	require.Equal(t, http.StatusBadRequest, send(vendoring, http.MethodDelete, one, "", "", rw...).Code, "removing needs a retry key")
	for _, key := range []string{"r1", "r1", "r2"} {
		w := send(vendoring, http.MethodDelete, one, key, "", rw...)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var removed payout.DestinationView
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &removed))
		require.Equal(t, "removed", removed.Status)
	}
	var actions []string
	err := d.Admin.NewSelect().Table("audit_event").Column("action").
		Where("scope_type = 'app'").Where("scope_id = ?", biz.AppID).
		Where("actor_type = 'system'").Where("actor_id = 'ultrafinance-vendoring-service'").
		Where("action LIKE 'payout_destination.%'").Order("seq").Scan(ctx, &actions)
	require.NoError(t, err)
	require.Equal(t, []string{"payout_destination.create", "payout_destination.remove"}, actions)
}

// staffSigner starts a key server and returns a signer for staff tokens and a verifier that trusts it.
func staffSigner(t *testing.T) (*auth.Signer, *auth.Verifier) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	signer, err := auth.NewSigner("staff-auth", base64.StdEncoding.EncodeToString(seed), "k1", auth.WithUserTokens("staff", 0, "wallet"))
	require.NoError(t, err)
	keys := httptest.NewServer(signer.JWKSHandler())
	t.Cleanup(keys.Close)
	fetcher, err := auth.NewJWKSFetcher(auth.Issuer{Name: "staff", JWKSURL: keys.URL + auth.JWKSPath, Kind: auth.User})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fetcher.Close() })
	require.NoError(t, fetcher.FetchOnStartup(context.Background()))
	return signer, auth.NewVerifier(fetcher)
}

// router builds the real wallet routes with the given key check in place of the API key lookup.
func router(t *testing.T, d testdb.DB, check gin.HandlerFunc, verifier *auth.Verifier) *gin.Engine {
	t.Helper()
	return routerWith(t, d, httpapi.Guards{APIKey: keyGuards(check), Staff: gin.HandlersChain{auth.RequireUserJWT(verifier, "wallet")}})
}

// routerWith builds the real wallet routes behind the given guards.
func routerWith(t *testing.T, d testdb.DB, guards httpapi.Guards) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	a := &app{cfg: testConfig(), log: zap.NewNop(), db: pools{app: d.App, platform: d.Platform, recon: d.Reconciler}}
	a.payouts = payout.NewService(d.App.DB, zap.NewNop(), nil, nil, nil, nil)
	a.provision = provisioning.NewService(d.App.DB, nil, nil, provisioning.Options{})
	e := gin.New()
	httpapi.Register(e, httpapi.Deps{DB: d.App, Log: zap.NewNop(), Cfg: a.cfg, Errors: httpapi.NewErrorMapper()}, guards, "{}", a.modules()...)
	return e
}

// TestVendoringRoutes checks only the vendoring service may use its business routes, and how they read, write and replay.
func TestVendoringRoutes(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	biz := testdb.App(t, d.Admin)
	signers, verifier := testdb.ServiceSigners(t, "ultrafinance-vendoring-service", "ultrafinance-routing-service")
	signer, routing := signers[0], signers[1]
	e := routerWith(t, d, httpapi.Guards{Service: gin.HandlersChain{auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead)}})
	sendAs := func(from *auth.Signer, method, path, key string, scopes ...string) *httptest.ResponseRecorder {
		token, err := from.ServiceTokenWithScopes("wallet", scopes...)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}
	send := func(method, path, key string, scopes ...string) *httptest.ResponseRecorder {
		return sendAs(signer, method, path, key, scopes...)
	}
	base := "/internal/v1/apps/" + strconv.Itoa(biz.AppID)
	reward := base + "/referral-rewards/" + uuid.NewString()
	for _, path := range []string{"/payouts", "/payout-destinations", "/referral-rewards", "/treasury"} {
		w := sendAs(routing, http.MethodGet, base+path, "", httpapi.ScopeInternalRead)
		require.Equal(t, http.StatusForbidden, w.Code, "routing with wallet:read may not read %s", path)
	}
	for _, path := range []string{reward + "/cancel", reward + "/paid"} {
		w := sendAs(routing, http.MethodPost, path, "r1", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite)
		require.Equal(t, http.StatusForbidden, w.Code, "routing with wallet:write may not write %s", path)
	}
	lookup := sendAs(routing, http.MethodGet, "/internal/v1/solana/accounts/"+sol.NewWallet().PublicKey().String(), "", httpapi.ScopeInternalRead, httpapi.ScopeSolanaSign)
	require.Equal(t, http.StatusNotFound, lookup.Code, "routing's own routes are unchanged")
	owner := sendAs(routing, http.MethodGet, base+"/accounts/"+sol.NewWallet().PublicKey().String(), "", httpapi.ScopeInternalRead)
	require.Equal(t, http.StatusNotFound, owner.Code, "routing may use the account lookup")
	require.Contains(t, owner.Body.String(), `"account_not_found"`)
	for _, path := range []string{"/payouts", "/payout-destinations", "/referral-rewards?status=pending&limit=10"} {
		w := send(http.MethodGet, base+path, "", httpapi.ScopeInternalRead)
		require.Equal(t, http.StatusOK, w.Code, path)
		require.JSONEq(t, `{"items":[]}`, w.Body.String(), path)
	}
	w := send(http.MethodGet, base+"/treasury", "", httpapi.ScopeInternalRead)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"balances"`)
	window := "?from=2026-11-01T00:00:00Z&to=2026-12-01T00:00:00Z"
	for _, path := range []string{"/open-interest", "/liquidations", "/cohorts", "/cohorts" + window + "&period=month"} {
		if !strings.Contains(path, "?") {
			path += window
		}
		require.Equal(t, http.StatusForbidden, sendAs(routing, http.MethodGet, base+path, "", httpapi.ScopeInternalRead).Code, "routing may not read %s", path)
		w := send(http.MethodGet, base+path, "", httpapi.ScopeInternalRead)
		require.Equal(t, http.StatusOK, w.Code, path)
	}
	require.Equal(t, http.StatusBadRequest, send(http.MethodGet, base+"/cohorts"+window+"&period=year", "", httpapi.ScopeInternalRead).Code)
	require.Equal(t, http.StatusBadRequest, send(http.MethodGet, base+"/liquidations?from=2026-11-01T00:00:00Z", "", httpapi.ScopeInternalRead).Code)
	require.Equal(t, http.StatusBadRequest, send(http.MethodGet, base+"/referral-rewards?customer_id=nope", "", httpapi.ScopeInternalRead).Code)
	require.Equal(t, http.StatusNotFound, send(http.MethodGet, "/internal/v1/apps/999999999/payouts", "", httpapi.ScopeInternalRead).Code)
	require.Equal(t, http.StatusUnauthorized, call(e, http.MethodGet, base+"/payouts", ""))

	cancel := base + "/referral-rewards/" + uuid.NewString() + "/cancel"
	require.Equal(t, http.StatusForbidden, send(http.MethodPost, cancel, "k1", httpapi.ScopeInternalRead).Code, "writes need wallet:write")
	require.Equal(t, http.StatusBadRequest, send(http.MethodPost, cancel, "", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite).Code, "writes need a retry key")
	require.Equal(t, http.StatusNotFound, send(http.MethodPost, "/internal/v1/apps/999999999/referral-rewards/"+uuid.NewString()+"/paid", "k1", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite).Code)
	first := send(http.MethodPost, cancel, "k1", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite)
	require.Equal(t, http.StatusNotFound, first.Code, "another business's or an unknown reward")
	again := send(http.MethodPost, cancel, "k1", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite)
	require.Equal(t, first.Code, again.Code)
	n, err := d.Admin.NewSelect().Table("idempotency_record").Where("app_id = ?", biz.AppID).Where("api_key_id is null").Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the retry key is kept under the business, with no API key")
}

// concrete fills every path parameter of a route pattern with a usable value.
func concrete(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		switch {
		case p == ":app_id":
			parts[i] = "1"
		case strings.HasPrefix(p, ":"):
			parts[i] = uuid.NewString()
		}
	}
	return strings.Join(parts, "/")
}

// call sends one request with an optional bearer token and returns the status.
func call(e *gin.Engine, method, path, token string) int {
	return send(e, method, path, token).Code
}

// send sends one request with an optional bearer token and returns the recorded answer.
func send(e *gin.Engine, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	return w
}

// TestEveryRouteIsGuarded walks every registered route and checks the key and staff refusals hold on each one, including that a test key may not write while a live key gets past that check.
func TestEveryRouteIsGuarded(t *testing.T) {
	d := testdb.New(t)
	signer, verifier := staffSigner(t)
	biz := testdb.App(t, d.Admin)

	publishable := apikey.KeyCaller{App: biz, Key: kitkey.Row{AppID: biz.AppID, Kind: kitkey.KindPublishable, Scopes: kitkey.Scopes}}
	unscoped := apikey.KeyCaller{App: biz, Key: kitkey.Row{AppID: biz.AppID, Kind: kitkey.KindSecret}}
	pub := router(t, d, apikey.Attach(publishable), verifier)
	bare := router(t, d, apikey.Attach(unscoped), verifier)
	tester := router(t, d, apikey.Attach(apikey.KeyCaller{App: biz, Key: kitkey.Row{AppID: biz.AppID, Kind: kitkey.KindSecret, KeyID: "uf_sk_test_abcdefghijklmnop", Scopes: kitkey.Scopes}}), verifier)
	liveKey := router(t, d, apikey.Attach(apikey.KeyCaller{App: biz, Key: kitkey.Row{AppID: biz.AppID, Kind: kitkey.KindSecret, KeyID: "uf_sk_live_abcdefghijklmnop", Scopes: kitkey.Scopes}}), verifier)

	disabled := testdb.PlatformUser(t, d.Admin, httpapi.StaffAdmin)
	_, err := d.Admin.ExecContext(context.Background(), "update platform_user set status = 'disabled' where id = ?", disabled.ID)
	require.NoError(t, err)
	strangerToken, err := signer.UserToken(uuid.NewString(), nil)
	require.NoError(t, err)
	disabledToken, err := signer.UserToken(disabled.ID.String(), nil)
	require.NoError(t, err)

	var v1, admin, writes int
	for _, r := range pub.Routes() {
		path := concrete(r.Path)
		switch {
		case strings.HasPrefix(r.Path, "/v1/"):
			v1++
			require.Equal(t, http.StatusForbidden, call(pub, r.Method, path, ""), "publishable key reached %s %s", r.Method, r.Path)
			require.Equal(t, http.StatusForbidden, call(bare, r.Method, path, ""), "key without scope reached %s %s", r.Method, r.Path)
			if r.Method != http.MethodGet {
				writes++
				want := kitkey.CodeTestKeyReadOnly
				if strings.HasPrefix(r.Path, "/v1/payout-destinations") {
					want = payout.CodeDestinationConsoleOnly
				}
				refused := send(tester, r.Method, path, "")
				require.Equal(t, http.StatusForbidden, refused.Code, "test key reached %s %s", r.Method, r.Path)
				require.Contains(t, refused.Body.String(), want, "%s %s", r.Method, r.Path)
				require.NotContains(t, send(liveKey, r.Method, path, "").Body.String(), kitkey.CodeTestKeyReadOnly, "live key refused on %s %s", r.Method, r.Path)
			}
		case strings.HasPrefix(r.Path, "/admin/v1/"):
			admin++
			require.Equal(t, http.StatusForbidden, call(pub, r.Method, path, strangerToken), "stranger reached %s %s", r.Method, r.Path)
			require.Equal(t, http.StatusForbidden, call(pub, r.Method, path, disabledToken), "disabled staff reached %s %s", r.Method, r.Path)
		}
	}
	require.Positive(t, v1)
	require.Equal(t, 8, writes, "the /v1 writes: allocations, deallocations, deposit addresses, payouts, two payout destination routes and two reward routes")
	require.Positive(t, admin)

	engineer := testdb.PlatformUser(t, d.Admin, httpapi.StaffEngineer)
	engineerToken, err := signer.UserToken(engineer.ID.String(), nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, call(pub, http.MethodPost, concrete("/admin/v1/apps/:app_id/payouts/:id/cancel"), engineerToken))
	require.Equal(t, http.StatusForbidden, call(pub, http.MethodPost, "/admin/v1/builder/sweeps", engineerToken), "only an admin sweeps the builder")
}

// apiKeyRow stores a secret API key for app and returns it.
func apiKeyRow(t *testing.T, d testdb.DB, app model.App, creator model.ConsoleUser) kitkey.Row {
	t.Helper()
	row := kitkey.Row{
		AppID: app.AppID, ID: uuid.New(), Kind: kitkey.KindSecret, KeyID: "uf_sk_test_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		SecretHash: []byte("hash"), Label: "test", Scopes: kitkey.Scopes, CreatedBy: creator.ID,
	}
	_, err := d.Admin.NewInsert().Model(&row).Exec(context.Background())
	require.NoError(t, err)
	return row
}

// TestRetryKeysArePerAPIKey checks that two keys of one app sending the same retry key and body each run the write.
func TestRetryKeysArePerAPIKey(t *testing.T) {
	d := testdb.New(t)
	gin.SetMode(gin.TestMode)
	biz := testdb.App(t, d.Admin)
	creator := testdb.ConsoleUser(t, d.Admin)
	first, second := apiKeyRow(t, d, biz, creator), apiKeyRow(t, d, biz, creator)

	a := &app{cfg: testConfig(), log: zap.NewNop(), db: pools{app: d.App}}
	runs := 0
	e := gin.New()
	e.POST("/v1/x/:key", func(c *gin.Context) {
		key := first
		if c.Param("key") == "2" {
			key = second
		}
		apikey.Attach(apikey.KeyCaller{App: biz, Key: key, Method: c.Request.Method, Path: "/v1/x"})(c)
	}, a.idempotent(), func(c *gin.Context) {
		runs++
		c.JSON(http.StatusCreated, map[string]int{"run": runs})
	})
	send := func(which string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/x/"+which, strings.NewReader(`{"a":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "same-key")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Code
	}
	require.Equal(t, http.StatusCreated, send("1"))
	require.Equal(t, http.StatusCreated, send("1"))
	require.Equal(t, 1, runs)
	require.Equal(t, http.StatusCreated, send("2"))
	require.Equal(t, 2, runs)
}

// TestRuntimeRoleCheck lets a plain uf_app login start and refuses a superuser and a uf_platform member.
func TestRuntimeRoleCheck(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	require.NoError(t, checkRuntimeRole(ctx, d.App.DB))
	require.ErrorIs(t, checkRuntimeRole(ctx, d.Admin.DB), errUnsafeRuntimeRole)
	require.ErrorIs(t, checkRuntimeRole(ctx, d.Platform.DB), errUnsafeRuntimeRole)
}

// audited names the audit event each changing route writes; a name ending in * is built in code from that prefix.
var audited = map[string]string{
	"DELETE /internal/v1/apps/:app_id/payout-destinations/:id":              "payout_destination.remove",
	"POST /admin/v1/accounting-periods":                                     "ledger.period_opened",
	"POST /admin/v1/accounting-periods/:id/close":                           "ledger.period_*",
	"POST /admin/v1/apps/:app_id/payouts/:id/cancel":                        "payout.cancel",
	"POST /admin/v1/builder/sweeps":                                         "builder_fee.sweep_requested",
	"POST /admin/v1/ledger/accounts/:id/status":                             "ledger.account_status",
	"POST /admin/v1/ledger/equity-contributions":                            "ledger.equity_contribution",
	"POST /admin/v1/ledger/reserve-withdrawals":                             "ledger.reserve_withdrawal",
	"POST /admin/v1/ledger/transactions/:id/reverse":                        "ledger.reversal",
	"POST /admin/v1/platform/reserves":                                      "platform_wallet.reserve_created",
	"POST /admin/v1/platform/reserves/:wallet_id/activate":                  "platform_wallet.reserve_activated",
	"POST /admin/v1/platform/reserves/:wallet_id/signers":                   "platform_wallet.signer_added",
	"POST /admin/v1/platform/reserves/:wallet_id/signers/:signer_id/remove": "platform_wallet.signer_removed",
	"POST /admin/v1/platform/reserves/:wallet_id/signers/:signer_id/swap":   "platform_wallet.signer_swap_proposed",
	"POST /admin/v1/platform/reserves/:wallet_id/signers/sync":              "platform_wallet.signers_synced",
	"POST /admin/v1/platform/spending-limits":                               "spending_limit.proposed",
	"POST /admin/v1/platform/spending-limits/:limit_id/revoke":              "spending_limit.revoked",
	"POST /admin/v1/platform/spending-limits/:limit_id/sync":                "spending_limit.synced",
	"POST /admin/v1/platform/wallets":                                       "platform_wallet.created",
	"POST /admin/v1/platform/wallets/:wallet_id/pause":                      "platform_wallet.*",
	"POST /admin/v1/platform/wallets/:wallet_id/policy":                     "platform_wallet.policy_applied",
	"POST /admin/v1/platform/wallets/:wallet_id/resume":                     "platform_wallet.*",
	"POST /admin/v1/reconciliation/results/:id/resolve":                     "ledger.reconciliation_adjustment",
	"POST /admin/v1/reserve-proposals/:id/abandon":                          "reserve.proposal_abandoned",
	"POST /admin/v1/reserve-proposals/:id/execution":                        "reserve.execution_recorded",
	"POST /admin/v1/reserve-proposals/:id/prepare":                          "reserve.proposal_prepared",
	"POST /admin/v1/reserve-proposals/:id/signatures":                       "reserve.signature_added",
	"POST /admin/v1/unattributed/:id/claim":                                 "ledger.unattributed_claim",
	"POST /admin/v1/unattributed/:id/return":                                "ledger.unattributed_return_requested",
	"POST /admin/v1/unattributed/:id/return/retry":                          "ledger.unattributed_return_retried",
	"POST /v1/customers/:id/allocations":                                    "allocation.create",
	"POST /v1/customers/:id/deallocations":                                  "deallocation.create",
	"POST /internal/v1/apps/:app_id/payout-destinations":                    "payout_destination.create",
	"PUT /internal/v1/apps/:app_id/payout-approval-policy":                  "payout_approval_policy.saved",
	"POST /internal/v1/apps/:app_id/payouts/:id/approve":                    "payout.approved",
	"POST /internal/v1/apps/:app_id/payouts/:id/reject":                     "payout.rejected",
	"POST /v1/payouts":                                                "payout.create",
	"POST /internal/v1/apps/:app_id/payouts":                          "payout.create",
	"POST /internal/v1/apps/:app_id/deposit-addresses":                "deposit_address.created",
	"POST /v1/referral-rewards/:id/cancel":                            "referral.reward_cancelled",
	"POST /internal/v1/apps/:app_id/referral-rewards/:id/cancel":      "referral.reward_cancelled",
	"POST /internal/v1/apps/:app_id/copy-fees/accruals":               "copy_fee.accrued",
	"POST /internal/v1/apps/:app_id/copy-fees/settlements":            "copy_fee.settled",
	"POST /internal/v1/apps/:app_id/referral-rewards/:id/paid":        "referral.reward_marked_paid",
	"POST /v1/referral-rewards/:id/paid":                              "referral.reward_marked_paid",
	"POST /v1/treasury/deposit-addresses":                             "deposit_address.created",
	"PUT /admin/v1/apps/:app_id/trading-limits":                       "trading_limits.set",
	"PUT /admin/v1/platform/wallets/:wallet_id/float-rules/:asset_id": "till_float_rule.set",
}

// unaudited names each changing route that writes no audit event, with the reason that was reviewed.
var unaudited = map[string]string{
	"DELETE /v1/payout-destinations/:id": "always refused with 403 destination_console_only; destinations are removed through vendoring's audited internal route",
	"POST /v1/payout-destinations":       "always refused with 403 destination_console_only; destinations are added through vendoring's audited internal route",
	"POST /admin/v1/reconciliation/runs": "compares the ledger with the chain and stores the result as a reconciliation_run row; nothing is moved, and resolving a result is audited",
	"POST /webhooks/fiat/:provider":      "a provider callback checked by its signature, not a person; the transfer changes it causes are audited as fiat_transfer.* and deposit.credited by the system actor",
}

// signatureRecorded names each changing route whose record is the append-only signature_record table instead of an audit event.
var signatureRecorded = map[string]bool{
	"POST /internal/v1/apps/:app_id/customers/:id/hyperliquid/sign": true,
	"POST /internal/v1/apps/:app_id/customers/:id/solana/sign":      true,
}

// source returns every non-test Go file of the service joined together.
func source(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir("../../internal", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		b.Write(data)
		return err
	})
	require.NoError(t, err)
	return b.String()
}

// TestEveryWriteIsAudited checks that each changing route is audited with a real action, kept in the signature record, or listed with a reason, and nothing listed is stale.
func TestEveryWriteIsAudited(t *testing.T) {
	d := testdb.New(t)
	_, verifier := staffSigner(t)
	e := router(t, d, func(c *gin.Context) { c.Next() }, verifier)
	a := &app{cfg: testConfig(), log: zap.NewNop()}
	a.mountWebhooks(e)
	code := source(t)
	seen := map[string]bool{}
	var missing []string
	for _, r := range e.Routes() {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			continue
		}
		route := r.Method + " " + r.Path
		seen[route] = true
		action, ok := audited[route]
		reason, skipped := unaudited[route]
		switch {
		case ok && skipped, (ok || skipped) && signatureRecorded[route]:
			t.Errorf("%s is listed more than once", route)
		case signatureRecorded[route]:
			require.Contains(t, code, `bun:"table:signature_record`, "%s names a signature record the code never writes", route)
		case strings.HasSuffix(action, "*"):
			require.Contains(t, code, `"`+strings.TrimSuffix(action, "*")+`"+`, "%s names an action the code never writes", route)
		case ok:
			require.Contains(t, code, `"`+action+`"`, "%s names an action the code never writes", route)
		case skipped:
			require.NotEmpty(t, strings.TrimSpace(reason), route)
		default:
			missing = append(missing, route)
		}
	}
	sort.Strings(missing)
	require.Empty(t, missing, "changing routes with no audit event and no reviewed reason")
	for route := range audited {
		require.True(t, seen[route], "audited route %s no longer exists", route)
	}
	for route := range unaudited {
		require.True(t, seen[route], "unaudited route %s no longer exists", route)
	}
	for route := range signatureRecorded {
		require.True(t, seen[route], "signature recorded route %s no longer exists", route)
	}
}

// TestRoutesCarryTheClient checks that a route added after Register sees the caller's address, user agent and device id.
func TestRoutesCarryTheClient(t *testing.T) {
	d := testdb.New(t)
	_, verifier := staffSigner(t)
	e := router(t, d, func(c *gin.Context) { c.Next() }, verifier)
	var got audit.Client
	e.POST("/probe", func(c *gin.Context) { got = audit.ClientFrom(c.Request.Context()) })
	req := httptest.NewRequest(http.MethodPost, "/probe", nil)
	req.RemoteAddr = "203.0.113.7:4000"
	req.Header.Set("User-Agent", "routing/1.0")
	req.Header.Set(middleware.DeviceIDHeader, "device-1")
	e.ServeHTTP(httptest.NewRecorder(), req)
	require.Equal(t, audit.Client{IP: "203.0.113.7", UserAgent: "routing/1.0", DeviceID: "device-1"}, got)
}
