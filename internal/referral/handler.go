// HTTP routes for referral rewards: under /v1 a business lists, cancels and marks paid its own rewards (referral:read,
// referral:write, Idempotency-Key); under /internal/v1/apps/{app_id} the vendoring service does the same for one
// business (wallet:read, wallet:write); under /admin/v1 staff list them. Another business's reward answers 404.

package referral

import (
	"net/http"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
)

// MarkPaidBody is the request body of marking a reward paid: the business's own reference for its payment.
type MarkPaidBody struct {
	Reference string `json:"reference" binding:"max=200"`
}

// handler serves the referral reward routes.
type handler struct {
	deps   httpapi.Deps
	svc    *Service
	caller movement.CallerFunc
}

// Module registers the referral reward routes; idempotent, if set, runs before each write.
func Module(svc *Service, caller movement.CallerFunc, idempotent gin.HandlerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{deps: d, svc: svc, caller: caller}
		writes := apikey.RequireWrite(kitkey.ScopeReferralWrite)
		if idempotent != nil {
			writes = append(writes, idempotent)
		}
		read := apikey.RequireScope(kitkey.ScopeReferralRead)
		r.API.GET("/referral-rewards", read, h.list)
		r.API.GET("/referral-rewards/:id", read, h.get)
		r.API.POST("/referral-rewards/:id/cancel", append(writes, h.cancel)...)
		r.API.POST("/referral-rewards/:id/paid", append(writes, h.markPaid)...)
		r.Admin.GET("/apps/:app_id/referral-rewards", httpapi.RequireStaff(d), h.staffList)

		service := httpapi.RequireVendoringApp(d)
		serviceWrites := gin.HandlersChain{httpapi.RequireServiceScope(d, httpapi.ScopeInternalWrite), service}
		if idempotent != nil {
			serviceWrites = append(serviceWrites, idempotent)
		}
		r.Internal.GET("/apps/:app_id/referral-rewards", service, h.serviceList)
		r.Internal.POST("/apps/:app_id/referral-rewards/:id/cancel", append(serviceWrites, h.serviceCancel)...)
		r.Internal.POST("/apps/:app_id/referral-rewards/:id/paid", append(serviceWrites, h.serviceMarkPaid)...)
	}
}

// rewardID returns a reward's id.
func rewardID(w Reward) uuid.UUID {
	return w.ID
}

// same returns a reward as it is, for list replies.
func same(w Reward) Reward {
	return w
}

// filterOf reads the customer_id, referral_id and status query parameters.
func filterOf(c *gin.Context) (Filter, error) {
	f := Filter{Status: c.Query("status")}
	for name, dst := range map[string]*uuid.UUID{"customer_id": &f.CustomerID, "referral_id": &f.ReferralID} {
		raw := c.Query(name)
		if raw == "" {
			continue
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			return Filter{}, httperror.BadRequest(name + " must be an id")
		}
		*dst = id
	}
	return f, nil
}

// list returns one page of the business's rewards.
//
// @Summary  List referral rewards
// @Description Oldest first. Filter by recipient (customer_id), link (referral_id) or status (pending, payable, paid, released, cancelled). Amounts are USDC base units.
// @Tags     referrals
// @Produce  json
// @Param    customer_id query string false "Recipient customer id"
// @Param    referral_id query string false "Referral link id"
// @Param    status query string false "Reward status"
// @Param    limit query int false "Page size, at most 200"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[Reward]
// @Failure  403 {object} httperror.Response "Key lacks referral:read"
// @Security APIKeyAuth
// @Router   /v1/referral-rewards [get]
func (h handler) list(c *gin.Context) {
	who, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	h.respondList(c, who.AppID)
}

