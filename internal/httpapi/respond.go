// Helpers every handler shares. NewErrorMapper maps known errors to statuses, including the ledger's refusals (402 below
// zero, 409 reused key, 423 frozen account, 403 staff-only, 422 otherwise). Bind, RetryKey, ParamID and PageOf read
// requests; WindowOf and QueryAppID read the from, to and app_id filters of staff lists. NewList builds a list reply
// from one row more than the page size, using the last kept id as the next cursor.

package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the query parameter names and limits used when paging through a list.
const (
	limitParam   = "limit"
	afterParam   = "after"
	DefaultLimit = 50
	MaxLimit     = 200
)

// These are the error codes sent when the ledger refuses a posting, and when a write needs platform setup that is not finished.
const (
	CodeInsufficientFunds = "insufficient_funds"
	CodeAccountFrozen     = "account_frozen"
	CodeFeeUnavailable    = "fee_estimate_unavailable"
	CodeNotConfigured     = "not_configured"
)

// NotConfigured builds the 503 a write answers while the platform wallets it needs are not set up; nothing is stored for the retry key, so the same request succeeds once setup is finished.
func NotConfigured(cause error) *httperror.Error {
	return httperror.Unavailable(CodeNotConfigured, "moving money is not available yet: the platform wallets for this chain are not set up").Wrap(cause)
}

// List is the reply shape for every paged list: the items and the cursor for the next page, if any.
type List[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next,omitempty"`
}

// NewErrorMapper sets up which HTTP status and error code each known error turns into.
func NewErrorMapper() *httperror.Mapper {
	m := httperror.NewMapper()
	m.Register(auth.ErrUnauthenticated, http.StatusUnauthorized, httperror.CodeUnauthorized)
	m.Register(auth.ErrForbidden, http.StatusForbidden, httperror.CodeForbidden)
	m.Register(store.ErrNotFound, http.StatusNotFound, httperror.CodeNotFound)
	m.Register(store.ErrConflict, http.StatusConflict, httperror.CodeConflict)
	m.Register(store.ErrInvalid, http.StatusUnprocessableEntity, httperror.CodeUnprocessable)
	m.Register(ledger.ErrInsufficientFunds, http.StatusPaymentRequired, CodeInsufficientFunds)
	m.Register(ledger.ErrKeyReused, http.StatusConflict, httperror.CodeConflict)
	m.Register(ledger.ErrAccountNotOpen, http.StatusLocked, CodeAccountFrozen)
	m.Register(ledger.ErrStaffOnly, http.StatusForbidden, httperror.CodeForbidden)
	m.Register(ledger.ErrRefused, http.StatusUnprocessableEntity, httperror.CodeUnprocessable)
	m.Register(fees.ErrEstimateUnavailable, http.StatusServiceUnavailable, CodeFeeUnavailable)
	return m
}

// Bind reads the JSON body into v and checks its binding rules, returning a bad request error if either fails.
func Bind(c *gin.Context, v any) error {
	if err := c.ShouldBindJSON(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return httperror.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
		}
		return httperror.BadRequest("invalid request body: " + err.Error())
	}
	return nil
}

// IdempotencyHeader is the header that carries a write's retry key.
const IdempotencyHeader = "Idempotency-Key"

// maxRetryKey is the longest retry key a write accepts.
const maxRetryKey = 255

// RetryKey reads the required Idempotency-Key header, trimmed, and refuses one that is missing or over 255 characters.
func RetryKey(c *gin.Context) (string, error) {
	key := strings.TrimSpace(c.GetHeader(IdempotencyHeader))
	if key == "" || len(key) > maxRetryKey {
		return "", httperror.BadRequest("Idempotency-Key header is required and at most 255 characters")
	}
	return key, nil
}

// ParamID reads a UUID from the URL and returns a not found error when it is not one.
func ParamID(c *gin.Context, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil {
		return uuid.Nil, httperror.NotFound("not found")
	}
	return id, nil
}

// ParamAppID reads a business id from the app_id URL parameter and returns a not found error when it is not one.
func ParamAppID(c *gin.Context) (int, error) {
	appID, err := strconv.Atoi(c.Param("app_id"))
	if err != nil || appID < 1 {
		return 0, httperror.NotFound("not found")
	}
	return appID, nil
}

// PageOf reads the limit and after query parameters into a page request.
func PageOf(c *gin.Context) (store.Page, error) {
	page := store.Page{Limit: DefaultLimit}
	if raw := c.Query(limitParam); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxLimit {
			return page, httperror.BadRequest("limit must be between 1 and " + strconv.Itoa(MaxLimit))
		}
		page.Limit = n
	}
	if raw := c.Query(afterParam); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return page, httperror.BadRequest("after must be an id returned as next")
		}
		page.After = id
	}
	return page, nil
}

// Window is the optional time range a list is narrowed to: From inclusive, To exclusive.
type Window struct {
	From *time.Time
	To   *time.Time
}

// WindowOf reads the optional from and to query parameters as RFC 3339 times.
func WindowOf(c *gin.Context) (Window, error) {
	var w Window
	for name, dst := range map[string]**time.Time{"from": &w.From, "to": &w.To} {
		if raw := c.Query(name); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return w, httperror.BadRequest(name + " must be an RFC 3339 time")
			}
			*dst = &t
		}
	}
	return w, nil
}

// Narrow keeps only the rows of q whose column falls inside the window.
func (w Window) Narrow(q *bun.SelectQuery, column string) *bun.SelectQuery {
	if w.From != nil {
		q = q.Where("? >= ?", bun.Ident(column), *w.From)
	}
	if w.To != nil {
		q = q.Where("? < ?", bun.Ident(column), *w.To)
	}
	return q
}

// QueryAppID reads the optional app_id query parameter and refuses one that is not a business id.
func QueryAppID(c *gin.Context) (*int, error) {
	raw := c.Query("app_id")
	if raw == "" {
		return nil, nil
	}
	id, err := strconv.Atoi(raw)
	if err != nil || id < 1 {
		return nil, httperror.BadRequest("app_id must be a business id")
	}
	return &id, nil
}

// CustomerIDs reads the 1 to MaxLimit customer ids repeated in the customer_id query parameter.
func CustomerIDs(c *gin.Context) ([]uuid.UUID, error) {
	raw := c.QueryArray("customer_id")
	if len(raw) == 0 || len(raw) > MaxLimit {
		return nil, httperror.BadRequest("customer_id must be given 1 to " + strconv.Itoa(MaxLimit) + " times")
	}
	ids := make([]uuid.UUID, len(raw))
	for i, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, httperror.BadRequest("customer_id must be a customer id")
		}
		ids[i] = id
	}
	return ids, nil
}

// NewList builds a list reply from rows fetched with one extra row, using id to name the cursor row.
func NewList[R, T any](rows []R, page store.Page, id func(R) uuid.UUID, convert func(R) T) List[T] {
	next := ""
	if len(rows) > page.Limit {
		rows = rows[:page.Limit]
		next = id(rows[len(rows)-1]).String()
	}
	items := make([]T, 0, len(rows))
	for _, row := range rows {
		items = append(items, convert(row))
	}
	return List[T]{Items: items, Next: next}
}

// CreatedStatus returns 201 when a write made something new and 200 when a retry found it already there.
func CreatedStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}
