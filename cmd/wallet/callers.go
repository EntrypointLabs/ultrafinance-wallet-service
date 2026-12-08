// Reads who is calling from a request that passed its guard, in the shape each module asks for. API routes take the app
// and key the API key guard saved, internal routes the business and service httpapi.RequireVendoringApp saved, acting as
// the system; payouts name the key's creator as requested_by. Staff are read in staffledger.StaffFromRequest.

package main

import (
	"context"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/payout"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
)

// keyCaller returns the app and API key the guard saved on the request, refusing a request without one.
func keyCaller(c *gin.Context) (apikey.KeyCaller, error) {
	k, ok := apikey.Caller(c.Request.Context())
	if !ok {
		return apikey.KeyCaller{}, auth.ErrUnauthenticated
	}
	return k, nil
}

// appID returns the id of the business an API key or an internal service request acts for.
func appID(c *gin.Context) (int, error) {
	m, err := movementCaller(c)
	return m.AppID, err
}

// movementCaller returns the business an API key or internal service request acts for, with the key or, as the system, the service as the audit actor.
func movementCaller(c *gin.Context) (movement.Caller, error) {
	if s, ok := httpapi.ServiceCallerFrom(c.Request.Context()); ok {
		return movement.Caller{AppID: s.AppID, Actor: audit.Actor{Type: audit.ActorSystem, ID: s.Service}}, nil
	}
	k, err := keyCaller(c)
	if err != nil {
		return movement.Caller{}, err
	}
	return movement.Caller{AppID: k.App.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: k.Key.ID.String()}}, nil
}

// payoutCaller returns the business and audit actor of movementCaller and, for an API key, the console user who created it as requested_by.
func payoutCaller(c *gin.Context) (payout.Caller, error) {
	m, err := movementCaller(c)
	if err != nil {
		return payout.Caller{}, err
	}
	who := payout.Caller{AppID: m.AppID, ActorType: m.Actor.Type, ActorID: m.Actor.ID}
	if k, ok := apikey.Caller(c.Request.Context()); ok {
		who.RequestedBy = k.Key.CreatedBy
	}
	return who, nil
}

// provisioningCaller returns the calling app and its API key as the audit actor.
func provisioningCaller(c *gin.Context) (provisioning.Caller, error) {
	m, err := movementCaller(c)
	return provisioning.Caller{AppID: m.AppID, Actor: m.Actor}, err
}

// keyGuards returns the checks every /v1 route runs: the given key check, then a refusal of publishable keys,
// since every wallet route reads or moves a business's money.
func keyGuards(check gin.HandlerFunc) gin.HandlersChain {
	return gin.HandlersChain{check, apikey.RequireSecret()}
}

// keyScope names the API key or internal service a request was sent with, so retry keys never clash between two callers of one app.
func keyScope(c *gin.Context) string {
	if s, ok := httpapi.ServiceCallerFrom(c.Request.Context()); ok {
		return "service:" + s.Service
	}
	k, ok := apikey.Caller(c.Request.Context())
	if !ok {
		return ""
	}
	return k.Key.ID.String()
}

// retryCaller names the business and API key, or the business an internal service acts for, for the retry-key store.
func retryCaller(ctx context.Context) (idempotency.Caller, bool) {
	if k, ok := apikey.IdempotencyCaller(ctx); ok {
		return k, true
	}
	return httpapi.ServiceIdempotencyCaller(ctx)
}
