// HTTP handlers for payout destinations and payouts. API keys list destinations and make payouts under /v1 but may not
// add or remove destinations (403 destination_console_only); vendoring does that, and makes payouts, for the console
// under /internal/v1/apps/{app_id}, and staff list, read and cancel payouts through /admin/v1. Writes answer 201
// when new, else 200.

package payout

import (
	"net/http"
	"slices"
	"strconv"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// idempotencyHeader is the header every write carries.
const idempotencyHeader = "Idempotency-Key"

// CodeDestinationConsoleOnly is the error code an API key gets when it tries to add or remove a payout destination.
const CodeDestinationConsoleOnly = "destination_console_only"

// CallerOf reads the calling app and actor from a request that passed its guard.
type CallerOf func(c *gin.Context) (Caller, error)

// Handler serves the payout routes.
type Handler struct {
	svc    *Service
	caller CallerOf
	deps   httpapi.Deps
}

// Module returns the routes of this package for httpapi.Register; idempotent, if set, runs before the internal writes.
func Module(svc *Service, caller CallerOf, idempotent gin.HandlerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := &Handler{svc: svc, caller: caller, deps: d}
		read := apikey.RequireScope(kitkey.ScopePayoutsRead)
		write := slices.Clip(append(d.Strict(httpapi.LimitPayout), apikey.RequireWrite(kitkey.ScopePayoutsWrite)...))
		r.API.POST("/payout-destinations", h.consoleOnly)
		r.API.GET("/payout-destinations", read, h.listDestinations)
		r.API.GET("/payout-destinations/:id", read, h.getDestination)
		r.API.DELETE("/payout-destinations/:id", h.consoleOnly)
		r.API.POST("/payouts", append(write, h.createPayout)...)
		r.API.GET("/payouts", read, h.listPayouts)
		r.API.GET("/payouts/:id", read, h.getPayout)
		r.Admin.GET("/payouts", httpapi.RequireStaff(d), h.staffListPayouts)
		r.Admin.GET("/payouts/:id", httpapi.RequireStaff(d), h.staffGetPayout)
		r.Admin.POST("/apps/:app_id/payouts/:id/cancel", append(d.Strict(httpapi.LimitStaffSign), httpapi.RequireStaff(d, httpapi.StaffAdmin, httpapi.StaffRisk), h.cancelPayout)...)
		r.Internal.GET("/apps/:app_id/payout-destinations", httpapi.RequireVendoringApp(d), h.serviceListDestinations)
		r.Internal.GET("/apps/:app_id/payouts", httpapi.RequireVendoringApp(d), h.serviceListPayouts)
		r.Internal.GET("/apps/:app_id/payout-approvals", httpapi.RequireVendoringApp(d), h.serviceApprovals)
		serviceWrites := slices.Clip(append(d.Strict(httpapi.LimitPayout), httpapi.RequireServiceScope(d, httpapi.ScopeInternalWrite), httpapi.RequireVendoringApp(d)))
		if idempotent != nil {
			serviceWrites = append(serviceWrites, idempotent)
		}
		r.Internal.POST("/apps/:app_id/payout-destinations", append(serviceWrites, h.serviceCreateDestination)...)
		r.Internal.DELETE("/apps/:app_id/payout-destinations/:id", append(serviceWrites, h.serviceRemoveDestination)...)
		r.Internal.POST("/apps/:app_id/payouts", append(serviceWrites, h.serviceCreatePayout)...)
		r.Internal.GET("/apps/:app_id/payout-approval-policy", httpapi.RequireVendoringApp(d), h.servicePolicy)
		r.Internal.PUT("/apps/:app_id/payout-approval-policy", append(serviceWrites, h.serviceSavePolicy)...)
		r.Internal.POST("/apps/:app_id/payouts/:id/approve", append(serviceWrites, h.serviceApprove)...)
		r.Internal.POST("/apps/:app_id/payouts/:id/reject", append(serviceWrites, h.serviceReject)...)
	}
}

