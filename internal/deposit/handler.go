// The business-facing route of this package: GET /v1/treasury/unattributed lists, for the API key's own app,
// the transfers that reached one of its addresses but were not credited, newest first with keyset paging.

package deposit

import (
	"net/http"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// UnattributedView is one unattributed transfer as the API shows it.
type UnattributedView struct {
	ID           uuid.UUID    `json:"id"`
	ChainID      string       `json:"chain_id"`
	TxHash       string       `json:"tx_hash"`
	FromAddress  string       `json:"from_address"`
	ToAddress    string       `json:"to_address"`
	TokenAddress *string      `json:"token_address,omitempty"`
	AssetID      *int         `json:"asset_id,omitempty"`
	Amount       model.Amount `json:"amount"`
	Status       string       `json:"status"`
	SeenAt       time.Time    `json:"seen_at"`
	ConfirmedAt  *time.Time   `json:"confirmed_at,omitempty"`
}

// Register adds this package's routes to the service.
func Register(d httpapi.Deps, r httpapi.Routes) {
	r.API.GET("/treasury/unattributed", apikey.RequireScope(kitkey.ScopeTreasuryRead), listHandler(d))
}

// listHandler returns the handler that lists the caller's unattributed transfers.
// @Summary List unattributed transfers
// @Description Transfers that reached one of the business's addresses but were not credited, newest first. Staff claim or return them.
// @Tags treasury
// @Produce json
// @Security APIKeyAuth
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[UnattributedView]
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks treasury:read"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/treasury/unattributed [get]
func listHandler(d httpapi.Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		caller, ok := apikey.Caller(c.Request.Context())
		if !ok {
			d.Fail(c, httperror.Unauthorized("unauthorized"))
			return
		}
		page, err := httpapi.PageOf(c)
		if err != nil {
			d.Fail(c, err)
			return
		}
		rows, err := listUnattributed(c.Request.Context(), d.DB.DB, caller.App.AppID, page)
		if err != nil {
			d.Fail(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.NewList(rows, page, func(r model.OnchainTransfer) uuid.UUID { return r.ID }, toView))
	}
}

// toView turns a transfer row into its API shape.
func toView(r model.OnchainTransfer) UnattributedView {
	return UnattributedView{
		ID: r.ID, ChainID: r.ChainID, TxHash: r.TxHash, FromAddress: r.FromAddress, ToAddress: r.ToAddress,
		TokenAddress: r.TokenAddress, AssetID: r.AssetID, Amount: r.Amount, Status: r.Status, SeenAt: r.SeenAt,
		ConfirmedAt: r.ConfirmedAt,
	}
}
