// HTTP handlers for the staff ledger routes and the business statement routes. Each reads who is calling
// through the functions it was given, reads the id and body, calls the service and writes the reply. Staff
// postings that have no natural source id take the Idempotency-Key header as the source of their ledger key.

package staffledger

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
)

// These are the URL parameters and headers the routes read.
const (
	idParam           = "id"
	idempotencyHeader = "Idempotency-Key"
	maxKeyLength      = 255
)

// AppOf returns the app id of the business making an API request.
type AppOf func(c *gin.Context) (int, error)

// StaffOf returns the platform_user id of the staff member making an admin request.
type StaffOf func(c *gin.Context) (uuid.UUID, error)

// handler serves the staff ledger and business statement routes.
type handler struct {
	d          httpapi.Deps
	svc        *Service
	statements *Statements
	appOf      AppOf
	staffOf    StaffOf
}

// staff returns the calling staff member and the audit actor for them.
func (h handler) staff(c *gin.Context) (uuid.UUID, audit.Actor, error) {
	id, err := h.staffOf(c)
	if err != nil {
		return uuid.Nil, audit.Actor{}, err
	}
	return id, audit.Actor{Type: audit.ActorPlatformUser, ID: id.String()}, nil
}

// StaffFromRequest returns the staff member the route's role check loaded, refusing when there is none.
func StaffFromRequest(c *gin.Context) (uuid.UUID, error) {
	user, ok := httpapi.StaffFrom(c)
	if !ok {
		return uuid.Nil, auth.ErrForbidden
	}
	return user.ID, nil
}

// idempotencyKey reads the required Idempotency-Key header.
func idempotencyKey(c *gin.Context) (string, error) {
	return httpapi.RetryKey(c)
}

// reply writes v with status, or the error reply when err is set.
func (h handler) reply(c *gin.Context, status int, v any, err error) {
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(status, v)
}

// setStatus freezes, unfreezes or closes a ledger account.
// @Summary Set a ledger account status
// @Description Freezes, unfreezes or closes one ledger account through ledger_set_account_status, with an audit event. Needs the admin or risk role.
// @Tags ledger
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Ledger account id"
// @Param body body statusRequest true "New status and reason"
// @Success 200 {object} accountView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/ledger/accounts/{id}/status [post]
func (h handler) setStatus(c *gin.Context) {
	_, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in statusRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	account, err := h.svc.SetAccountStatus(c.Request.Context(), actor, id, in.Status, in.Reason)
	h.reply(c, http.StatusOK, toAccountView(account), err)
}

// withTarget reads the staff member, the id in the URL and the reason code body shared by several routes.
func (h handler) withTarget(c *gin.Context) (uuid.UUID, audit.Actor, uuid.UUID, reasonRequest, bool) {
	staff, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return uuid.Nil, actor, uuid.Nil, reasonRequest{}, false
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return uuid.Nil, actor, uuid.Nil, reasonRequest{}, false
	}
	var in reasonRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return uuid.Nil, actor, uuid.Nil, in, false
	}
	return staff, actor, id, in, true
}

// claim credits unattributed funds to the business they arrived for.
// @Summary Claim unattributed funds
// @Description Credits an unattributed transfer to the treasury of the business it arrived for and marks it claimed. Keyed by the transfer, so repeating it posts nothing new. Refused while a return of it could still pay, or once it was returned. Admin only.
// @Tags unattributed
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "On-chain transfer id"
// @Param body body reasonRequest true "Reason code"
// @Success 200 {object} postedView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/unattributed/{id}/claim [post]
func (h handler) claim(c *gin.Context) {
	staff, actor, id, in, ok := h.withTarget(c)
	if !ok {
		return
	}
	txID, err := h.svc.Claim(c.Request.Context(), actor, staff, id, in.ReasonCode)
	h.reply(c, http.StatusOK, postedView{TransactionID: txID}, err)
}

// requestReturn asks for unattributed funds to be sent back to their sender.
// @Summary Return unattributed funds
// @Description Sends an unattributed transfer back to its sender from the chain's 2-of-3 reserve, sweeping it there first if needed. Asking twice starts one return. Refused once the transfer was claimed. Admin only.
// @Tags unattributed
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "On-chain transfer id"
// @Param body body reasonRequest true "Reason code"
// @Success 202 {object} map[string]string
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "The transfer was already claimed for a business"
// @Failure 422 {object} httperror.Response "Not allowed in the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/unattributed/{id}/return [post]
func (h handler) requestReturn(c *gin.Context) {
	staff, actor, id, in, ok := h.withTarget(c)
	if !ok {
		return
	}
	err := h.svc.RequestReturn(c.Request.Context(), actor, staff, id, in.ReasonCode)
	h.reply(c, http.StatusAccepted, map[string]string{"status": "requested"}, err)
}