// consoleOnly refuses an API key's attempt to add or remove a payout destination; only the console may, through vendoring.
// @Summary Add or remove a payout destination (console only)
// @Description API keys may not add or remove payout destinations; do it in the console. Keys can still list and read destinations and pay out to ones that exist and are active. Always answers 403 destination_console_only.
// @Tags payouts
// @Produce json
// @Security APIKeyAuth
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Always: code destination_console_only"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/payout-destinations [post]
// @Router /v1/payout-destinations/{id} [delete]
func (h *Handler) consoleOnly(c *gin.Context) {
	h.deps.Fail(c, httperror.New(http.StatusForbidden, CodeDestinationConsoleOnly, "payout destinations are added and removed in the console only"))
}

// serviceListDestinations handles GET /internal/v1/apps/{app_id}/payout-destinations.
// @Summary List a business's payout destinations (service)
// @Description For the vendoring console. Same paging and response as GET /v1/payout-destinations. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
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
// @Description For the vendoring console. Same paging and response as GET /v1/payouts. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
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

// serviceApprovals handles GET /internal/v1/apps/{app_id}/payout-approvals.
// @Summary List a business's open payouts and their signing progress (service)
// @Description For the vendoring console. The business's payouts still requested, held or sending, newest first, at most 200. A payout made under the business's approval policy has approvals_required above 0 and waits (awaiting_approval) until that many of its people approved it; decisions lists who decided what. A payout the reserve pays waits for the reserve's signers, who are UltraFinance staff: proposal_status is its reserve transaction's state, signatures how many signers approved it and threshold how many it needs. They are null and 0 for a payout with no reserve transaction yet, or one the till pays. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} approvalsReply
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/payout-approvals [get]
func (h *Handler) serviceApprovals(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	items, err := h.svc.Approvals(c.Request.Context(), who.AppID)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, approvalsReply{Items: items})
}

// servicePolicy handles GET /internal/v1/apps/{app_id}/payout-approval-policy.
// @Summary Get a business's payout approval policy (service)
// @Description For the vendoring console. A payout of threshold_usd or more (USDC counts as USD) needs approvals_required of the business's own people to approve it before it is sent; admins_may_approve says whether admins may approve as well as owners. approvals_required 0 means approvals are off, which is also the answer, with updated_by and updated_at null, for a business that never saved a policy. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} PolicyView
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/payout-approval-policy [get]
func (h *Handler) servicePolicy(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, err := h.svc.Policy(c.Request.Context(), who.AppID)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, policyView(row, !row.UpdatedAt.IsZero()))
}

// serviceSavePolicy handles PUT /internal/v1/apps/{app_id}/payout-approval-policy.
// @Summary Save a business's payout approval policy (service)
// @Description For the vendoring console. Stores the policy for the console user in requested_by. It applies to payouts made from then on: a payout keeps the number of approvals it needed when it was made. Saving the policy already in place changes nothing. Audited as the system actor named after the vendoring service. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body policyRequest true "The policy and the console user who saved it"
// @Success 200 {object} PolicyView
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key or invalid body"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business"
// @Failure 422 {object} httperror.Response "Negative threshold, or requested_by is not a console user"
// @Router /internal/v1/apps/{app_id}/payout-approval-policy [put]
func (h *Handler) serviceSavePolicy(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var req policyRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.deps.Fail(c, err)
		return
	}
	row, err := h.svc.SavePolicy(c.Request.Context(), who, req)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, policyView(row, true))
}

// serviceApprove handles POST /internal/v1/apps/{app_id}/payouts/{id}/approve.
// @Summary Approve a payout that waits for approval (service)
// @Description For the vendoring console. Records the approval of the console user in decided_by, once; when as many people approved as the payout needs it is sent like any other, the payout.approved webhook goes out and the person who asked is emailed. The person who asked for the payout cannot approve it (409 own_request). Approving again returns the payout as it is; a payout that does not wait for approval answers 409. Audited as that console user. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param id path string true "Payout id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body approveRequest true "The console user who approves"
// @Success 200 {object} ApprovalView
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key or invalid body"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or payout"
// @Failure 409 {object} httperror.Response "own_request, or the payout does not wait for approval"
// @Failure 422 {object} httperror.Response "decided_by is not a console user"
// @Router /internal/v1/apps/{app_id}/payouts/{id}/approve [post]
func (h *Handler) serviceApprove(c *gin.Context) {
	var req approveRequest
	h.decide(c, &req, func(appID int, id uuid.UUID) (ApprovalView, error) {
		return h.svc.Approve(c.Request.Context(), appID, id, req.DecidedBy)
	})
}

