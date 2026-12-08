// Package builderfee serves staff sweeps of the builder wallet under /admin/v1: an admin asks for a sweep with an
// amount, a reason and an Idempotency-Key, and any staff member lists sweeps or reads one. The destination is never a
// request field: a sweep always goes to our one active HyperCore till.
package builderfee

import (
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
)

// handler serves the builder sweep routes.
type handler struct {
	d   httpapi.Deps
	svc *Sweeper
}

// Module registers the builder sweep routes for httpapi.Register.
func Module(svc *Sweeper) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{d: d, svc: svc}
		anyStaff := httpapi.RequireStaff(d)
		r.Admin.POST("/builder/sweeps", httpapi.RequireStaff(d, httpapi.StaffAdmin), h.request)
		r.Admin.GET("/builder/sweeps", anyStaff, h.list)
		r.Admin.GET("/builder/sweeps/:id", anyStaff, h.get)
	}
}

// request records a sweep of the builder wallet to the HyperCore till.
//
// @Summary  Sweep the builder wallet to the HyperCore till
// @Description Admin only. Sends amount (USDC base units) from the builder wallet to our one active HyperCore till, never anywhere else. Refused with 422 when the ledger does not hold that much in the builder beyond open sweeps, or when the builder's withdrawable balance on Hyperliquid would fall under 100 USDC. Repeating the same Idempotency-Key and body returns the same sweep; the same key with another body answers 409. The send runs in the background: poll the sweep until its status is completed or failed.
// @Tags     admin
// @Accept   json
// @Produce  json
// @Param    Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param    body body SweepInput true "Amount in USDC base units and the reason"
// @Success  200 {object} Sweep
// @Failure  400 {object} httperror.Response "Bad amount, reason or Idempotency-Key"
// @Failure  403 {object} httperror.Response "Not an active admin"
// @Failure  409 {object} httperror.Response "Key reused for another sweep, or not exactly one active HyperCore till"
// @Failure  422 {object} httperror.Response "No active builder, too little on the ledger, or under the venue minimum"
// @Security StaffAuth
// @Router   /admin/v1/builder/sweeps [post]
func (h handler) request(c *gin.Context) {
	staff, ok := httpapi.StaffFrom(c)
	if !ok {
		h.d.Fail(c, auth.ErrForbidden)
		return
	}
	key, err := httpapi.RetryKey(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in SweepInput
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()}
	sweep, err := h.svc.Request(c.Request.Context(), actor, staff.ID, key, in)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, sweep)
}

// list returns one page of sweeps, newest first.
//
// @Summary  List builder sweeps
// @Description Any staff member. Newest first, with each sweep's movement status.
// @Tags     admin
// @Produce  json
// @Param    limit query int false "Page size, at most 200"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[Sweep]
// @Failure  403 {object} httperror.Response "Not active staff"
// @Security StaffAuth
// @Router   /admin/v1/builder/sweeps [get]
func (h handler) list(c *gin.Context) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.svc.List(c.Request.Context(), page)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, sweepID, sameSweep))
}

// get returns one sweep.
//
// @Summary  Get a builder sweep
// @Description Any staff member.
// @Tags     admin
// @Produce  json
// @Param    id path string true "Sweep id"
// @Success  200 {object} Sweep
// @Failure  404 {object} httperror.Response "Not found"
// @Security StaffAuth
// @Router   /admin/v1/builder/sweeps/{id} [get]
func (h handler) get(c *gin.Context) {
	id, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	sweep, err := h.svc.Get(c.Request.Context(), id)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, sweep)
}

// sweepID returns a sweep's id, the list cursor.
func sweepID(s Sweep) uuid.UUID {
	return s.ID
}

// sameSweep returns a sweep as it is, for list replies.
func sameSweep(s Sweep) Sweep {
	return s
}
