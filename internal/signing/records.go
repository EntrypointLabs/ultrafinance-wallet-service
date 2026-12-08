// Reads the signature record over HTTP. Staff list every business's signatures at GET /admin/v1/signatures; a
// business lists its own at GET /v1/signatures with the movements:read scope, customer trades included. Both
// filter by customer, wallet, purpose, outcome and time, newest first, a keyset page at a time.

package signing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// RecordFilter narrows a list of signature records; empty fields match everything.
type RecordFilter struct {
	AppID      *int
	CustomerID *uuid.UUID
	Wallet     string
	Purpose    string
	Outcome    string
	From       *time.Time
	To         *time.Time
}

// RecordView is one signature record as the API returns it.
type RecordView struct {
	ID             uuid.UUID       `json:"id"`
	AttemptID      uuid.UUID       `json:"attempt_id"`
	OccurredAt     time.Time       `json:"occurred_at"`
	AppID          *int            `json:"app_id,omitempty"`
	ChainID        *string         `json:"chain_id,omitempty"`
	WalletAddress  *string         `json:"wallet_address,omitempty"`
	WalletKind     string          `json:"wallet_kind"`
	Purpose        string          `json:"purpose"`
	Outcome        string          `json:"outcome"`
	ReasonCode     *string         `json:"reason_code,omitempty"`
	Reason         *string         `json:"reason,omitempty"`
	MovementID     *uuid.UUID      `json:"movement_id,omitempty"`
	LegID          *uuid.UUID      `json:"leg_id,omitempty"`
	CustomerID     *uuid.UUID      `json:"customer_id,omitempty"`
	ProviderCallID *uuid.UUID      `json:"provider_call_id,omitempty"`
	RequestHash    string          `json:"request_hash"`
	Summary        json.RawMessage `json:"summary" swaggertype:"object"`
	Signature      *string         `json:"signature,omitempty"`
	Caller         string          `json:"caller"`
	RequestID      *string         `json:"request_id,omitempty"`
}

// ToRecordView turns a signature record into its API view.
func ToRecordView(r model.SignatureRecord) RecordView {
	return RecordView{
		ID: r.ID, AttemptID: r.AttemptID, OccurredAt: r.OccurredAt, AppID: r.AppID, ChainID: r.ChainID,
		WalletAddress: r.WalletAddress, WalletKind: r.WalletKind, Purpose: r.Purpose, Outcome: r.Outcome,
		ReasonCode: r.ReasonCode, Reason: r.Reason, MovementID: r.MovementID, LegID: r.LegID, CustomerID: r.CustomerID,
		ProviderCallID: r.ProviderCallID, RequestHash: hexSig(r.RequestHash), Signature: r.Signature, Caller: r.Caller,
		RequestID: r.RequestID, Summary: r.Summary,
	}
}

// ListRecords returns up to page.Limit+1 signature records matching f, newest first, after the page's last id.
func ListRecords(ctx context.Context, db bun.IDB, f RecordFilter, page store.Page) ([]model.SignatureRecord, error) {
	var rows []model.SignatureRecord
	q := db.NewSelect().Model(&rows).OrderExpr("id desc").Limit(int64(page.Limit) + 1)
	if f.AppID != nil {
		q = q.Where("app_id = ?", *f.AppID)
	}
	if f.CustomerID != nil {
		q = q.Where("customer_id = ?", *f.CustomerID)
	}
	if f.Wallet != "" {
		q = q.Where("wallet_address = ?", strings.ToLower(f.Wallet))
	}
	if f.Purpose != "" {
		q = q.Where("purpose = ?", f.Purpose)
	}
	if f.Outcome != "" {
		q = q.Where("outcome = ?", f.Outcome)
	}
	if f.From != nil {
		q = q.Where("occurred_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("occurred_at < ?", *f.To)
	}
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("signing: list signature records: %w", err)
	}
	return rows, nil
}

// recordHandler serves the signature record routes.
type recordHandler struct {
	deps  httpapi.Deps
	appOf func(*gin.Context) (int, error)
}

// RecordModule registers GET /admin/v1/signatures for any active staff member and GET /v1/signatures for a
// business's API key with movements:read; appOf reads the calling business from a /v1 request.
func RecordModule(appOf func(*gin.Context) (int, error)) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := recordHandler{deps: d, appOf: appOf}
		r.Admin.GET("/signatures", httpapi.RequireStaff(d), h.staffList)
		r.API.GET("/signatures", apikey.RequireScope(kitkey.ScopeMovementsRead), h.appList)
	}
}

// staffList returns a page of every business's signature records, newest first.
//
// @Summary  List signature records
// @Tags     staff
// @Produce  json
// @Param    app_id query int false "Only this business"
// @Param    customer_id query string false "Only this customer"
// @Param    wallet query string false "Only this wallet address"
// @Param    purpose query string false "Only this purpose, such as trade, transfer, burn or reserve_proposal"
// @Param    outcome query string false "attempted, signed, failed, refused or proposed"
// @Param    from query string false "Only records at or after this RFC 3339 time"
// @Param    to query string false "Only records before this RFC 3339 time"
// @Param    limit query int false "Page size"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[RecordView]
// @Security BearerAuth
// @Router   /admin/v1/signatures [get]
func (h recordHandler) staffList(c *gin.Context) {
	f, err := recordFilter(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	if raw := c.Query("app_id"); raw != "" {
		id, err := strconv.Atoi(raw)
		if err != nil || id < 1 {
			h.deps.Fail(c, httperror.BadRequest("app_id must be a business id"))
			return
		}
		f.AppID = &id
	}
	h.list(c, f)
}

// appList returns a page of the calling business's signature records, its customers' trades included, newest first.
//
// @Summary  List signature records
// @Description  Lists your app's signature records, your customers' trades included, newest first. Filter by customer, wallet, purpose, outcome or time. Needs movements:read.
// @Tags     signatures
// @Produce  json
// @Param    customer_id query string false "Only this customer"
// @Param    wallet query string false "Only this wallet address"
// @Param    purpose query string false "Only this purpose, such as trade, transfer or burn"
// @Param    outcome query string false "attempted, signed, failed, refused or proposed"
// @Param    from query string false "Only records at or after this RFC 3339 time"
// @Param    to query string false "Only records before this RFC 3339 time"
// @Param    limit query int false "Page size"
// @Param    after query string false "The next value of the previous page"
// @Success  200 {object} httpapi.List[RecordView]
// @Security APIKeyAuth
// @Router   /v1/signatures [get]
func (h recordHandler) appList(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	f, err := recordFilter(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	f.AppID = &appID
	h.list(c, f)
}

// list writes one page of the records matching f.
func (h recordHandler) list(c *gin.Context, f RecordFilter) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := ListRecords(c.Request.Context(), h.deps.DB, f, page)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page,
		func(r model.SignatureRecord) uuid.UUID { return r.ID }, ToRecordView))
}

// recordFilter reads the filters both list routes share from the query string.
func recordFilter(c *gin.Context) (RecordFilter, error) {
	f := RecordFilter{Wallet: c.Query("wallet"), Purpose: c.Query("purpose"), Outcome: c.Query("outcome")}
	if raw := c.Query("customer_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return f, httperror.BadRequest("customer_id must be a customer id")
		}
		f.CustomerID = &id
	}
	for name, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if raw := c.Query(name); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return f, httperror.BadRequest(name + " must be an RFC 3339 time")
			}
			*dst = &t
		}
	}
	return f, nil
}
