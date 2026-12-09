// HTTP routes under /v1/customers/:id: allocations, deallocations and the customer's balance. Writes require an
// Idempotency-Key header; the key is folded into every key the write produces, and the route can also sit
// behind the kit idempotency middleware, which replays the stored answer.

package allocation

import (
	"context"
	"net/http"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
)

// AmountBody is the request body of an allocation or deallocation; venue defaults to hyperliquid.
type AmountBody struct {
	Amount model.Amount `json:"amount" binding:"required"`
	Venue  string       `json:"venue,omitempty" enums:"hyperliquid,jupiter,phoenix,world,jupiter_pm"`
}

// handler serves the allocation routes.
type handler struct {
	deps   httpapi.Deps
	svc    *Service
	caller movement.CallerFunc
}

// Module registers the allocation routes; idempotent, if set, runs before each write.
func Module(svc *Service, caller movement.CallerFunc, idempotent gin.HandlerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{deps: d, svc: svc, caller: caller}
		writes := apikey.RequireWrite(kitkey.ScopeAllocationsWrite)
		if idempotent != nil {
			writes = append(writes, idempotent)
		}
		r.API.POST("/customers/:id/allocations", append(writes, h.allocate)...)
		r.API.POST("/customers/:id/deallocations", append(writes, h.deallocate)...)
		r.API.GET("/customers/:id/balance", apikey.RequireScope(kitkey.ScopeTreasuryRead), h.balance)
	}
}

// allocate gives a customer money from the treasury and queues the transfer to their account on the venue.
//
// @Summary  Allocate to a customer
// @Description  Moves USDC from your treasury to a customer and queues the transfer to their account on the venue. amount is in USDC base units, and venue defaults to hyperliquid. Needs a live secret key with allocations:write and an Idempotency-Key. A replay within 24 hours returns the stored 201 response with the header Idempotent-Replayed: true; after that the same key answers 200 with the same movement.
// @Tags     allocations
// @Accept   json
// @Produce  json
// @Param    id path string true "Customer id"
// @Param    Idempotency-Key header string true "Retry key"
// @Param    body body AmountBody true "Amount in base units and the venue, hyperliquid by default"
// @Success  201 {object} movement.View
// @Success  200 {object} movement.View "Same key after its stored response expired"
// @Failure  402 {object} httperror.Response "Treasury too small"
// @Failure  403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks allocations:write"
// @Security APIKeyAuth
// @Failure  503 {object} httperror.Response "The platform wallets for this chain are not set up yet (code not_configured); nothing was stored, so the same request succeeds once they are"
// @Router   /v1/customers/{id}/allocations [post]
func (h handler) allocate(c *gin.Context) {
	h.write(c, h.svc.Allocate)
}

// deallocate takes money back from a customer to the treasury.
//
// @Summary  Deallocate from a customer
// @Description  Moves USDC from a customer back to your treasury. Answers 422 when the amount is not withdrawable or was never allocated. Needs a live secret key with allocations:write and an Idempotency-Key. A replay within 24 hours returns the stored 201 response with the header Idempotent-Replayed: true; after that the same key answers 200 with the same movement.
// @Tags     allocations
// @Accept   json
// @Produce  json
// @Param    id path string true "Customer id"
// @Param    Idempotency-Key header string true "Retry key"
// @Param    body body AmountBody true "Amount in base units and the venue, hyperliquid by default"
// @Success  201 {object} movement.View
// @Success  200 {object} movement.View "Same key after its stored response expired"
// @Failure  403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks allocations:write"
// @Failure  422 {object} httperror.Response "Not withdrawable or not allocated"
// @Security APIKeyAuth
// @Failure  503 {object} httperror.Response "The platform wallets for this chain are not set up yet (code not_configured); nothing was stored, so the same request succeeds once they are"
// @Router   /v1/customers/{id}/deallocations [post]
func (h handler) deallocate(c *gin.Context) {
	h.write(c, h.svc.Deallocate)
}

// write reads the caller, customer, key and amount, runs the operation and answers with the movement.
func (h handler) write(c *gin.Context, op func(ctx context.Context, r Request) (model.Movement, bool, error)) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	customerID, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var body AmountBody
	if err := httpapi.Bind(c, &body); err != nil {
		h.deps.Fail(c, err)
		return
	}
	m, created, err := op(c.Request.Context(), Request{
		AppID: who.AppID, CustomerID: customerID, Amount: body.Amount,
		IdempotencyKey: c.GetHeader(middleware.IdempotencyKeyHeader), Actor: who.Actor, Venue: body.Venue,
	})
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(httpapi.CreatedStatus(created), movement.ToView(m, nil))
}

// balance returns what the business has allocated to a customer and what sits in their venue account.
//
// @Summary  Customer balance
// @Description  Returns what you have allocated to a customer and what sits in their account on the venue. Needs treasury:read.
// @Tags     allocations
// @Produce  json
// @Param    id path string true "Customer id"
// @Success  200 {object} Balance
// @Security APIKeyAuth
// @Router   /v1/customers/{id}/balance [get]
func (h handler) balance(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	customerID, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	b, err := h.svc.CustomerBalance(c.Request.Context(), who.AppID, customerID)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, b)
}
