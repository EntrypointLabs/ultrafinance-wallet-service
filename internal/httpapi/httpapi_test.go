// Checks the shared web plumbing: ledger refusals map to the agreed statuses, the body limit refuses large bodies,
// a group's guard runs before any module handler, and staff routes go by the stored platform_user row (on a real
// database, skipped without POSTGRES_TEST_DSN) rather than by the token alone. Rate limits counted in Postgres, as
// they are while the business Redis is down, hold across replicas under the runtime role.

package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// TestLedgerErrorsMapToStatuses checks the status each ledger refusal becomes.
func TestLedgerErrorsMapToStatuses(t *testing.T) {
	m := NewErrorMapper()
	require.Equal(t, http.StatusPaymentRequired, m.Map(ledger.ErrInsufficientFunds).Status)
	require.Equal(t, http.StatusConflict, m.Map(ledger.ErrKeyReused).Status)
	require.Equal(t, http.StatusForbidden, m.Map(ledger.ErrStaffOnly).Status)
	require.Equal(t, http.StatusUnprocessableEntity, m.Map(ledger.ErrRefused).Status)
}

// TestCustomerIDs checks the repeated customer_id query reads into ids and refuses none, a bad id or too many.
func TestCustomerIDs(t *testing.T) {
	read := func(query string) ([]uuid.UUID, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		return CustomerIDs(c)
	}
	a, b := uuid.New(), uuid.New()
	ids, err := read("customer_id=" + a.String() + "&customer_id=" + b.String())
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{a, b}, ids)
	_, err = read("")
	require.Error(t, err)
	_, err = read("customer_id=nope")
	require.Error(t, err)
	_, err = read(strings.Repeat("customer_id="+a.String()+"&", MaxLimit+1))
	require.Error(t, err)
}

// TestGuardRunsFirst checks that a refusing guard stops the request before the module's handler.
func TestGuardRunsFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	cfg := config.Config{Server: config.Server{RateLimitRPS: 100, RateLimitBurst: 100, RequestTimeout: 1e9, MaxBodyBytes: 8}}
	deny := func(c *gin.Context) { c.AbortWithStatus(http.StatusUnauthorized) }
	reached := false
	Register(e, Deps{Log: zap.NewNop(), Cfg: cfg, Errors: NewErrorMapper()}, Guards{APIKey: gin.HandlersChain{deny}}, "{}", func(_ Deps, r Routes) {
		r.API.POST("/x", func(c *gin.Context) { reached = true })
		r.Internal.POST("/x", func(c *gin.Context) {
			var v map[string]any
			if err := Bind(c, &v); err != nil {
				c.Status(http.StatusRequestEntityTooLarge)
			}
		})
	})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/x", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.False(t, reached)
	w = httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/v1/x", strings.NewReader(`{"a":"0123456789"}`)))
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
}

// TestRequireStaffChecksStoredRole lets an active admin through by sign-in subject, such as a Stytch member id, and refuses other roles, disabled staff, strangers and a sub that is only the row id.
func TestRequireStaffChecksStoredRole(t *testing.T) {
	d := testdb.New(t)
	gin.SetMode(gin.TestMode)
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

	e := gin.New()
	deps := Deps{DB: d.App, Log: zap.NewNop(), Errors: NewErrorMapper()}
	e.POST("/x", auth.RequireUserJWT(auth.NewVerifier(fetcher), "wallet"), RequireStaff(deps, StaffAdmin), func(c *gin.Context) {
		user, ok := StaffFrom(c)
		require.True(t, ok)
		c.String(http.StatusOK, user.Role)
	})
	call := func(subject string) int {
		token, err := signer.UserToken(subject, nil)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w.Code
	}

	admin := testdb.PlatformUser(t, d.Admin, StaffAdmin)
	engineer := testdb.PlatformUser(t, d.Admin, StaffEngineer)
	disabled := testdb.PlatformUser(t, d.Admin, StaffAdmin)
	_, err = d.Admin.ExecContext(context.Background(), "update platform_user set status = 'disabled' where id = ?", disabled.ID)
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, call(admin.ID.String()))
	require.Equal(t, http.StatusForbidden, call(engineer.ID.String()))
	require.Equal(t, http.StatusForbidden, call(disabled.ID.String()))
	require.Equal(t, http.StatusForbidden, call("not-a-uuid"))

	member := model.PlatformUser{ID: uuid.Must(uuid.NewV7()), Subject: "member-live-fde03dd1-fff7-4b3c-9b31-ead3fbc224de", Email: "sso-staff@example.com", FullName: "SSO Staff", Role: StaffAdmin}
	_, err = d.Admin.NewInsert().Model(&member).Exec(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, call(member.Subject))
	require.Equal(t, http.StatusForbidden, call(member.ID.String()))
}