// retryReturn starts another attempt at a failed unattributed return.
// @Summary Retry a failed return
// @Description Starts attempt number `attempt` (2 for the first retry) of a failed unattributed return. Allowed only when every earlier attempt failed and its reserve proposal is closed, so two returns can never both pay; repeating the same attempt returns the same movement. Admin only.
// @Tags unattributed
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "On-chain transfer id"
// @Param body body retryRequest true "Attempt number and reason code"
// @Success 201 {object} retryView
// @Success 200 {object} retryView "The attempt already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "An earlier attempt has not failed, the attempt is not the next one, or the transfer was claimed"
// @Failure 422 {object} httperror.Response "Not allowed in the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/unattributed/{id}/return/retry [post]
func (h handler) retryReturn(c *gin.Context) {
	_, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in retryRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	mv, created, err := h.svc.RetryReturn(c.Request.Context(), actor, id, in.Attempt, in.ReasonCode)
	h.reply(c, httpapi.CreatedStatus(created), retryView{MovementID: mv.ID, Attempt: in.Attempt, Status: mv.Status}, err)
}

// reverse posts the mirror of a ledger transaction.
// @Summary Reverse a ledger transaction
// @Description Posts the exact mirror of a ledger transaction; a transaction can be reversed once. Admin only.
// @Tags ledger
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Ledger transaction id"
// @Param body body reasonRequest true "Reason code"
// @Success 200 {object} postedView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/ledger/transactions/{id}/reverse [post]
func (h handler) reverse(c *gin.Context) {
	staff, actor, id, in, ok := h.withTarget(c)
	if !ok {
		return
	}
	txID, err := h.svc.Reverse(c.Request.Context(), actor, staff, id, in.ReasonCode)
	h.reply(c, http.StatusOK, postedView{TransactionID: txID}, err)
}

// contribute records an equity contribution.
// @Summary Record an equity contribution
// @Description Records UltraFinance putting its own coins into one of its wallets. Admin only.
// @Tags ledger
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body EquityInput true "Wallet, asset, amount and reason"
// @Success 200 {object} postedView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/ledger/equity-contributions [post]
func (h handler) contribute(c *gin.Context) {
	staff, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	key, err := idempotencyKey(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in EquityInput
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	if in.Amount.Sign() <= 0 {
		h.d.Fail(c, httperror.BadRequest("amount must be positive"))
		return
	}
	txID, err := h.svc.Contribute(c.Request.Context(), actor, staff, key, in)
	h.reply(c, http.StatusOK, postedView{TransactionID: txID}, err)
}

// withdraw records a reserve withdrawal.
// @Summary Record a reserve withdrawal
// @Description Records UltraFinance taking its own money out of a reserve, from equity or revenue. Admin only.
// @Tags ledger
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body WithdrawalInput true "Wallet, asset, amount, source and reason"
// @Success 200 {object} postedView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 402 {object} httperror.Response "Not enough equity or revenue"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/ledger/reserve-withdrawals [post]
func (h handler) withdraw(c *gin.Context) {
	staff, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	key, err := idempotencyKey(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in WithdrawalInput
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	if in.Amount.Sign() <= 0 {
		h.d.Fail(c, httperror.BadRequest("amount must be positive"))
		return
	}
	txID, err := h.svc.Withdraw(c.Request.Context(), actor, staff, key, in)
	h.reply(c, http.StatusOK, postedView{TransactionID: txID}, err)
}

// resolve settles a reconciliation mismatch.
// @Summary Resolve a reconciliation mismatch
// @Description Posts a reconciliation_adjustment against reconciliation_difference and links it to the result. Admin only.
// @Tags reconciliation
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reconciliation result id"
// @Param body body ResolveInput true "Reason code and note"
// @Success 200 {object} resultView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reconciliation/results/{id}/resolve [post]
func (h handler) resolve(c *gin.Context) {
	staff, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in ResolveInput
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	result, err := h.svc.Resolve(c.Request.Context(), actor, staff, id, in)
	h.reply(c, http.StatusOK, toResultView(result), err)
}

// listResults lists reconciliation results, newest first, optionally by status.
// @Summary List reconciliation results
// @Description Newest first, optionally by status.
// @Tags reconciliation
// @Produce json
// @Security StaffAuth
// @Param status query string false "Only results with this status"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[resultView]
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reconciliation/results [get]
func (h handler) listResults(c *gin.Context) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.svc.Results(c.Request.Context(), c.Query("status"), page)
	list := httpapi.NewList(rows, page, func(r model.ReconciliationResult) uuid.UUID { return r.ID }, toResultView)
	h.reply(c, http.StatusOK, list, err)
}

// listRuns lists reconciliation runs, newest first, optionally by status, scope and start time.
// @Summary List reconciliation runs
// @Description Newest first, without the holdings each skipped; read one run for those. Any staff member may read.
// @Tags reconciliation
// @Produce json
// @Security StaffAuth
// @Param status query string false "Only runs with this status" Enums(running, balanced, mismatch, failed)
// @Param scope query string false "Only runs over this scope" Enums(all, chain, wallet, app)
// @Param from query string false "Only runs started at or after this RFC 3339 time"
// @Param to query string false "Only runs started before this RFC 3339 time"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[runSummaryView]
// @Failure 400 {object} httperror.Response "Invalid filter or page"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reconciliation/runs [get]
func (h handler) listRuns(c *gin.Context) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	window, err := httpapi.WindowOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	f := RunFilter{Status: c.Query("status"), Scope: c.Query("scope"), Window: window}
	rows, err := h.svc.Runs(c.Request.Context(), f, page)
	list := httpapi.NewList(rows, page, func(r model.ReconciliationRun) uuid.UUID { return r.ID }, toRunSummaryView)
	h.reply(c, http.StatusOK, list, err)
}

