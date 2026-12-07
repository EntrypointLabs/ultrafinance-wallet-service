// Reads who is calling from a request that passed its guard, in the shape each module asks for. API routes take
// the app and key the API key guard saved; every module's caller function is built from keyCaller so they all
// agree, and payouts name the console user who created the key as requested_by. Staff routes read the staff member the role check loaded, in staffledger.StaffFromRequest.

package main

import (
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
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

// appID returns the calling app's id.
func appID(c *gin.Context) (int, error) {
	k, err := keyCaller(c)
	return k.App.AppID, err
}

// movementCaller returns the calling app and its API key as the audit actor.
func movementCaller(c *gin.Context) (movement.Caller, error) {
	k, err := keyCaller(c)
	if err != nil {
		return movement.Caller{}, err
	}
	return movement.Caller{AppID: k.App.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: k.Key.ID.String()}}, nil
}

// payoutCaller returns the calling app, its API key as the audit actor, and the console user who created that key as requested_by.
func payoutCaller(c *gin.Context) (payout.Caller, error) {
	k, err := keyCaller(c)
	if err != nil {
		return payout.Caller{}, err
	}
	return payout.Caller{
		AppID: k.App.AppID, ActorType: audit.ActorAPIKey, ActorID: k.Key.ID.String(), RequestedBy: k.Key.CreatedBy,
	}, nil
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

// keyScope names the API key a request was sent with, so retry keys never clash between two keys of one app.
func keyScope(c *gin.Context) string {
	k, ok := apikey.Caller(c.Request.Context())
	if !ok {
		return ""
	}
	return k.Key.ID.String()
}