// serviceReject handles POST /internal/v1/apps/{app_id}/payouts/{id}/reject.
// @Summary Reject a payout that waits for approval (service)
// @Description For the vendoring console. Records the rejection of the console user in decided_by, cancels the payout with failure_code rejected, gives the held amount back, sends payout.failed and payout.rejected and emails the person who asked. The person who asked for the payout may reject it. Rejecting again returns the payout as it is; a payout that does not wait for approval answers 409. Audited as that console user. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param id path string true "Payout id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body rejectRequest true "The console user who rejects and why"
// @Success 200 {object} ApprovalView
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key or invalid body"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or payout"
// @Failure 409 {object} httperror.Response "The payout does not wait for approval"
// @Failure 422 {object} httperror.Response "decided_by is not a console user"
// @Router /internal/v1/apps/{app_id}/payouts/{id}/reject [post]
func (h *Handler) serviceReject(c *gin.Context) {
	var req rejectRequest
	h.decide(c, &req, func(appID int, id uuid.UUID) (ApprovalView, error) {
		return h.svc.Reject(c.Request.Context(), appID, id, req.DecidedBy, req.Reason)
	})
}

// decide reads the business, the payout id and the body of an approve or reject request, runs it and replies with the payout as it is afterwards.
func (h *Handler) decide(c *gin.Context, body any, run func(appID int, id uuid.UUID) (ApprovalView, error)) {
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
	if err := httpapi.Bind(c, body); err != nil {
		h.deps.Fail(c, err)
		return
	}
	view, err := run(who.AppID, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// serviceCreateDestination handles POST /internal/v1/apps/{app_id}/payout-destinations.
// @Summary Add a payout destination (service)
// @Description For the vendoring console. Adds a bank (by provider reference) or USDC destination for the console user in requested_by. A new destination waits 24 hours before payouts to it are paid, and the business owners are emailed. Repeating finds the live one with the same address or bank reference. Audited as the system actor named after the vendoring service. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body serviceDestinationRequest true "Destination and the console user who asked for it"
// @Success 201 {object} DestinationView
// @Success 200 {object} DestinationView "The destination already existed, or a replay"
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key or invalid body"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 422 {object} httperror.Response "Invalid destination, or requested_by is not a console user"
// @Router /internal/v1/apps/{app_id}/payout-destinations [post]
func (h *Handler) serviceCreateDestination(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var req serviceDestinationRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.deps.Fail(c, err)
		return
	}
	who.RequestedBy = req.RequestedBy
	row, created, err := h.svc.CreateDestination(c.Request.Context(), who, req.destinationRequest)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(httpapi.CreatedStatus(created), destinationView(row))
}

// listDestinations handles GET /v1/payout-destinations.
// @Summary List payout destinations
// @Description Lists the payout destinations added in the console. Needs payouts:read.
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
// @Description Returns one payout destination. Needs payouts:read.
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

// serviceRemoveDestination handles DELETE /internal/v1/apps/{app_id}/payout-destinations/{id}.
// @Summary Remove a payout destination (service)
// @Description For the vendoring console. Removing twice returns the removed destination. Refused while a payout to the destination is still open. Audited as the system actor named after the vendoring service. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param id path string true "Payout destination id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Success 200 {object} DestinationView
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or destination"
// @Failure 409 {object} httperror.Response "A payout to this destination is still open"
// @Router /internal/v1/apps/{app_id}/payout-destinations/{id} [delete]
func (h *Handler) serviceRemoveDestination(c *gin.Context) {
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
// @Description Pays the business out of its treasury or fee revenue to one of its destinations. The amount and fee are held at once; the payout is sent from the till within its limit, otherwise from the reserve after the signers approve. When the business's approval policy covers the amount, approvals_required is above 0 and the payout waits as requested until that many of its people approved it in the console (approved_at): payout.approval_requested is sent and the people who may approve are emailed, the last approval sends payout.approved, and a rejection cancels it with failure_code rejected and sends payout.failed and payout.rejected.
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
// @Failure 403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks payouts:write"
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
	h.makePayout(c, who, req)
}

// serviceCreatePayout handles POST /internal/v1/apps/{app_id}/payouts.
// @Summary Create a payout (service)
// @Description For the vendoring console. Makes a payout for the console user in requested_by exactly as POST /v1/payouts does, in USDC on a USDC destination's chain when asset_id is left out: the destination must be active, the amount and fee are held at once, the business's approval policy can hold it for its people's approval (the requester cannot approve their own), and a reserve payout waits for the signers. The same Idempotency-Key returns the same payout. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read and wallet:write.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body servicePayoutRequest true "Destination, source, asset, amount and the console user who asked for it"
// @Success 201 {object} PayoutView
// @Success 200 {object} PayoutView "Replay of an earlier request"
// @Failure 400 {object} httperror.Response "Missing Idempotency-Key or invalid body"
// @Failure 402 {object} httperror.Response "Treasury or fee revenue too small"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or destination"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 422 {object} httperror.Response "Not allowed in the current state, or requested_by is not a console user"
// @Router /internal/v1/apps/{app_id}/payouts [post]
func (h *Handler) serviceCreatePayout(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var req servicePayoutRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.deps.Fail(c, err)
		return
	}
	who.RequestedBy = req.RequestedBy
	if req.AssetID == 0 {
		if req.AssetID, err = h.svc.AssetFor(c.Request.Context(), who.AppID, req.DestinationID); err != nil {
			h.deps.Fail(c, err)
			return
		}
	}
	h.makePayout(c, who, payoutRequest{DestinationID: req.DestinationID, Source: req.Source, AssetID: req.AssetID, Amount: req.Amount})
}