// startRun reconciles a scope now.
// @Summary Start a reconciliation run
// @Description Reconciles all accounts, a chain, a wallet or an app now. Holdings that could not be compared this run (a movement in flight, venue events not booked yet, a failed or timed-out read, or a mismatch that changed when read again) are listed under skipped; a skip is not a mismatch.
// @Tags reconciliation
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param body body runRequest true "Scope"
// @Success 200 {object} runView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reconciliation/runs [post]
func (h handler) startRun(c *gin.Context) {
	if _, _, err := h.staff(c); err != nil {
		h.d.Fail(c, err)
		return
	}
	var in runRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	key := strings.TrimSpace(c.GetHeader(idempotencyHeader))
	if len(key) > maxKeyLength {
		h.d.Fail(c, httperror.BadRequest("Idempotency-Key header is at most 255 characters"))
		return
	}
	run, err := h.svc.StartRun(c.Request.Context(), reconcile.Scope{Kind: in.Scope, Ref: in.ScopeRef, Key: key})
	h.replyRun(c, run, err)
}

// replyRun answers with a run and the holdings it skipped, or the error.
func (h handler) replyRun(c *gin.Context, run model.ReconciliationRun, err error) {
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	skips, err := h.svc.Skips(c.Request.Context(), run.ID)
	h.reply(c, http.StatusOK, toRunView(run, skips), err)
}

// getRun returns one reconciliation run.
// @Summary Get a reconciliation run
// @Tags reconciliation
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reconciliation run id"
// @Success 200 {object} runView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reconciliation/runs/{id} [get]
func (h handler) getRun(c *gin.Context) {
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	run, err := h.svc.Run(c.Request.Context(), id)
	h.replyRun(c, run, err)
}

