// The vendoring service's routes for copy trading under /internal/v1/apps/{app_id}: the fill feed and a customer's
// trading summary (wallet:read), and the copy fee accruals and settlements (wallet:write and an Idempotency-Key).

package copytrade

import (
	"net/http"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
)

// handler serves the copy trading routes.
type handler struct {
	d   httpapi.Deps
	svc *Service
}

// Module returns the routes of this package for httpapi.Register; idempotent, if set, runs before each write.
func Module(idempotent gin.HandlerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{d: d, svc: NewService(d.DB.DB)}
		service := httpapi.RequireVendoringApp(d)
		writes := gin.HandlersChain{httpapi.RequireServiceScope(d, httpapi.ScopeInternalWrite), service}
		if idempotent != nil {
			writes = append(writes, idempotent)
		}
		r.Internal.GET("/apps/:app_id/fills", service, h.fills)
		r.Internal.GET("/apps/:app_id/customers/:customer_id/trading-summary", service, h.summary)
		r.Internal.POST("/apps/:app_id/copy-fees/accruals", append(writes, h.accrue)...)
		r.Internal.POST("/apps/:app_id/copy-fees/settlements", append(writes, h.settle)...)
	}
}

// fills lists the business's recorded fills in the order they were recorded.
// @Summary Fills of a business, in recorded order (service)
// @Description For the vendoring service's copy trading engine, and any service that follows fills. The business's Hyperliquid and Phoenix fills as settlement recorded them, oldest recorded first, after the fill named by after and after_ref. side is buy or sell (null for fills settled before sides were recorded); start_position is the signed position before the fill when the venue gives it (Hyperliquid) and null otherwise. notional is USDC base units. A fill can be recorded a little after an earlier recorded one commits, so a follower should read again from slightly before its last position and drop repeats by external_ref. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param after query string false "created_at of the last fill read, RFC 3339 with fractions; leave out to start at the first"
// @Param after_ref query string false "external_ref of the last fill read"
// @Param limit query int false "Page size, 1 to 500, default 500"
// @Success 200 {object} httpapi.List[Fill]
// @Failure 400 {object} httperror.Response "after or limit is not valid"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/fills [get]
func (h handler) fills(c *gin.Context) {
	appID, err := httpapi.ParamAppID(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	page, err := fillPageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.svc.Fills(c.Request.Context(), appID, page)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.List[Fill]{Items: rows})
}

// summary shows one customer's balance, realised result and recent trading.
// @Summary Trading summary of a customer (service)
// @Description For the vendoring service's copy trading engine and console. equity is the customer's USDC balance in the ledger (realised, so open positions count at cost); realised_pnl and realised_pnl_30d are Hyperliquid and Phoenix results after venue and business fees, all time and in the last 30 days; volume_30d is the notional of their fills in the last 30 days; products_30d the products they traded then; copy_fees_earned the copy fees paid to them as a trader. Amounts are USDC base units. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param customer_id path string true "Customer id"
// @Success 200 {object} Summary
// @Failure 400 {object} httperror.Response "customer_id is not an id"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/customers/{customer_id}/trading-summary [get]
func (h handler) summary(c *gin.Context) {
	appID, err := httpapi.ParamAppID(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	customerID, err := httpapi.ParamID(c, "customer_id")
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	out, err := h.svc.Summary(c.Request.Context(), appID, customerID, time.Now().UTC())
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// accrue takes one copy fee from a copier's balance into the business's copy fees payable.
// @Summary Accrue a copy fee (service)
// @Description For the vendoring service's copy trading engine. Posts copy_fee_accrual: amount (USDC base units) from the copier's balance into the business's copy fees payable. ref is the engine's own name for the fee; the posting is keyed by it, so a repeat returns the first transaction. A copier whose balance is too small answers 402 insufficient_funds and nothing is posted. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:write and an Idempotency-Key.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Retry key"
// @Param request body Accrual true "The fee"
// @Success 200 {object} Posted
// @Failure 400 {object} httperror.Response "Missing or invalid field"
// @Failure 402 {object} httperror.Response "The copier's balance is too small (insufficient_funds)"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or customer"
// @Failure 409 {object} httperror.Response "The ref was used for a different fee"
// @Router /internal/v1/apps/{app_id}/copy-fees/accruals [post]
func (h handler) accrue(c *gin.Context) {
	appID, err := httpapi.ParamAppID(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var body Accrual
	if err := httpapi.Bind(c, &body); err != nil {
		h.d.Fail(c, err)
		return
	}
	out, err := h.svc.Accrue(c.Request.Context(), appID, body)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// settle pays accrued copy fees to the trader and the business.
// @Summary Settle copy fees (service)
// @Description For the vendoring service's copy trading engine. Posts copy_fee_settlement: trader_amount plus business_amount (USDC base units) out of the business's copy fees payable, trader_amount into the trader's balance and business_amount into the business's fee revenue. ref is the engine's own name for the settlement; the posting is keyed by it, so a repeat returns the first transaction. More than the payable holds answers 402 insufficient_funds and nothing is posted. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:write and an Idempotency-Key.
// @Tags internal
// @Accept json
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Retry key"
// @Param request body Settlement true "The settlement"
// @Success 200 {object} Posted
// @Failure 400 {object} httperror.Response "Missing or invalid field"
// @Failure 402 {object} httperror.Response "The payable holds too little (insufficient_funds)"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business or trader"
// @Failure 409 {object} httperror.Response "The ref was used for a different settlement"
// @Router /internal/v1/apps/{app_id}/copy-fees/settlements [post]
func (h handler) settle(c *gin.Context) {
	appID, err := httpapi.ParamAppID(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var body Settlement
	if err := httpapi.Bind(c, &body); err != nil {
		h.d.Fail(c, err)
		return
	}
	out, err := h.svc.Settle(c.Request.Context(), appID, body)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// fillPageOf reads the after, after_ref and limit query values of the fill feed.
func fillPageOf(c *gin.Context) (FillPage, error) {
	page := FillPage{AfterRef: c.Query("after_ref"), Limit: maxFillPage}
	if raw := c.Query("after"); raw != "" {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return page, httperror.BadRequest("after must be an RFC 3339 time")
		}
		page.AfterAt = at.UTC()
	}
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxFillPage {
			return page, httperror.BadRequest("limit must be between 1 and " + strconv.Itoa(maxFillPage))
		}
		page.Limit = n
	}
	return page, nil
}
