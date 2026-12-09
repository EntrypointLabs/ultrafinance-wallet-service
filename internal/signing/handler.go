// Serves POST /internal/v1/apps/:app_id/customers/:id/hyperliquid/sign for the routing service, which alone holds the
// hyperliquid:sign scope: one msgpack-packed action and nonce in, the customer's signature out; the same nonce replays
// the same signature and refuses a different action. GET .../hyperliquid/accounts/:address finds an account's customer,
// and staff read and set each business's price band and signing rate here.

package signing

import (
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// These name the refusal and the headers that tell the routing service to lower an account's leverage before retrying.
const (
	CodeLeverageAboveCap = "leverage_above_cap"
	HeaderLeverageAsset  = "X-Leverage-Asset"
	HeaderLeverageCap    = "X-Leverage-Cap"
	CodeBuilderFee       = "builder_fee_mismatch"
	CodeBuilderMissing   = "builder_missing"
	HeaderBuilderAddress = "X-Builder-Address"
	HeaderBuilderFee     = "X-Builder-Fee"
)

// TradeSignBody is the request: the action packed with msgpack exactly as Hyperliquid hashes it, in base64, and its nonce.
type TradeSignBody struct {
	Action string `json:"action" binding:"required"`
	Nonce  int64  `json:"nonce" binding:"required"`
}

// TradeSignView is the reply: the account that signed, the action type and nonce, and the r, s and v of the signature.
type TradeSignView struct {
	Account   string                `json:"account"`
	Type      string                `json:"type"`
	Nonce     int64                 `json:"nonce"`
	Signature hyperliquid.Signature `json:"signature"`
}

// tradeHandler serves the trade signing route.
type tradeHandler struct {
	deps   httpapi.Deps
	signer *TradeSigner
}

// TradeModule registers the internal route the routing service calls to have a customer's trading action signed,
// and the staff routes for each business's trading limits.
func TradeModule(signer *TradeSigner) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := tradeHandler{deps: d, signer: signer}
		r.Internal.POST("/apps/:app_id/customers/:id/hyperliquid/sign", httpapi.RequireServiceScope(d, httpapi.ScopeHyperliquidSign), h.sign)
		r.Internal.GET("/hyperliquid/accounts/:address", httpapi.RequireServiceScope(d, httpapi.ScopeHyperliquidSign), h.account)
		r.Admin.GET("/apps/:app_id/trading-limits", httpapi.RequireStaff(d), h.getLimits)
		r.Admin.PUT("/apps/:app_id/trading-limits", append(d.Strict(httpapi.LimitStaffSign), httpapi.RequireStaff(d, httpapi.StaffAdmin, httpapi.StaffRisk), h.setLimits)...)
	}
}