// listPeriods lists accounting periods, newest first, optionally by status.
// @Summary List accounting periods
// @Description Newest first, paged by period number. Any staff member may read.
// @Tags ledger
// @Produce json
// @Security StaffAuth
// @Param status query string false "Only periods with this status" Enums(open, closing, closed)
// @Param limit query int false "Page size, 1 to 200"
// @Param after query int false "The next value of the previous page (a period number)"
// @Success 200 {object} httpapi.List[periodView]
// @Failure 400 {object} httperror.Response "Invalid filter or page"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/accounting-periods [get]
func (h handler) listPeriods(c *gin.Context) {
	limit, before, err := seqPage(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.svc.Periods(c.Request.Context(), c.Query("status"), limit, before)
	list := seqList(rows, limit, func(p model.AccountingPeriod) int64 { return int64(p.ID) }, toPeriodView)
	h.reply(c, http.StatusOK, list, err)
}

// openPeriod opens an accounting period, or returns the one with the same start and end.
// @Summary Open an accounting period
// @Description Opens a period, or returns the one with the same start and end. Admin only.
// @Tags ledger
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param body body periodRequest true "Start and end"
// @Success 201 {object} periodView
// @Success 200 {object} periodView "The period already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/accounting-periods [post]
func (h handler) openPeriod(c *gin.Context) {
	_, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in periodRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	period, created, err := h.svc.OpenPeriod(c.Request.Context(), actor, in.StartsAt, in.EndsAt)
	h.reply(c, httpapi.CreatedStatus(created), toPeriodView(period), err)
}

// closePeriod moves a period toward closed.
// @Summary Close an accounting period
// @Description Moves a period toward closed. Admin only.
// @Tags ledger
// @Produce json
// @Security StaffAuth
// @Param id path int true "Accounting period id"
// @Success 200 {object} periodView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/accounting-periods/{id}/close [post]
func (h handler) closePeriod(c *gin.Context) {
	staff, actor, err := h.staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := strconv.Atoi(c.Param(idParam))
	if err != nil {
		h.d.Fail(c, httperror.NotFound("not found"))
		return
	}
	period, err := h.svc.ClosePeriod(c.Request.Context(), actor, staff, id)
	h.reply(c, http.StatusOK, toPeriodView(period), err)
}

// treasury shows the calling business's balances.
// @Summary Treasury balances
// @Description The business's spendable treasury, fee revenue and what is held for payouts, per unit.
// @Tags treasury
// @Produce json
// @Security APIKeyAuth
// @Success 200 {object} treasuryReply
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks treasury:read"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/treasury [get]
func (h handler) treasury(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	balances, err := h.statements.Treasury(c.Request.Context(), appID)
	h.reply(c, http.StatusOK, treasuryReply{Balances: balances}, err)
}

// serviceTreasury shows one business's balances to another backend service.
// @Summary Treasury balances of a business (service)
// @Description For the vendoring console. Same response as GET /v1/treasury. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} treasuryReply
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/treasury [get]
func (h handler) serviceTreasury(c *gin.Context) {
	h.treasury(c)
}

// serviceTreasuryActivity shows another backend service one page of the transactions that changed a business's money.
// @Summary Treasury activity of a business (service)
// @Description For the vendoring console. The ledger transactions that changed the business's treasury, fee revenue or held-for-payout balances, newest first: deposits, allocations, deallocations, payouts, fees and other changes such as referral rewards and reversals. Each row says how much it added to each balance, negative when it took from it, in base units of unit. type narrows to one kind of activity; from and to narrow to a window on when it took effect. Read-only. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param type query string false "Only this kind of activity" Enums(deposit, allocation, deallocation, payout, fee, other)
// @Param from query string false "Only activity at or after this time, RFC 3339"
// @Param to query string false "Only activity before this time, RFC 3339"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[treasuryActivityView]
// @Failure 400 {object} httperror.Response "Invalid type, time or paging value"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/treasury/activity [get]
func (h handler) serviceTreasuryActivity(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	f, err := activityFilterOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.statements.TreasuryActivity(c.Request.Context(), appID, f, page)
	list := httpapi.NewList(rows, page, func(t treasuryActivityView) uuid.UUID { return t.ID }, func(t treasuryActivityView) treasuryActivityView { return t })
	h.reply(c, http.StatusOK, list, err)
}

// activityFilterOf reads the optional type, from and to query values of a treasury activity read.
func activityFilterOf(c *gin.Context) (ActivityFilter, error) {
	f := ActivityFilter{Type: c.Query("type")}
	if _, ok := activityKinds[f.Type]; f.Type != "" && !ok {
		return f, httperror.BadRequest("type must be deposit, allocation, deallocation, payout, fee or other")
	}
	var err error
	f.Window, err = httpapi.WindowOf(c)
	return f, err
}

// serviceNetworks shows another backend service what one business holds per chain.
// @Summary Holdings per network of a business (service)
// @Description For the vendoring console. What the business's customer wallets, venue accounts and deposit addresses hold on each chain, per unit, in base units. The treasury itself sits in the shared reserve and is not split by chain. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} networksReply
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/networks [get]
func (h handler) serviceNetworks(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	networks, err := h.statements.Networks(c.Request.Context(), appID)
	h.reply(c, http.StatusOK, networksReply{Networks: networks}, err)
}

// serviceTradingActivity shows another backend service one business's settled trades in a window.
// @Summary Trading activity of a business (service)
// @Description For the vendoring console. The business's settled trades from from up to to: Hyperliquid and Phoenix fills as the ledger recorded them, and Solana swaps. Gives distinct traders, and trades, traders, business fees and venue fees per product, per venue and per UTC day that had trades. Volume is the USDC traded and is null for a group holding a fill settled before fills recorded what they traded. Amounts are USDC base units. The window is at most 400 days. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param from query string true "Start of the window, RFC 3339, inclusive"
// @Param to query string true "End of the window, RFC 3339, exclusive"
// @Success 200 {object} activityReply
// @Failure 400 {object} httperror.Response "Missing or invalid from or to"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/trading-activity [get]
func (h handler) serviceTradingActivity(c *gin.Context) {
	appID, from, to, ok := h.appWindow(c)
	if !ok {
		return
	}
	out, err := h.statements.TradingActivity(c.Request.Context(), appID, from, to)
	h.reply(c, http.StatusOK, out, err)
}

// serviceOpenInterest shows another backend service one business's customers' open perp positions.
// @Summary Open interest of a business (service)
// @Description For the vendoring console. The business's customers' open Hyperliquid and Phoenix positions as the open interest worker last read them: now is the latest reading of each venue added up, venues the latest reading per venue and when it was taken, markets the biggest ten markets of those readings, and days every UTC day from from up to to that was read, each with its last reading that day in total and per venue. long and short are notional in USDC base units. A day with no reading is left out. The window is at most 400 days. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param from query string true "Start of the window, RFC 3339, inclusive"
// @Param to query string true "End of the window, RFC 3339, exclusive"
// @Success 200 {object} openInterestReply
// @Failure 400 {object} httperror.Response "Missing or invalid from or to"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/open-interest [get]
func (h handler) serviceOpenInterest(c *gin.Context) {
	appID, from, to, ok := h.appWindow(c)
	if !ok {
		return
	}
	out, err := h.statements.OpenInterest(c.Request.Context(), appID, from, to)
	h.reply(c, http.StatusOK, out, err)
}

// serviceLiquidations shows another backend service one business's customers' liquidations in a window.
// @Summary Liquidations of a business (service)
// @Description For the vendoring console. The business's customers' Hyperliquid and Phoenix positions the venue closed by force from from up to to, as settlement recorded them from the liquidated fills. The fills a venue made at one moment for one account and market count as one liquidation. Gives the count and the long and short notional in USDC base units in total, per venue, per market (the biggest ten), per UTC day that had any, and the latest twenty with the customer, side, size, average price and time. The window is at most 400 days. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param from query string true "Start of the window, RFC 3339, inclusive"
// @Param to query string true "End of the window, RFC 3339, exclusive"
// @Success 200 {object} liquidationsReply
// @Failure 400 {object} httperror.Response "Missing or invalid from or to"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/liquidations [get]
func (h handler) serviceLiquidations(c *gin.Context) {
	appID, from, to, ok := h.appWindow(c)
	if !ok {
		return
	}
	out, err := h.statements.Liquidations(c.Request.Context(), appID, from, to)
	h.reply(c, http.StatusOK, out, err)
}

// serviceCohorts shows another backend service one business's customers grouped by when they signed up.
// @Summary Signup cohorts of a business (service)
// @Description For the vendoring console. The business's customers who signed up from the start of the UTC week (from Monday) or month holding from up to to, grouped by that week or month, oldest first, every period present. Each cohort gives how many signed up, how many traded since, the USDC they traded in base units, and in active how many traded in each period from the signup period (index 0) up to to. Trades are the fills and Solana swaps settlement recorded; fills settled before fills recorded what they traded are not counted. The window is at most 400 days. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param from query string true "Start of the window, RFC 3339, inclusive"
// @Param to query string true "End of the window, RFC 3339, exclusive"
// @Param period query string false "week (default) or month"
// @Success 200 {object} cohortsReply
// @Failure 400 {object} httperror.Response "Missing or invalid from, to or period"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/cohorts [get]
func (h handler) serviceCohorts(c *gin.Context) {
	period := c.DefaultQuery("period", periodWeek)
	if period != periodWeek && period != periodMonth {
		h.d.Fail(c, httperror.BadRequest("period must be week or month"))
		return
	}
	appID, from, to, ok := h.appWindow(c)
	if !ok {
		return
	}
	out, err := h.statements.Cohorts(c.Request.Context(), appID, from, to, period)
	h.reply(c, http.StatusOK, out, err)
}

// appWindow reads the business and the from and to query values, writing the failure and reporting false when either is wrong.
func (h handler) appWindow(c *gin.Context) (int, time.Time, time.Time, bool) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return 0, time.Time{}, time.Time{}, false
	}
	from, to, err := windowOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return 0, time.Time{}, time.Time{}, false
	}
	return appID, from, to, true
}

