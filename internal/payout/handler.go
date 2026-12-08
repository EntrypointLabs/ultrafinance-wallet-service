// HTTP handlers for payout destinations and payouts. Business routes sit under /v1 behind the API key guard; CallerOf
// reads the app and actor its guard put on the request. The vendoring service lists them under /internal/v1/apps/{app_id},
// and staff cancel a payout not yet sending through /admin/v1. Writes answer 201 when they made something, else 200.

package payout

import (
	"net/http"
	"slices"
	"strconv"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
)

// idempotencyHeader is the header every write carries.
const idempotencyHeader = "Idempotency-Key"

// CallerOf reads the calling app and actor from a request that passed its guard.
type CallerOf func(c *gin.Context) (Caller, error)

// Handler serves the payout routes.
type Handler struct {
	svc    *Service
	caller CallerOf
	deps   httpapi.Deps
}

// Module returns the routes of this package for httpapi.Register.
func Module(svc *Service, caller CallerOf) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := &Handler{svc: svc, caller: caller, deps: d}
		read := apikey.RequireScope(kitkey.ScopePayoutsRead)
		write := slices.Clip(append(d.Strict(httpapi.LimitPayout), apikey.RequireSecret(), apikey.RequireScope(kitkey.ScopePayoutsWrite)))
		r.API.POST("/payout-destinations", append(write, h.createDestination)...)
		r.API.GET("/payout-destinations", read, h.listDestinations)
		r.API.GET("/payout-destinations/:id", read, h.getDestination)
		r.API.DELETE("/payout-destinations/:id", append(write, h.removeDestination)...)
		r.API.POST("/payouts", append(write, h.createPayout)...)
		r.API.GET("/payouts", read, h.listPayouts)
		r.API.GET("/payouts/:id", read, h.getPayout)
		r.Admin.POST("/apps/:app_id/payouts/:id/cancel", append(d.Strict(httpapi.LimitStaffSign), httpapi.RequireStaff(d, httpapi.StaffAdmin, httpapi.StaffRisk), h.cancelPayout)...)
		r.Internal.GET("/apps/:app_id/payout-destinations", httpapi.RequireVendoringApp(d), h.serviceListDestinations)
		r.Internal.GET("/apps/:app_id/payouts", httpapi.RequireVendoringApp(d), h.serviceListPayouts)
	}
}

// serviceListDestinations handles GET /internal/v1/apps/{app_id}/payout-destinations.
// @Summary List a business's payout destinations (service)
// @Description For the vendoring console. Same paging and reply as GET /v1/payout-destinations. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[DestinationView]
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/payout-destinations [get]
func (h *Handler) serviceListDestinations(c *gin.Context) {
	h.listDestinations(c)
}

// serviceListPayouts handles GET /internal/v1/apps/{app_id}/payouts.
// @Summary List a business's payouts (service)
// @Description For the vendoring console. Same paging and reply as GET /v1/payouts. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[PayoutView]
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/payouts [get]
func (h *Handler) serviceListPayouts(c *gin.Context) {
	h.listPayouts(c)
}

// createDestination handles POST /v1/payout-destinations.
// @Summary Add a payout destination
// @Description Adds a bank (by provider reference) or USDC destination. A new destination waits 24 hours before payouts to it are paid, and the business owners are emailed.
// @Tags payouts
// @Accept json
// @Produce json
// @Security APIKeyAuth
// @Param body body destinationRequest true "Destination"
// @Success 201 {object} DestinationView
// @Success 200 {object} DestinationView "The destination already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key is not a secret key or lacks payouts:write"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payout-destinations [post]
func (h *Handler) createDestination(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var req destinationRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, created, err := h.svc.CreateDestination(c.Request.Context(), who, req)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(httpapi.CreatedStatus(created), destinationView(row))
}

// listDestinations handles GET /v1/payout-destinations.
// @Summary List payout destinations
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[DestinationView]
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks payouts:read"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payout-destinations [get]
func (h *Handler) listDestinations(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.Destinations(c.Request.Context(), who.AppID, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, destinationID, destinationView))
}

// getDestination handles GET /v1/payout-destinations/{id}.
// @Summary Get a payout destination
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Param id path string true "Payout destination id"
// @Success 200 {object} DestinationView
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks payouts:read"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payout-destinations/{id} [get]
func (h *Handler) getDestination(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, err := h.svc.Destination(c.Request.Context(), who.AppID, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, destinationView(row))
}

// removeDestination handles DELETE /v1/payout-destinations/{id}.
// @Summary Remove a payout destination
// @Description Removing twice returns the removed destination. Refused while a payout to the destination is still open.
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Param id path string true "Payout destination id"
// @Success 200 {object} DestinationView
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key is not a secret key or lacks payouts:write"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "A payout to this destination is still open"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payout-destinations/{id} [delete]
func (h *Handler) removeDestination(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, err := h.svc.RemoveDestination(c.Request.Context(), who, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, destinationView(row))
}

// createPayout handles POST /v1/payouts.
// @Summary Create a payout
// @Description Pays the business out of its treasury or fee revenue to one of its destinations. The amount and fee are held at once; the payout is sent from the till within its limit, otherwise from the reserve after the signers approve.
// @Tags payouts
// @Accept json
// @Produce json
// @Security APIKeyAuth
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body payoutRequest true "Destination, source, asset and amount"
// @Success 201 {object} PayoutView
// @Success 200 {object} PayoutView "Replay of an earlier request"
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 402 {object} httperror.Response "Treasury or fee revenue too small"
// @Failure 403 {object} httperror.Response "Key is not a secret key or lacks payouts:write"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 422 {object} httperror.Response "Not allowed in the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payouts [post]
func (h *Handler) createPayout(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var req payoutRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, created, err := h.svc.Create(c.Request.Context(), who, c.GetHeader(idempotencyHeader), req)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(httpapi.CreatedStatus(created), payoutView(row))
}

// listPayouts handles GET /v1/payouts.
// @Summary List payouts
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[PayoutView]
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks payouts:read"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payouts [get]
func (h *Handler) listPayouts(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.Payouts(c.Request.Context(), who.AppID, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, payoutID, payoutView))
}

// getPayout handles GET /v1/payouts/{id}.
// @Summary Get a payout
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Param id path string true "Payout id"
// @Success 200 {object} PayoutView
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks payouts:read"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payouts/{id} [get]
func (h *Handler) getPayout(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, err := h.svc.Payout(c.Request.Context(), who.AppID, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, payoutView(row))
}

// cancelPayout handles POST /admin/v1/apps/{app_id}/payouts/{id}/cancel for staff.
// @Summary Cancel a payout
// @Description Cancels a payout that has not started sending and releases what it held. Admin or risk.
// @Tags payouts
// @Produce json
// @Security StaffAuth
// @Param app_id path int true "App id"
// @Param id path string true "Payout id"
// @Success 200 {object} PayoutView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/apps/{app_id}/payouts/{id}/cancel [post]
func (h *Handler) cancelPayout(c *gin.Context) {
	appID, err := strconv.Atoi(c.Param("app_id"))
	if err != nil || appID <= 0 {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return
	}
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	staff, ok := httpapi.StaffFrom(c)
	if !ok {
		h.deps.Fail(c, httperror.Forbidden("staff only"))
		return
	}
	row, err := h.svc.Cancel(c.Request.Context(), appID, id, audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()})
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, payoutView(row))
}
