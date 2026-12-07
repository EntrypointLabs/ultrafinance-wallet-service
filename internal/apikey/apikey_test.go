// Checks the guard against a real database as the wallet's runtime role: a good secret key gets through with its
// app saved, a wrong secret, a revoked key or a missing token get 401, a live key on a draft app or a key of a
// paused agent get 403, a route needing a scope or a secret key refuses keys without them, and the app's trusted
// networks apply to every key with the key's own list only narrowing them.

package apikey

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// TestGuard checks which keys get through the guard and the scope and secret checks behind it.
func TestGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testdb.New(t)
	app := testdb.App(t, db.Admin)
	user := testdb.ConsoleUser(t, db.Admin)

	r := gin.New()
	api := r.Group("/v1", Guard(db.App, time.Minute, nil))
	api.GET("/treasury", RequireScope(kitkey.ScopeTreasuryRead), func(c *gin.Context) {
		caller, ok := Caller(c.Request.Context())
		require.True(t, ok)
		c.JSON(http.StatusOK, gin.H{"app_id": caller.App.AppID})
	})
	api.POST("/payouts", RequireSecret(), RequireScope(kitkey.ScopePayoutsWrite), func(c *gin.Context) { c.Status(http.StatusOK) })

	good := addKey(t, db.Admin, app, user, "uf_sk_test_aaaaaaaaaaaaaaaa", kitkey.KindSecret, "s1", []string{kitkey.ScopeTreasuryRead})
	require.Equal(t, http.StatusOK, call(r, http.MethodGet, "/v1/treasury", good))
	require.Equal(t, http.StatusForbidden, call(r, http.MethodPost, "/v1/payouts", good))
	require.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/treasury", "uf_sk_test_aaaaaaaaaaaaaaaa.wrong"))
	require.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/treasury", ""))

	touched, err := db.Admin.NewSelect().Table("api_key").Where("key_id = ?", "uf_sk_test_aaaaaaaaaaaaaaaa").Where("last_used_at is not null").Exists(context.Background())
	require.NoError(t, err)
	require.True(t, touched)

	revoked := addKey(t, db.Admin, app, user, "uf_sk_test_bbbbbbbbbbbbbbbb", kitkey.KindSecret, "s2", []string{kitkey.ScopeTreasuryRead})
	_, err = db.Admin.NewUpdate().Table("api_key").Set("revoked_at = now()").Where("key_id = ?", "uf_sk_test_bbbbbbbbbbbbbbbb").Exec(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/treasury", revoked))

	draft := testdb.App(t, db.Admin)
	_, err = db.Admin.NewUpdate().Table("app").Set("status = 'draft'").Where("app_id = ?", draft.AppID).Exec(context.Background())
	require.NoError(t, err)
	live := addKey(t, db.Admin, draft, user, "uf_sk_live_cccccccccccccccc", kitkey.KindSecret, "s3", []string{kitkey.ScopeTreasuryRead})
	require.Equal(t, http.StatusForbidden, call(r, http.MethodGet, "/v1/treasury", live))

	agentID := uuid.Must(uuid.NewV7())
	_, err = db.Admin.ExecContext(context.Background(),
		"insert into agent (app_id, id, name, status, created_by) values (?, ?, 'bot', 'paused', ?)", app.AppID, agentID, user.ID)
	require.NoError(t, err)
	agentKey := addKey(t, db.Admin, app, user, "uf_ak_test_dddddddddddddddd", kitkey.KindAgent, "s4", []string{kitkey.ScopeTreasuryRead}, agentID)
	require.Equal(t, http.StatusForbidden, call(r, http.MethodGet, "/v1/treasury", agentKey))
}

// TestAppAccessList checks that the app's trusted networks apply to every key at once, that a key's own list only
// narrows them, and that each refusal answers ip_not_allowed and is reported once.
func TestAppAccessList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testdb.New(t)
	app := testdb.App(t, db.Admin)
	user := testdb.ConsoleUser(t, db.Admin)
	var reasons []string
	denied := func(_ context.Context, reason, targetType, targetID string) {
		reasons = append(reasons, reason+"|"+targetType+"|"+targetID)
	}
	r := gin.New()
	r.GET("/v1/treasury", Guard(db.App, time.Minute, denied), func(c *gin.Context) { c.Status(http.StatusOK) })
	key := addKey(t, db.Admin, app, user, "uf_sk_test_eeeeeeeeeeeeeeee", kitkey.KindSecret, "s5", []string{kitkey.ScopeTreasuryRead})
	setAppIPs := func(networks string) {
		_, err := db.Admin.NewUpdate().Table("app").Set("allowed_ips = ?::cidr[]", networks).Where("app_id = ?", app.AppID).Exec(context.Background())
		require.NoError(t, err)
	}

	require.Equal(t, http.StatusOK, call(r, http.MethodGet, "/v1/treasury", key))
	setAppIPs("{10.0.0.0/8}")
	w := serve(r, key)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), kitkey.CodeIPNotAllowed)
	require.Equal(t, []string{"ip_not_allowed|api_key|uf_sk_test_eeeeeeeeeeeeeeee"}, reasons)

	setAppIPs("{192.0.2.0/24}")
	require.Equal(t, http.StatusOK, call(r, http.MethodGet, "/v1/treasury", key))
	_, err := db.Admin.NewUpdate().Table("api_key").Set("allowed_ips = '{192.0.2.128/25}'::cidr[]").
		Where("key_id = ?", "uf_sk_test_eeeeeeeeeeeeeeee").Exec(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, call(r, http.MethodGet, "/v1/treasury", key))
	require.Len(t, reasons, 2)
	require.Equal(t, http.StatusUnauthorized, call(r, http.MethodGet, "/v1/treasury", "uf_sk_test_eeeeeeeeeeeeeeee.wrong"))
	require.Len(t, reasons, 2)
}

// serve sends a GET to the treasury route with a bearer token from httptest's default address, 192.0.2.1.
func serve(r http.Handler, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/treasury", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// addKey inserts an API key the way the main service issues one and returns the bearer token for it.
func addKey(t *testing.T, db bun.IDB, app model.App, user model.ConsoleUser, keyID, kind, secret string, scopes []string, agent ...uuid.UUID) string {
	t.Helper()
	row := kitkey.Row{AppID: app.AppID, Kind: kind, KeyID: keyID, SecretHash: kitkey.HashSecret(secret), Label: "test", Scopes: scopes, CreatedBy: user.ID}
	if len(agent) > 0 {
		row.AgentID = &agent[0]
	}
	_, err := db.NewInsert().Model(&row).Exec(context.Background())
	require.NoError(t, err)
	return keyID + "." + secret
}

// call sends a request with the given bearer token and returns the status code.
func call(r http.Handler, method, path, token string) int {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}