// sign has the customer's wallet sign one Hyperliquid trading action.
//
// @Summary  Sign a customer's Hyperliquid trading action
// @Tags     internal
// @Accept   json
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    id path string true "Customer id"
// @Param    body body TradeSignBody true "Packed action and nonce"
// @Success  200 {object} TradeSignView
// @Failure  409 {object} httperror.Response "Nonce already used for a different action"
// @Failure  422 {object} httperror.Response "Not a trading action, a bad nonce, or outside the business's trading rules (code trade_refused, or order_above_cap, daily_turnover_exceeded or price_outside_band for those limits); code leverage_above_cap with X-Leverage-Asset and X-Leverage-Cap when the account's leverage must be lowered first; code builder_fee_mismatch with X-Builder-Address and X-Builder-Fee (both absent when the order must carry no builder) when the order's builder fee is not the customer's"
// @Failure  429 {object} httperror.Response "The business is signing too quickly, or another order for this customer is being signed; see Retry-After"
// @Failure  503 {object} httperror.Response "Venue prices or leverage could not be read (code market_data_unavailable), or the shared signing rate store is down (code unavailable); nothing was signed"
// @Failure  403 {object} httperror.Response "Service token lacks the hyperliquid:sign scope"
// @Failure  423 {object} httperror.Response "Business paused (code signing_paused), customer not active (code customer_inactive), or the account has an open reconciliation mismatch (code signing_refused)"
// @Security ServiceAuth
// @Router   /internal/v1/apps/{app_id}/customers/{id}/hyperliquid/sign [post]
func (h tradeHandler) sign(c *gin.Context) {
	appID, err := strconv.Atoi(c.Param("app_id"))
	if err != nil || appID < 1 {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return
	}
	customerID, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var body TradeSignBody
	if err := httpapi.Bind(c, &body); err != nil {
		h.deps.Fail(c, err)
		return
	}
	packed, err := base64.StdEncoding.DecodeString(body.Action)
	if err != nil {
		h.deps.Fail(c, httperror.BadRequest("action must be base64"))
		return
	}
	out, err := h.signer.Sign(WithMeta(c.Request.Context(), Meta{Caller: serviceCaller(c)}), TradeRequest{AppID: appID, CustomerID: customerID, Action: packed, Nonce: body.Nonce})
	if err != nil {
		setRetryAfter(c, err)
		var above LeverageAboveCapError
		if errors.As(err, &above) {
			c.Header(HeaderLeverageAsset, strconv.Itoa(above.Asset))
			c.Header(HeaderLeverageCap, above.Cap.Floor().String())
		}
		var builder BuilderFeeMismatchError
		if errors.As(err, &builder) && builder.Want.Fee > 0 {
			c.Header(HeaderBuilderAddress, builder.Want.Address)
			c.Header(HeaderBuilderFee, strconv.Itoa(builder.Want.Fee))
		}
		h.deps.Fail(c, tradeError(err))
		return
	}
	c.JSON(http.StatusOK, TradeSignView{Account: out.Account, Type: out.Type, Nonce: out.Nonce, Signature: out.Signature})
}

// TradingAccountView names the business and customer that own a Hyperliquid account, and the builder its orders carry.
type TradingAccountView struct {
	AppID      int          `json:"app_id"`
	CustomerID string       `json:"customer_id"`
	Builder    *BuilderView `json:"builder,omitempty"`
}

// BuilderView is the builder an account's orders must name and its fee in tenths of a basis point; absent means no builder.
type BuilderView struct {
	Address string `json:"address"`
	Fee     int    `json:"fee"`
}

// account returns the business and customer that own a Hyperliquid account address.
//
// @Summary  Find the customer behind a Hyperliquid account
// @Description Lets the routing service turn the account it trades for into the business and customer the sign route needs, and tells it the builder and fee the account's orders must carry now (none when absent). The fee can change: the sign route answers builder_fee_mismatch with the current terms.
// @Tags     internal
// @Produce  json
// @Param    address path string true "Hyperliquid account address"
// @Success  200 {object} TradingAccountView
// @Failure  404 {object} httperror.Response "No customer has this Hyperliquid account"
// @Failure  403 {object} httperror.Response "Service token lacks the hyperliquid:sign scope"
// @Security ServiceAuth
// @Router   /internal/v1/hyperliquid/accounts/{address} [get]
func (h tradeHandler) account(c *gin.Context) {
	address := c.Param("address")
	if !common.IsHexAddress(address) {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return
	}
	acc, err := h.signer.TradingCustomer(c.Request.Context(), address)
	if err != nil {
		h.deps.Fail(c, tradeError(err))
		return
	}
	view := TradingAccountView{AppID: acc.AppID, CustomerID: acc.CustomerID.String()}
	if acc.Builder.Fee > 0 {
		view.Builder = &BuilderView{Address: acc.Builder.Address, Fee: acc.Builder.Fee}
	}
	c.JSON(http.StatusOK, view)
}

// setRetryAfter tells the caller how long to wait when err refuses a business signing too quickly or a customer's turnover lock is busy.
func setRetryAfter(c *gin.Context, err error) {
	var limited RateLimitedError
	switch {
	case errors.As(err, &limited):
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(limited.Wait.Seconds()))))
	case errors.Is(err, ErrTurnoverBusy):
		c.Header("Retry-After", "1")
	}
}

// serviceCaller names the service whose token signed in, for the signature record.
func serviceCaller(c *gin.Context) string {
	if claims, ok := auth.ClaimsFrom(c); ok {
		return "service:" + claims.Subject
	}
	return callerSystem
}

