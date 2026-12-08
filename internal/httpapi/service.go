// Internal routes other services call for one business: RequireVendoringApp lets only VENDORING_ISSUER's tokens through,
// answers 404 for an unknown business and saves it with the calling service on the request, so the /v1 handlers serve
// it; RequireAccountLookup also lets ROUTING_ISSUER in. ServiceIdempotencyCaller files retry keys under the business.

package httpapi

import (
	"context"
	"slices"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// ServiceCaller is the business an internal request acts for, the service that sent it, and the route it called.
type ServiceCaller struct {
	AppID   int
	Service string
	Method  string
	Path    string
}

// serviceCallerKey is the context key a ServiceCaller is saved under.
type serviceCallerKey struct{}

// RequireVendoringApp lets only the vendoring service through, for a business that exists, and saves both on the request.
func RequireVendoringApp(d Deps) gin.HandlerFunc {
	return requireServiceApp(d, true, d.Cfg.Vendoring.Issuer)
}

// RequireAccountLookup lets the vendoring or routing service through for a business id and saves both on the request; it
// skips the business check, so an unknown business reads as an unknown account.
func RequireAccountLookup(d Deps) gin.HandlerFunc {
	return requireServiceApp(d, false, d.Cfg.Vendoring.Issuer, d.Cfg.Routing.Issuer)
}

// requireServiceApp lets only tokens from issuers through, checks the business exists when mustExist is set, and saves both on the request.
func requireServiceApp(d Deps, mustExist bool, issuers ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := auth.ClaimsFrom(c)
		if !ok {
			d.Fail(c, auth.ErrUnauthenticated)
			c.Abort()
			return
		}
		if !slices.Contains(issuers, claims.Issuer) {
			d.Fail(c, httperror.Forbidden("this service may not do this"))
			c.Abort()
			return
		}
		appID, err := ParamAppID(c)
		if err == nil && mustExist {
			err = appExists(c.Request.Context(), d, appID)
		}
		if err != nil {
			d.Fail(c, err)
			c.Abort()
			return
		}
		caller := ServiceCaller{AppID: appID, Service: claims.Issuer, Method: c.Request.Method, Path: c.FullPath()}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), serviceCallerKey{}, caller))
		c.Next()
	}
}

// appExists returns a not found error when no business has the id.
func appExists(ctx context.Context, d Deps, appID int) error {
	found, err := d.DB.NewSelect().Model((*model.App)(nil)).Where("app_id = ?", appID).Exists(ctx)
	switch {
	case err != nil:
		return err
	case !found:
		return httperror.NotFound("not found")
	}
	return nil
}

// ServiceCallerFrom returns the business and service RequireVendoringApp or RequireAccountLookup saved on a request's context.
func ServiceCallerFrom(ctx context.Context) (ServiceCaller, bool) {
	s, ok := ctx.Value(serviceCallerKey{}).(ServiceCaller)
	return s, ok
}

// ServiceIdempotencyCaller names the business an internal request acts for, for the kit's retry-key store.
func ServiceIdempotencyCaller(ctx context.Context) (idempotency.Caller, bool) {
	s, ok := ServiceCallerFrom(ctx)
	if !ok {
		return idempotency.Caller{}, false
	}
	return idempotency.Caller{AppID: s.AppID, Method: s.Method, Path: s.Path}, true
}
