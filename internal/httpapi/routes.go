// Package httpapi builds one router per kind of caller and hands them to each domain package. Every request has its
// client saved for the audit trail; every group applies an address rate limit, lockout, a timeout and a body limit,
// then its guard and a per-caller rate limit, shared by every replica. It also serves the probes, the API reference and
// its public keys.
package httpapi

import (
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/EntrypointLabs/ultrafinance-kit/abuse"
	"github.com/EntrypointLabs/ultrafinance-kit/apidocs"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
)

// These are the names of the strict limits on sensitive routes; routes sharing a name share an allowance.
const (
	LimitPayout    = "payout"
	LimitStaffSign = "staff_sign"
)

// These are the scopes another backend service must hold to call the internal routes; hyperliquid:sign and
// solana:sign, which have a customer's wallet sign trades, are given to the routing service alone.
const (
	ScopeInternalRead    = "wallet:read"
	ScopeInternalWrite   = "wallet:write"
	ScopeHyperliquidSign = "hyperliquid:sign"
	ScopeSolanaSign      = "solana:sign"
)

// Deps holds what every part of the service needs: the database, logging, settings, error mapping and its public keys.
type Deps struct {
	DB       *postgres.DB
	Log      *zap.Logger
	Cfg      config.Config
	Errors   *httperror.Mapper
	Draining *atomic.Bool
	Rates    middleware.RateLimitStore
	Shield   *abuse.Shield
	JWKS     http.Handler
}

// Fail logs the error and sends the matching error reply.
func (d Deps) Fail(c *gin.Context, err error) {
	d.Errors.Handle(c, err, d.Log)
}

// Guards holds the sign-in checks for each kind of caller.
type Guards struct {
	APIKey  gin.HandlersChain
	Staff   gin.HandlersChain
	Service gin.HandlersChain
}

// Routes holds one router per kind of caller, each already behind the right sign-in checks.
type Routes struct {
	API      gin.IRouter
	Admin    gin.IRouter
	Internal gin.IRouter
}

// RequireServiceScope lets an internal request through only if its service token also holds scope.
func RequireServiceScope(d Deps, scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := auth.ClaimsFrom(c)
		if !ok || !claims.HasScope(scope) {
			d.Fail(c, httperror.Forbidden("this service may not do this"))
			c.Abort()
			return
		}
		c.Next()
	}
}

// RateLimit returns the server's rate limit keyed by key, or by client address when key is nil, shared by every replica through the shield's store.
func (d Deps) RateLimit(key func(*gin.Context) string) gin.HandlerFunc {
	name := "api"
	if key == nil {
		name = "api:ip"
	}
	return d.shield().Limit(name, d.Cfg.Server.RateLimitRPS, d.Cfg.Server.RateLimitBurst, key)
}

// Strict returns a sensitive route's tighter limits by address and by caller under name, clipped so appending never touches another route.
func (d Deps) Strict(name string) gin.HandlersChain {
	return slices.Clip(d.shield().Strict(name, callerKey))
}

// shield returns the abuse protections, or ones built from Deps alone when none were given.
func (d Deps) shield() *abuse.Shield {
	if d.Shield != nil {
		return d.Shield
	}
	return abuse.New(abuse.Config{Log: d.Log, Rates: d.Rates})
}

// callerKey names the signed-in caller for its rate limit: the API key, the staff member or the calling service.
func callerKey(c *gin.Context) string {
	if k, ok := apikey.Caller(c.Request.Context()); ok {
		return "key:" + k.Key.ID.String()
	}
	if claims, ok := auth.ClaimsFrom(c); ok {
		return "token:" + claims.Issuer + ":" + claims.Subject
	}
	return "ip:" + c.ClientIP()
}

// Module is one part of the service that adds its routes.
type Module func(Deps, Routes)

// Register adds the health check, the API reference pages for spec and every module's routes to the router.
func Register(r gin.IRouter, d Deps, g Guards, spec string, modules ...Module) {
	d.Shield = d.shield()
	r.Use(middleware.ClientInfo())
	limit := d.RateLimit(nil)
	perCaller := d.RateLimit(callerKey)
	r.GET(HealthPath, limit, health(d))
	r.GET(ReadyPath, limit, health(d))
	r.GET(LivePath, live)
	if d.JWKS != nil {
		r.GET(auth.JWKSPath, limit, gin.WrapH(d.JWKS))
	}
	apidocs.Register(r, DocsTitle, spec, limit)
	common := gin.HandlersChain{limit, d.Shield.Lockout(), Timeout(d.Cfg.Server.RequestTimeout), BodyLimit(d.Cfg.Server.MaxBodyBytes)}
	routes := Routes{
		API:      r.Group("/v1", append(append(common, g.APIKey...), perCaller)...),
		Admin:    r.Group("/admin/v1", append(append(common, g.Staff...), RequireStaff(d), perCaller)...),
		Internal: r.Group("/internal/v1", append(append(common, g.Service...), perCaller)...),
	}
	for _, module := range modules {
		module(d, routes)
	}
}

// live replies that the process is running, without touching the database.
// @Summary Liveness probe
// @Description Answers 200 while the process runs. Does not check the database. Public.
// @Tags health
// @Produce json
// @Success 200 {object} map[string]string
// @Router /livez [get]
func live(c *gin.Context) {
	c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// health replies that the service and its database are up, "degraded" while the business Redis is down, and names the chain network it runs on.
// @Summary Health check
// @Description Pings the database and names the chain network. Answers status "degraded" while the business Redis is down and Postgres counts rate limits in its place. Public; rate limited per client IP.
// @Tags health
// @Produce json
// @Success 200 {object} map[string]string
// @Failure 503 {object} httperror.Response
// @Router /healthz [get]
// @Router /readyz [get]
func health(d Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if d.Draining != nil && d.Draining.Load() {
			d.Fail(c, httperror.New(http.StatusServiceUnavailable, "draining", "shutting down"))
			return
		}
		if err := d.DB.Health(c.Request.Context()); err != nil {
			d.Fail(c, httperror.New(http.StatusServiceUnavailable, "unavailable", "database unavailable").Wrap(err))
			return
		}
		status := "ok"
		if counter.IsDegraded(d.Rates) {
			status = "degraded"
		}
		c.JSON(http.StatusOK, map[string]string{"status": status, "network": d.Cfg.Deployment.Network})
	}
}
