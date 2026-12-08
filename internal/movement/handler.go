// HTTP routes for movements under /v1: a keyset page of the calling app's movements (optionally one
// customer's) and one movement with its legs. Who the caller is comes from a CallerFunc the API key guard
// provides, so these routes never see another app's movements.

package movement

import (
	"net/http"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

const customerQuery = "customer_id"

// Caller is the app an API request acts for and the actor recorded in its audit events.
type Caller struct {
	AppID int
	Actor audit.Actor
}

// CallerFunc reads the caller that the API key guard put on the request.
type CallerFunc func(c *gin.Context) (Caller, error)

// handler serves the movement routes.
type handler struct {
	deps   httpapi.Deps
	caller CallerFunc
}

// Module registers GET /v1/movements and GET /v1/movements/:id.
func Module(caller CallerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{deps: d, caller: caller}
		read := apikey.RequireScope(kitkey.ScopeMovementsRead)
		r.API.GET("/movements", read, h.list)
		r.API.GET("/movements/:id", read, h.get)
	}
}

// list returns a page of the app's movements, newest first.
//
// @Summary  List movements
// @Description  Lists your app's fund movements, newest first. Pass customer_id to see one customer's. Needs movements:read.
// @Tags     movements
// @Produce  json
// @Param    customer_id query string false "Only this customer's movements"
// @Param    limit query int false "Page size"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[View]
// @Security APIKeyAuth
// @Router   /v1/movements [get]
func (h handler) list(c *gin.Context) {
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
	var f Filter
	if raw := c.Query(customerQuery); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			h.deps.Fail(c, httperror.BadRequest("customer_id must be a customer id"))
			return
		}
		f.CustomerID = &id
	}
	rows, err := List(c.Request.Context(), h.deps.DB, who.AppID, f, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page,
		func(m model.Movement) uuid.UUID { return m.ID },
		func(m model.Movement) View { return ToView(m, nil) }))
}

// get returns one of the app's movements with every leg attempt.
//
// @Summary  Get a movement
// @Description  Returns one of your app's movements with every leg attempt. Needs movements:read.
// @Tags     movements
// @Produce  json
// @Param    id path string true "Movement id"
// @Success  200 {object} View
// @Security APIKeyAuth
// @Router   /v1/movements/{id} [get]
func (h handler) get(c *gin.Context) {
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
	m, legs, err := Get(c.Request.Context(), h.deps.DB, who.AppID, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, ToView(m, legs))
}
