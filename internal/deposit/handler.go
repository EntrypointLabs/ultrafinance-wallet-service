// The routes of this package: GET /v1/treasury/unattributed lists, for the API key's own app, the transfers that
// reached one of its addresses but were not credited, and the vendoring console reads the same list under
// /internal/v1/apps/:app_id/unattributed; GET /admin/v1/unattributed lists them for staff across every business,
// with how each was settled and how its returns went. All are newest first with keyset paging.

package deposit

import (
	"net/http"
	"slices"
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

// ReturnView is one attempt at sending an unattributed transfer back to its sender.
type ReturnView struct {
	MovementID  uuid.UUID  `json:"movement_id"`
	Status      string     `json:"status"`
	FailureCode *string    `json:"failure_code,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// StaffUnattributedView is an unattributed transfer as staff see it: whose it is, how it was settled and every return attempt, oldest first.
type StaffUnattributedView struct {
	UnattributedView
	AppID            *int         `json:"app_id,omitempty"`
	PlatformWalletID *uuid.UUID   `json:"platform_wallet_id,omitempty"`
	Attribution      string       `json:"attribution"`
	Returns          []ReturnView `json:"returns"`
}

// staffAttributions are the attributions the staff list shows: still waiting, credited by staff, or sent back.
var staffAttributions = []string{"unattributed", "claimed", "returned"}

// AppOf reads the business an API key or internal service request acts for.
type AppOf func(c *gin.Context) (int, error)

// Module returns this package's routes, reading the calling business with appOf.
func Module(appOf AppOf) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		list := listHandler(d, appOf)
		r.API.GET("/treasury/unattributed", apikey.RequireScope(kitkey.ScopeTreasuryRead), list)
		r.Internal.GET("/apps/:app_id/unattributed", httpapi.RequireVendoringApp(d), serviceList(list))
		r.Admin.GET("/unattributed", httpapi.RequireStaff(d), staffListHandler(d))
	}
}

// serviceList returns the handler of GET /internal/v1/apps/{app_id}/unattributed, which answers like list.
// @Summary List a business's unattributed transfers (service)
// @Description For the vendoring console. Same paging and response as GET /v1/treasury/unattributed. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[UnattributedView]
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/unattributed [get]
func serviceList(list gin.HandlerFunc) gin.HandlerFunc {
	return list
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
func listHandler(d httpapi.Deps, appOf AppOf) gin.HandlerFunc {
	return func(c *gin.Context) {
		appID, err := appOf(c)
		if err != nil {
			d.Fail(c, err)
			return
		}
		page, err := httpapi.PageOf(c)
		if err != nil {
			d.Fail(c, err)
			return
		}
		f := unattributedFilter{AppID: &appID, Attributions: []string{"unattributed"}}
		rows, err := listUnattributed(c.Request.Context(), d.DB.DB, f, page)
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

// staffListHandler returns the handler that lists unattributed transfers of every business for staff.
// @Summary List unattributed transfers
// @Description Transfers nobody asked for, across every business, newest first: still waiting (unattributed), credited by staff (claimed) or sent back (returned). Each lists its return attempts, oldest first; the next retry is attempt len(returns)+1. Any staff member may read.
// @Tags unattributed
// @Produce json
// @Security StaffAuth
// @Param attribution query string false "Only this attribution" Enums(unattributed, claimed, returned)
// @Param app_id query int false "Only this business"
// @Param chain_id query string false "Only this chain"
// @Param from query string false "Only transfers seen at or after this RFC 3339 time"
// @Param to query string false "Only transfers seen before this RFC 3339 time"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[StaffUnattributedView]
// @Failure 400 {object} httperror.Response "Invalid filter or page"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/unattributed [get]
func staffListHandler(d httpapi.Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		f, err := staffFilter(c)
		if err != nil {
			d.Fail(c, err)
			return
		}
		page, err := httpapi.PageOf(c)
		if err != nil {
			d.Fail(c, err)
			return
		}
		ctx := c.Request.Context()
		rows, err := listUnattributed(ctx, d.DB.DB, f, page)
		if err != nil {
			d.Fail(c, err)
			return
		}
		list := httpapi.NewList(rows, page, func(r model.OnchainTransfer) uuid.UUID { return r.ID }, toStaffView)
		ids := make([]uuid.UUID, 0, len(list.Items))
		for _, item := range list.Items {
			ids = append(ids, item.ID)
		}
		if len(ids) > 0 {
			returns, err := listReturns(ctx, d.DB.DB, ids)
			if err != nil {
				d.Fail(c, err)
				return
			}
			addReturns(list.Items, returns)
		}
		c.JSON(http.StatusOK, list)
	}
}

// staffFilter reads the staff list's filters from the query string.
func staffFilter(c *gin.Context) (unattributedFilter, error) {
	f := unattributedFilter{Attributions: staffAttributions, ChainID: c.Query("chain_id")}
	if raw := c.Query("attribution"); raw != "" {
		if !slices.Contains(staffAttributions, raw) {
			return f, httperror.BadRequest("attribution must be unattributed, claimed or returned")
		}
		f.Attributions = []string{raw}
	}
	var err error
	if f.AppID, err = httpapi.QueryAppID(c); err != nil {
		return f, err
	}
	f.Window, err = httpapi.WindowOf(c)
	return f, err
}

// addReturns adds each return movement to the transfer it sends back, keeping the movements' order.
func addReturns(items []StaffUnattributedView, returns []model.Movement) {
	at := make(map[uuid.UUID]int, len(items))
	for i, item := range items {
		at[item.ID] = i
	}
	for _, m := range returns {
		if i, ok := at[*m.ReturnOnchainTransferID]; ok {
			items[i].Returns = append(items[i].Returns, ReturnView{
				MovementID: m.ID, Status: m.Status, FailureCode: m.FailureCode, CompletedAt: m.CompletedAt, CreatedAt: m.CreatedAt,
			})
		}
	}
}

// toStaffView turns a transfer row into its staff shape, with no returns yet.
func toStaffView(r model.OnchainTransfer) StaffUnattributedView {
	return StaffUnattributedView{
		UnattributedView: toView(r), AppID: r.AppID, PlatformWalletID: r.PlatformWalletID, Attribution: r.Attribution,
		Returns: []ReturnView{},
	}
}
