// Package eventsample serves the vendoring console a realistic payload for every webhook this service sends, built
// by the same functions the real events use, so a business can test its endpoint with any event type. Adding a
// package that sends webhooks means adding its SampleEvents to sources.
package eventsample

import (
	"maps"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/payout"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/referral"
)

// sources lists the sample builders of every package that sends webhooks.
var sources = []func() map[string]any{
	deposit.SampleEvents,
	allocation.SampleEvents,
	payout.SampleEvents,
	referral.SampleEvents,
}

// Samples is the reply: one sample payload per event type.
type Samples struct {
	Events map[string]any `json:"events"`
}

// All returns a sample payload for every webhook event type this service sends.
func All() map[string]any {
	out := map[string]any{}
	for _, build := range sources {
		maps.Copy(out, build())
	}
	return out
}

// Module registers GET /internal/v1/apps/:app_id/webhook-samples.
func Module(d httpapi.Deps, r httpapi.Routes) {
	r.Internal.GET("/apps/:app_id/webhook-samples", httpapi.RequireVendoringApp(d), list)
}

// list answers with a sample payload for every webhook event type this service sends.
// @Summary Sample webhook payloads (service)
// @Description For the vendoring console's test sends. A realistic data payload for every webhook event this service sends, keyed by event type and built by the same code as the real events, with made-up ids and amounts. Read-only. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} Samples
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/webhook-samples [get]
func list(c *gin.Context) {
	c.JSON(http.StatusOK, Samples{Events: All()})
}
