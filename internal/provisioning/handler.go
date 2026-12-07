// Serves /v1/treasury/deposit-addresses: GET lists the business's USDC deposit addresses and never writes; POST
// makes the missing ones, behind an Idempotency-Key and an audit event. The app and actor come from the caller's
// API key through the CallerOf function passed in, so this package does not decide how callers sign in.

package provisioning

import (
	"net/http"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// Caller is the app a request acts for and who to name in the audit trail.
type Caller struct {
	AppID int
	Actor audit.Actor
}

// CallerOf returns the caller of a request that passed the API key guard.
type CallerOf func(c *gin.Context) (Caller, error)

// DepositAddressView is one deposit address as the API returns it.
type DepositAddressView struct {
	ID        uuid.UUID `json:"id"`
	ChainID   string    `json:"chain_id"`
	Address   string    `json:"address"`
	CreatedAt time.Time `json:"created_at"`
}

// DepositAddressList is the reply of the deposit address endpoint.
type DepositAddressList struct {
	Items []DepositAddressView `json:"items"`
}

// handler serves the provisioning routes.
type handler struct {
	deps   httpapi.Deps
	svc    *Service
	caller CallerOf
}

// Module returns the routes of this package; idempotent, if set, runs before the write.
func Module(svc *Service, caller CallerOf, idempotent gin.HandlerFunc) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{deps: d, svc: svc, caller: caller}
		r.API.GET("/treasury/deposit-addresses", apikey.RequireScope(kitkey.ScopeTreasuryRead), h.depositAddresses)
		writes := gin.HandlersChain{apikey.RequireSecret(), apikey.RequireScope(kitkey.ScopeTreasuryWrite)}
		if idempotent != nil {
			writes = append(writes, idempotent)
		}
		r.API.POST("/treasury/deposit-addresses", append(writes, h.createDepositAddresses)...)
	}
}

// depositAddresses lists the business's deposit addresses without making any.
// @Summary List deposit addresses
// @Description Returns the business's live USDC deposit addresses (Base and Solana). Nothing is created here; POST makes missing ones. Anything other than USDC sent to an address is held as unattributed.
// @Tags treasury
// @Produce json
// @Security APIKeyAuth
// @Success 200 {object} provisioning.DepositAddressList
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/treasury/deposit-addresses [get]
func (h handler) depositAddresses(c *gin.Context) {
	caller, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.ListDepositAddresses(c.Request.Context(), caller.AppID)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, depositList(rows))
}

// createDepositAddresses makes the business's missing deposit addresses and returns all of them.
// @Summary Create deposit addresses
// @Description Makes the business's USDC deposit address on every offered chain that has none yet, and returns them all. Safe to repeat: an existing address is returned as it is.
// @Tags treasury
// @Produce json
// @Security APIKeyAuth
// @Param Idempotency-Key header string true "Retry key"
// @Success 200 {object} provisioning.DepositAddressList
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks treasury:write"
// @Router /v1/treasury/deposit-addresses [post]
func (h handler) createDepositAddresses(c *gin.Context) {
	caller, err := h.caller(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.CreateDepositAddresses(c.Request.Context(), caller.AppID, caller.Actor)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, depositList(rows))
}

// depositList turns stored deposit addresses into the list the API returns.
func depositList(rows []model.BusinessDepositAddress) DepositAddressList {
	out := DepositAddressList{Items: make([]DepositAddressView, 0, len(rows))}
	for _, row := range rows {
		out.Items = append(out.Items, depositView(row))
	}
	return out
}

// depositView turns a stored deposit address into its API shape.
func depositView(row model.BusinessDepositAddress) DepositAddressView {
	return DepositAddressView{ID: row.ID, ChainID: row.ChainID, Address: row.Address, CreatedAt: row.CreatedAt}
}