// TestProbes checks that health and ready name the network after pinging the database, and live answers on its own.
func TestProbes(t *testing.T) {
	d := testdb.New(t)
	gin.SetMode(gin.TestMode)
	e := gin.New()
	cfg := config.Config{
		Server:     config.Server{RateLimitRPS: 100, RateLimitBurst: 100, RequestTimeout: 1e9, MaxBodyBytes: 1024},
		Deployment: config.Deployment{Network: config.NetworkTestnet},
	}
	Register(e, Deps{DB: d.App, Log: zap.NewNop(), Cfg: cfg, Errors: NewErrorMapper()}, Guards{}, "{}")
	for _, path := range []string{HealthPath, ReadyPath} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code, path)
		require.JSONEq(t, `{"status":"ok","network":"testnet"}`, w.Body.String(), path)
	}
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, LivePath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"status":"ok"}`, w.Body.String())
}

// TestReadinessFailsWhenDrainingOrDatabaseDown shows readiness turning red on shutdown and on a dead database while live stays green.
func TestReadinessFailsWhenDrainingOrDatabaseDown(t *testing.T) {
	d := testdb.New(t)
	gin.SetMode(gin.TestMode)
	cfg := config.Config{
		Server:     config.Server{RateLimitRPS: 100, RateLimitBurst: 100, RequestTimeout: 1e9, MaxBodyBytes: 1024},
		Deployment: config.Deployment{Network: config.NetworkTestnet},
	}
	probe := func(db *postgres.DB, draining bool, path string) int {
		var flag atomic.Bool
		flag.Store(draining)
		e := gin.New()
		Register(e, Deps{DB: db, Log: zap.NewNop(), Cfg: cfg, Errors: NewErrorMapper(), Draining: &flag}, Guards{}, "{}")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}
	require.Equal(t, http.StatusOK, probe(d.App, false, ReadyPath))
	require.Equal(t, http.StatusServiceUnavailable, probe(d.App, true, ReadyPath))
	require.Equal(t, http.StatusOK, probe(d.App, true, LivePath))
	dead := &postgres.DB{DB: bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN("postgres://nobody@127.0.0.1:1/none?sslmode=disable"))), pgdialect.New())}
	t.Cleanup(func() { _ = dead.Close() })
	require.Equal(t, http.StatusServiceUnavailable, probe(dead, false, ReadyPath))
	require.Equal(t, http.StatusOK, probe(dead, false, LivePath))
}

// TestRateLimitsHoldInPostgres runs two replicas whose limits are counted in Postgres as the uf_app role, and checks
// they share one allowance per address instead of each letting its own burst through.
func TestRateLimitsHoldInPostgres(t *testing.T) {
	d := testdb.New(t)
	gin.SetMode(gin.TestMode)
	cfg := config.Config{
		Server:     config.Server{RateLimitRPS: 0.001, RateLimitBurst: 2, RequestTimeout: 1e9, MaxBodyBytes: 1024},
		Deployment: config.Deployment{Network: config.NetworkTestnet},
	}
	replica := func() *gin.Engine {
		e := gin.New()
		Register(e, Deps{DB: d.App, Log: zap.NewNop(), Cfg: cfg, Errors: NewErrorMapper(), Rates: counter.New(nil, d.App.DB, "wallet:", nil)}, Guards{}, "{}")
		return e
	}
	replicas := []*gin.Engine{replica(), replica()}
	codes := []int{}
	for i := range 4 {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, HealthPath, nil)
		req.Header.Set("X-Real-IP", "9.9.9.9")
		replicas[i%2].ServeHTTP(w, req)
		codes = append(codes, w.Code)
	}
	require.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests, http.StatusTooManyRequests}, codes)
}