// windowOf reads the from and to query values and refuses a window that is empty, backwards or longer than maxActivityDays.
func windowOf(c *gin.Context) (time.Time, time.Time, error) {
	from, err := time.Parse(time.RFC3339, c.Query("from"))
	if err != nil {
		return time.Time{}, time.Time{}, httperror.BadRequest("from must be an RFC 3339 time")
	}
	to, err := time.Parse(time.RFC3339, c.Query("to"))
	if err != nil {
		return time.Time{}, time.Time{}, httperror.BadRequest("to must be an RFC 3339 time")
	}
	if !to.After(from) || to.Sub(from) > maxActivityDays*24*time.Hour {
		return time.Time{}, time.Time{}, httperror.BadRequest("to must be after from and at most " + strconv.Itoa(maxActivityDays) + " days later")
	}
	return from.UTC(), to.UTC(), nil
}

// transactions lists the calling business's ledger transactions, newest first.
// @Summary List ledger transactions
// @Description The business's ledger transactions, newest first, each with only the entries on the business's own accounts.
// @Tags ledger
// @Produce json
// @Security APIKeyAuth
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[transactionView]
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks ledger:read"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/ledger/transactions [get]
func (h handler) transactions(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.statements.Transactions(c.Request.Context(), appID, page)
	list := httpapi.NewList(rows, page, func(t transactionView) uuid.UUID { return t.ID }, func(t transactionView) transactionView { return t })
	h.reply(c, http.StatusOK, list, err)
}

