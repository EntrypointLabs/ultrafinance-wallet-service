// Package apikey is the Gin guard for business API keys: it checks the key through the kit's shared verifier, answers
// 401 or 403 when the key cannot be used, and saves the key and its app on the request for handlers, scope checks and
// the retry-key store. Writes also need a live key: test keys may read but never change anything.
package apikey

import (
	"context"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// callerKey is the private key under which the caller is saved on a request.
type callerKey struct{}

// KeyCaller is the API key a business used, the app it belongs to and the route it called.
type KeyCaller struct {
	App    model.App
	Key    kitkey.Row
	Method string
	Path   string
}

// Denied records that a key was refused for where its request came from; the kit's abuse shield's Denied fits it.
type Denied func(ctx context.Context, reason, targetType, targetID string)

// Guard returns the check that lets a request through only with a usable API key; denied, when set, records each
// refusal for an address or website not on the app's or key's list.
func Guard(db bun.IDB, lastUsedEvery time.Duration, denied Denied) gin.HandlerFunc {
	verifier := kitkey.NewVerifier(db, lastUsedEvery)
	return func(c *gin.Context) {
		req, ok := kitkey.FromHTTP(c.Request, c.ClientIP())
		if !ok {
			httperror.Write(c, httperror.Unauthorized("unauthorized"))
			return
		}
		var app model.App
		key, err := verifier.Verify(c.Request.Context(), req, &app)
		if reason, ok := kitkey.AccessReason(err); ok && denied != nil {
			denied(c.Request.Context(), reason, kitkey.AuditTarget, key.KeyID)
		}
		if he := kitkey.Refusal(err); he != nil {
			httperror.Write(c, he)
			return
		}
		if err != nil {
			httperror.Handle(c, err, nil)
			return
		}
		Attach(KeyCaller{App: app, Key: key, Method: c.Request.Method, Path: c.FullPath()})(c)
	}
}

// Attach puts the given API key caller on every request it handles, as Guard does once a key checks out.
func Attach(caller KeyCaller) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(WithCaller(c.Request.Context(), caller))
		c.Next()
	}
}

// RequireScope lets a request through only if its key holds the named permission.
func RequireScope(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		caller, ok := Caller(c.Request.Context())
		if !ok || !kitkey.HasScope(caller.Key, scope) {
			httperror.Write(c, httperror.Forbidden("this key lacks the "+scope+" scope"))
			return
		}
		c.Next()
	}
}

// RequireSecret lets a request through only if it was sent with a secret key or an agent key, never a publishable one.
func RequireSecret() gin.HandlerFunc {
	return func(c *gin.Context) {
		caller, ok := Caller(c.Request.Context())
		if !ok || caller.Key.Kind == kitkey.KindPublishable {
			httperror.Write(c, httperror.Forbidden("a secret key is required"))
			return
		}
		c.Next()
	}
}

// RequireLive lets a request through only if it was sent with a live key; test keys may read but never change anything.
func RequireLive() gin.HandlerFunc {
	return func(c *gin.Context) {
		caller, _ := Caller(c.Request.Context())
		if he := kitkey.RequireLive(caller.Key.KeyID); he != nil {
			httperror.Write(c, he)
			return
		}
		c.Next()
	}
}

// RequireWrite returns the checks every API key write needs: a secret or agent key, a live key and the named scope.
func RequireWrite(scope string) gin.HandlersChain {
	return gin.HandlersChain{RequireSecret(), RequireLive(), RequireScope(scope)}
}

// WithCaller returns ctx carrying the API key and app a request acts for.
func WithCaller(ctx context.Context, caller KeyCaller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// Caller returns the API key and app saved on a request's context.
func Caller(ctx context.Context) (KeyCaller, bool) {
	k, ok := ctx.Value(callerKey{}).(KeyCaller)
	return k, ok
}

// IdempotencyCaller names the app and API key a request belongs to, for the kit's retry-key store.
func IdempotencyCaller(ctx context.Context) (idempotency.Caller, bool) {
	k, ok := Caller(ctx)
	if !ok {
		return idempotency.Caller{}, false
	}
	return idempotency.Caller{AppID: k.App.AppID, APIKeyID: &k.Key.ID, Method: k.Method, Path: k.Path}, true
}