// These are the codes of a refused trade signature that is not about the order itself.
const (
	CodeTradeRefused          = "trade_refused"
	CodeSigningPaused         = "signing_paused"
	CodeCustomerInactive      = "customer_inactive"
	CodeSigningRefused        = "signing_refused"
	CodeMarketDataUnavailable = "market_data_unavailable"
	CodeUnavailable           = "unavailable"
)

// plain returns an error's text without this package's prefix, as a caller reads it.
func plain(err error) string {
	return strings.ReplaceAll(err.Error(), "signing: ", "")
}

// tradeError turns a refusal from the trade signer into the HTTP error the caller sees, each with its own stable code and a message that names nothing internal; a refusal that rests on the business's settings, the market or the account is marked transient, since nothing was signed.
func tradeError(err error) error {
	limit, isLimit := errors.AsType[LimitError](err)
	switch {
	case errors.Is(err, hyperliquid.ErrNotTradeAction), errors.Is(err, hyperliquid.ErrBadTradeNonce):
		return httperror.Unprocessable(err.Error()).Wrap(err)
	case errors.Is(err, ErrBuilderFee):
		return httperror.New(http.StatusUnprocessableEntity, CodeBuilderFee, plain(err)).AsTransient().Wrap(err)
	case errors.Is(err, ErrBuilderMissing):
		return httperror.New(http.StatusUnprocessableEntity, CodeBuilderMissing, plain(ErrBuilderMissing)).AsTransient().Wrap(err)
	case errors.As(err, new(LeverageAboveCapError)):
		return httperror.New(http.StatusUnprocessableEntity, CodeLeverageAboveCap, plain(err)).AsTransient().Wrap(err)
	case isLimit:
		return httperror.New(http.StatusUnprocessableEntity, limit.Code, plain(err)).AsTransient().Wrap(err)
	case errors.Is(err, ErrTradeRefused):
		return httperror.New(http.StatusUnprocessableEntity, CodeTradeRefused, plain(err)).AsTransient().Wrap(err)
	case errors.Is(err, ErrMarketDataUnavailable):
		return httperror.Unavailable(CodeMarketDataUnavailable, plain(ErrMarketDataUnavailable)).Wrap(err)
	case errors.Is(err, ErrPredictionVenuesUnavailable):
		return httperror.Unavailable(CodePredictionVenuesUnavailable, plain(ErrPredictionVenuesUnavailable)).Wrap(err)
	case errors.Is(err, ErrRateStoreUnavailable):
		return httperror.Unavailable(CodeUnavailable, plain(ErrRateStoreUnavailable)).Wrap(err)
	case errors.As(err, new(RateLimitedError)), errors.Is(err, ErrTurnoverBusy):
		return httperror.New(http.StatusTooManyRequests, middleware.CodeRateLimited, plain(err)).Wrap(err)
	case errors.Is(err, providercall.ErrKeyReused):
		return httperror.Conflict("this nonce was already signed for a different action").Wrap(err)
	case errors.Is(err, ErrSigningPaused):
		return httperror.New(http.StatusLocked, CodeSigningPaused, "trading is paused for this business").AsTransient().Wrap(err)
	case errors.Is(err, ErrCustomerNotActive):
		return httperror.New(http.StatusLocked, CodeCustomerInactive, "this customer is not active, so nothing is signed for them").AsTransient().Wrap(err)
	case errors.Is(err, ErrReconciliationMismatch):
		return httperror.New(http.StatusLocked, CodeSigningRefused, "signing is on hold for this wallet while its balance is being checked").AsTransient().Wrap(err)
	case errors.Is(err, ErrNoTradingAccount):
		return httperror.NotFound("the customer has no live account on this venue").Wrap(err)
	}
	return err
}

// TradingLimitsBody sets a business's price band, signing rate, largest order and daily turnover per customer in USDC; empty means the default.
type TradingLimitsBody struct {
	PriceBandBps         *int             `json:"price_band_bps" binding:"omitempty,min=1,max=5000"`
	SignRPS              *float64         `json:"sign_rps" binding:"omitempty,gt=0,max=1000"`
	SignBurst            *int             `json:"sign_burst" binding:"omitempty,min=1,max=10000"`
	MaxOrderUSDC         *decimal.Decimal `json:"max_order_usdc" swaggertype:"string"`
	MaxDailyTurnoverUSDC *decimal.Decimal `json:"max_daily_turnover_usdc" swaggertype:"string"`
	Reason               string           `json:"reason" binding:"required,max=500"`
}