// staffList returns one page of a business's rewards for staff.
//
// @Summary  List a business's referral rewards
// @Description Any staff member. Same filters as the business's own list.
// @Tags     admin
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    customer_id query string false "Recipient customer id"
// @Param    referral_id query string false "Referral link id"
// @Param    status query string false "Reward status"
// @Param    limit query int false "Page size, at most 200"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[Reward]
// @Security StaffAuth
// @Router   /admin/v1/apps/{app_id}/referral-rewards [get]
func (h handler) staffList(c *gin.Context) {
	appID, err := httpapi.ParamAppID(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	h.respondList(c, appID)
}

// serviceList returns one page of a business's rewards for another backend service.
//
// @Summary  List a business's referral rewards (service)
// @Description For the vendoring console. Same filters and response as GET /v1/referral-rewards. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags     internal
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    customer_id query string false "Recipient customer id"
// @Param    referral_id query string false "Referral link id"
// @Param    status query string false "Reward status"
// @Param    limit query int false "Page size, at most 200"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[Reward]
// @Failure  403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure  404 {object} httperror.Response "No such business"
// @Security ServiceAuth
// @Router   /internal/v1/apps/{app_id}/referral-rewards [get]
func (h handler) serviceList(c *gin.Context) {
	h.list(c)
}

// serviceCancel cancels a business's reward still in its holding period for another backend service.
//
// @Summary  Cancel a business's referral reward (service)
// @Description For the vendoring console. Same rules and response as POST /v1/referral-rewards/{id}/cancel. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:write and an Idempotency-Key.
// @Tags     internal
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    id path string true "Reward id"
// @Param    Idempotency-Key header string true "Retry key"
// @Success  200 {object} Reward
// @Failure  403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure  404 {object} httperror.Response "No such business or reward"
// @Failure  409 {object} httperror.Response "No longer cancellable"
// @Security ServiceAuth
// @Router   /internal/v1/apps/{app_id}/referral-rewards/{id}/cancel [post]
func (h handler) serviceCancel(c *gin.Context) {
	h.cancel(c)
}

// serviceMarkPaid records for another backend service that the business paid a reward released to it.
//
// @Summary  Mark a business's referral reward paid (service)
// @Description For the vendoring console. Same rules and response as POST /v1/referral-rewards/{id}/paid. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:write and an Idempotency-Key.
// @Tags     internal
// @Accept   json
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    id path string true "Reward id"
// @Param    Idempotency-Key header string true "Retry key"
// @Param    body body MarkPaidBody false "The business's own payment reference"
// @Success  200 {object} Reward
// @Failure  403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure  404 {object} httperror.Response "No such business or reward"
// @Failure  409 {object} httperror.Response "Not released to the business"
// @Security ServiceAuth
// @Router   /internal/v1/apps/{app_id}/referral-rewards/{id}/paid [post]
func (h handler) serviceMarkPaid(c *gin.Context) {
	h.markPaid(c)
}

// respondList reads the filters and page and answers with one page of the business's rewards.
func (h handler) respondList(c *gin.Context, appID int) {
	f, err := filterOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.List(c.Request.Context(), appID, f, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, rewardID, same))
}

// get returns one reward.
//
// @Summary  Get a referral reward
// @Description  Returns one referral reward. Needs referral:read.
// @Tags     referrals
// @Produce  json
// @Param    id path string true "Reward id"
// @Success  200 {object} Reward
// @Failure  404 {object} httperror.Response "Not found"
// @Security APIKeyAuth
// @Router   /v1/referral-rewards/{id} [get]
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
	w, err := h.svc.Get(c.Request.Context(), who.AppID, id)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, w)
}

// cancel cancels a reward still in its holding period.
//
// @Summary  Cancel a referral reward
// @Description Only while the reward is pending (inside its holding period). Safe to repeat: cancelling a cancelled reward returns it.
// @Tags     referrals
// @Produce  json
// @Param    id path string true "Reward id"
// @Param    Idempotency-Key header string true "Retry key"
// @Success  200 {object} Reward
// @Failure  403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks referral:write"
// @Failure  409 {object} httperror.Response "No longer cancellable"
// @Security APIKeyAuth
// @Router   /v1/referral-rewards/{id}/cancel [post]
func (h handler) cancel(c *gin.Context) {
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
	w, err := h.svc.Cancel(c.Request.Context(), who.AppID, id, who.Actor)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, w)
}

// markPaid records that the business paid a reward released to it.
//
// @Summary  Mark a referral reward paid
// @Description For a business that pays its customers itself (payout mode business): the reward must be released. Safe to repeat.
// @Tags     referrals
// @Accept   json
// @Produce  json
// @Param    id path string true "Reward id"
// @Param    Idempotency-Key header string true "Retry key"
// @Param    body body MarkPaidBody false "The business's own payment reference"
// @Success  200 {object} Reward
// @Failure  403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks referral:write"
// @Failure  409 {object} httperror.Response "Not released to the business"
// @Security APIKeyAuth
// @Router   /v1/referral-rewards/{id}/paid [post]
func (h handler) markPaid(c *gin.Context) {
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
	var body MarkPaidBody
	if c.Request.ContentLength != 0 {
		if err := httpapi.Bind(c, &body); err != nil {
			h.deps.Fail(c, err)
			return
		}
	}
	w, err := h.svc.MarkPaid(c.Request.Context(), who.AppID, id, body.Reference, who.Actor)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, w)
}