// entries lists one of the calling business's accounts' entries, newest first, paged by entry seq.
// @Summary List account entries
// @Description One of the business's own ledger accounts' entries, newest first, paged by entry sequence number.
// @Tags ledger
// @Produce json
// @Security APIKeyAuth
// @Param id path string true "Ledger account id"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query int false "The next value of the previous page (an entry seq)"
// @Success 200 {object} httpapi.List[entryView]
// @Failure 401 {object} httperror.Response "Missing or invalid API key"
// @Failure 403 {object} httperror.Response "Key lacks ledger:read"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /v1/ledger/accounts/{id}/entries [get]
func (h handler) entries(c *gin.Context) {
	appID, err := h.appOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	limit, before, err := seqPage(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.statements.Entries(c.Request.Context(), appID, id, limit, before)
	list := seqList(rows, limit, func(e model.LedgerEntry) int64 { return e.Seq }, toEntryView)
	h.reply(c, http.StatusOK, list, err)
}

// seqList builds a list reply from rows fetched with one extra row, using seq to name the cursor row by its number.
func seqList[R, T any](rows []R, limit int, seq func(R) int64, convert func(R) T) httpapi.List[T] {
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = strconv.FormatInt(seq(rows[len(rows)-1]), 10)
	}
	items := make([]T, 0, len(rows))
	for _, row := range rows {
		items = append(items, convert(row))
	}
	return httpapi.List[T]{Items: items, Next: next}
}

// seqPage reads the limit and the after cursor, an entry seq or a period number, of a list paged by number.
func seqPage(c *gin.Context) (int, int64, error) {
	limit := httpapi.DefaultLimit
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > httpapi.MaxLimit {
			return 0, 0, httperror.BadRequest("limit must be between 1 and " + strconv.Itoa(httpapi.MaxLimit))
		}
		limit = n
	}
	var before int64
	if raw := c.Query("after"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			return 0, 0, httperror.BadRequest("after must be a value returned as next")
		}
		before = n
	}
	return limit, before, nil
}