// TradingLimitsView is a business's trading limits as they apply now, defaults filled in.
type TradingLimitsView struct {
	AppID                int             `json:"app_id"`
	PriceBandBps         int             `json:"price_band_bps"`
	SignRPS              float64         `json:"sign_rps"`
	SignBurst            int             `json:"sign_burst"`
	MaxOrderUSDC         decimal.Decimal `json:"max_order_usdc" swaggertype:"string"`
	MaxDailyTurnoverUSDC decimal.Decimal `json:"max_daily_turnover_usdc" swaggertype:"string"`
}

// appParam reads the business id from the URL, answering 404 for anything that is not one.
func (h tradeHandler) appParam(c *gin.Context) (int, bool) {
	appID, err := strconv.Atoi(c.Param("app_id"))
	if err != nil || appID < 1 {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return 0, false
	}
	return appID, true
}

// getLimits returns a business's trading limits.
//
// @Summary  Get a business's trading limits
// @Description Any staff member. The price band, signing rate, largest order on any venue and daily turnover per customer the trade signer applies, defaults filled in.
// @Tags     admin
// @Produce  json
// @Param    app_id path int true "Business id"
// @Success  200 {object} TradingLimitsView
// @Security StaffAuth
// @Router   /admin/v1/apps/{app_id}/trading-limits [get]
func (h tradeHandler) getLimits(c *gin.Context) {
	appID, ok := h.appParam(c)
	if !ok {
		return
	}
	limits, err := h.signer.limits.limitsFor(c.Request.Context(), appID)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, TradingLimitsView{
		AppID: appID, PriceBandBps: limits.BandBps, SignRPS: limits.SignRPS, SignBurst: limits.SignBurst,
		MaxOrderUSDC: limits.MaxOrderUSDC, MaxDailyTurnoverUSDC: limits.MaxDailyTurnoverUSDC,
	})
}

// setLimits sets a business's price band, signing rate and USDC caps.
//
// @Summary  Set a business's trading limits
// @Description Admin or risk staff. Replaces the business's price band, signing rate, largest order on any venue (max_order_usdc) and USDC a customer's signed orders may move in 24 hours (max_daily_turnover_usdc), both decimal strings; an empty field returns it to the default. Safe to repeat: the same body leaves the same limits and records each change once.
// @Tags     admin
// @Accept   json
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    body body TradingLimitsBody true "New limits"
// @Success  200 {object} TradingLimitsView
// @Failure  404 {object} httperror.Response "No such business"
// @Failure  422 {object} httperror.Response "A limit is out of range"
// @Security StaffAuth
// @Router   /admin/v1/apps/{app_id}/trading-limits [put]
func (h tradeHandler) setLimits(c *gin.Context) {
	appID, ok := h.appParam(c)
	if !ok {
		return
	}
	staff, ok := httpapi.StaffFrom(c)
	if !ok {
		h.deps.Fail(c, httperror.Forbidden("forbidden"))
		return
	}
	var body TradingLimitsBody
	if err := httpapi.Bind(c, &body); err != nil {
		h.deps.Fail(c, err)
		return
	}
	if body.MaxOrderUSDC != nil && !body.MaxOrderUSDC.IsPositive() {
		h.deps.Fail(c, httperror.Unprocessable("max_order_usdc must be positive"))
		return
	}
	if body.MaxDailyTurnoverUSDC != nil && !body.MaxDailyTurnoverUSDC.IsPositive() {
		h.deps.Fail(c, httperror.Unprocessable("max_daily_turnover_usdc must be positive"))
		return
	}
	in := AppTradingLimits{
		PriceBandBps: body.PriceBandBps, SignRPS: body.SignRPS, SignBurst: body.SignBurst,
		MaxOrderUSDC: body.MaxOrderUSDC, MaxDailyTurnoverUSDC: body.MaxDailyTurnoverUSDC,
	}
	if err := SetAppTradingLimits(c.Request.Context(), h.deps.DB.DB, appID, staff.ID, in, body.Reason); err != nil {
		h.deps.Fail(c, err)
		return
	}
	h.getLimits(c)
}