// makePayout makes the payout under the request's Idempotency-Key and replies 201 when new, else 200.
func (h *Handler) makePayout(c *gin.Context, who Caller, req payoutRequest) {
	row, created, err := h.svc.Create(c.Request.Context(), who, c.GetHeader(idempotencyHeader), req)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(httpapi.CreatedStatus(created), payoutView(row))
}

// listPayouts handles GET /v1/payouts.
// @Summary List payouts
// @Description Lists your app's payouts. Needs payouts:read.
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
// @Description Returns one payout. Needs payouts:read.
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

// staffListPayouts handles GET /admin/v1/payouts.
// @Summary List payouts
// @Description Every business's payouts, newest first, each with who asked for it, its business's approvals and, when the reserve pays it, its reserve transaction (proposal_id) and how many signers approved it. Any staff member may read.
// @Tags payouts
// @Produce json
// @Security StaffAuth
// @Param status query string false "Only payouts with this status" Enums(requested, held, sending, completed, failed, cancelled)
// @Param app_id query int false "Only this business"
// @Param from query string false "Only payouts made at or after this RFC 3339 time"
// @Param to query string false "Only payouts made before this RFC 3339 time"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[StaffPayoutView]
// @Failure 400 {object} httperror.Response "Invalid filter or page"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/payouts [get]
func (h *Handler) staffListPayouts(c *gin.Context) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	f := PayoutFilter{Status: c.Query("status")}
	if f.AppID, err = httpapi.QueryAppID(c); err != nil {
		h.deps.Fail(c, err)
		return
	}
	if f.Window, err = httpapi.WindowOf(c); err != nil {
		h.deps.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	rows, err := h.svc.StaffPayouts(ctx, f, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	kept := httpapi.NewList(rows, page, payoutID, func(p model.Payout) model.Payout { return p })
	views, err := h.svc.StaffViews(ctx, kept.Items)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.List[StaffPayoutView]{Items: views, Next: kept.Next})
}

// staffGetPayout handles GET /admin/v1/payouts/{id}.
// @Summary Get a payout
// @Description One payout of any business, as GET /admin/v1/payouts shows it. Any staff member may read.
// @Tags payouts
// @Produce json
// @Security StaffAuth
// @Param id path string true "Payout id"
// @Success 200 {object} StaffPayoutView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/payouts/{id} [get]
func (h *Handler) staffGetPayout(c *gin.Context) {
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	row, err := h.svc.StaffPayout(ctx, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	views, err := h.svc.StaffViews(ctx, []model.Payout{row})
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, views[0])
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
