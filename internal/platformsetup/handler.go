// HTTP handlers for the platform setup routes. Each write reads the signed-in staff member, checks the role
// stored for them, binds the body and calls the service; creates answer 201 the first time and 200 when a retry
// finds what the first call made. Wallet creation and policy changes need an Idempotency-Key header, because it
// becomes part of what Privy stores, so a retry reaches the same Privy objects.

package platformsetup

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// idempotencyHeader is the header that carries a write's retry key.
const idempotencyHeader = "Idempotency-Key"

// These are the URL parameters the setup routes read.
const (
	paramID     = "wallet_id"
	paramSigner = "signer_id"
	paramLimit  = "limit_id"
	paramAsset  = "asset_id"
)

// setupRoles may create and change platform wallets; pauseRoles may pause and resume them.
var (
	setupRoles = []string{httpapi.StaffAdmin, httpapi.StaffEngineer}
	pauseRoles = []string{httpapi.StaffAdmin, httpapi.StaffEngineer, httpapi.StaffRisk}
)

// handler turns staff HTTP requests into service calls and writes the replies.
type handler struct {
	d   httpapi.Deps
	svc *Service
}

// caller loads the signed-in staff member and refuses them unless their stored role is one of roles.
func (h handler) caller(c *gin.Context, roles []string) (Caller, bool) {
	user, err := httpapi.LoadStaff(c, h.svc.db, roles...)
	if err != nil {
		h.d.Fail(c, err)
		return Caller{}, false
	}
	return Caller{User: user}, true
}

// retryKey reads the required Idempotency-Key header.
func (h handler) retryKey(c *gin.Context) (string, bool) {
	key := c.GetHeader(idempotencyHeader)
	if key == "" || len(key) > 100 {
		h.d.Fail(c, httperror.BadRequest("an Idempotency-Key header of at most 100 characters is required"))
		return "", false
	}
	return key, true
}

// reply writes the value with the status, or the error when there is one.
func (h handler) reply(c *gin.Context, status int, v any, err error) {
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(status, v)
}

// id reads a UUID from the URL, answering not found when it is not one.
func (h handler) id(c *gin.Context, name string) (uuid.UUID, bool) {
	id, err := httpapi.ParamID(c, name)
	if err != nil {
		h.d.Fail(c, err)
		return uuid.Nil, false
	}
	return id, true
}

// createReserve stores a reserve and returns what staff submit to create it on chain.
// @Summary Create a reserve
// @Description Stores a 2-of-3 reserve (Safe on Base, Squads on Solana) and returns what staff submit to create it on chain. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param body body CreateReserveRequest true "Chain and signers"
// @Success 201 {object} ReserveView
// @Success 200 {object} ReserveView "The reserve already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves [post]
func (h handler) createReserve(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	var req CreateReserveRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, created, err := h.svc.CreateReserve(c.Request.Context(), caller, req)
	h.reply(c, httpapi.CreatedStatus(created), view, err)
}

// showReserve returns one reserve and its signers.
// @Summary Get a reserve
// @Description One reserve and its signers.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id} [get]
func (h handler) showReserve(c *gin.Context) {
	if _, ok := h.caller(c, nil); !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	view, err := h.svc.Reserve(c.Request.Context(), id)
	h.reply(c, http.StatusOK, view, err)
}

// activateReserve reads a reserve back from the chain and makes it active.
// @Summary Activate a reserve
// @Description Reads the reserve back from the chain and makes it active once it matches. Engineers and admins.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id}/activate [post]
func (h handler) activateReserve(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	view, err := h.svc.ActivateReserve(c.Request.Context(), caller, id)
	h.reply(c, http.StatusOK, view, err)
}

// addSigner adds a proposed signer and, on a live reserve, returns the transaction that adds them on chain.
// @Summary Add a reserve signer
// @Description Adds a proposed signer and, on a live reserve, returns the transaction that adds them on chain. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Param body body AddSignerRequest true "Signer"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id}/signers [post]
func (h handler) addSigner(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	var req AddSignerRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.svc.AddSigner(c.Request.Context(), caller, id, req)
	h.reply(c, http.StatusOK, view, err)
}

// removeSigner drops a proposed signer, or returns the transaction that removes an active one on chain.
// @Summary Remove a reserve signer
// @Description Drops a proposed signer, or returns the transaction that removes an active one on chain. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Param signer_id path string true "Signer id"
// @Param body body ProposerRequest false "Squads member proposing the change"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id}/signers/{signer_id}/remove [post]
func (h handler) removeSigner(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	signerID, ok := h.id(c, paramSigner)
	if !ok {
		return
	}
	req, ok := h.proposer(c)
	if !ok {
		return
	}
	view, err := h.svc.RemoveSigner(c.Request.Context(), caller, id, signerID, req.Proposer)
	h.reply(c, http.StatusOK, view, err)
}

// swapSigner proposes a new signer in place of an active one and returns the transaction that swaps them.
// @Summary Swap a reserve signer
// @Description Proposes a new signer in place of an active one and returns the transaction that swaps them. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Param signer_id path string true "Signer id"
// @Param body body AddSignerRequest true "New signer"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id}/signers/{signer_id}/swap [post]
func (h handler) swapSigner(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	signerID, ok := h.id(c, paramSigner)
	if !ok {
		return
	}
	var req AddSignerRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.svc.SwapSigner(c.Request.Context(), caller, id, signerID, req)
	h.reply(c, http.StatusOK, view, err)
}

// syncSigners reads a live reserve's owners back from the chain and records the signer changes found there.
// @Summary Sync reserve signers
// @Description Reads a live reserve's owners back from the chain and records the changes found there. Engineers and admins.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Reserve id"
// @Success 200 {object} ReserveView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/reserves/{wallet_id}/signers/sync [post]
func (h handler) syncSigners(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	view, err := h.svc.SyncSigners(c.Request.Context(), caller, id)
	h.reply(c, http.StatusOK, view, err)
}

// proposer reads the optional body that names the Squads signer proposing a change; an empty body names nobody.
func (h handler) proposer(c *gin.Context) (ProposerRequest, bool) {
	var req ProposerRequest
	if c.Request.ContentLength == 0 {
		return req, true
	}
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return req, false
	}
	return req, true
}

// createWallet makes a till or gas wallet in Privy.
// @Summary Create a platform wallet
// @Description Makes a till or gas wallet in Privy. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body CreateWalletRequest true "Role and chain"
// @Success 201 {object} WalletView
// @Success 200 {object} WalletView "The wallet already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets [post]
func (h handler) createWallet(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	key, ok := h.retryKey(c)
	if !ok {
		return
	}
	var req CreateWalletRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, created, err := h.svc.CreateWallet(c.Request.Context(), caller, key, req)
	h.reply(c, httpapi.CreatedStatus(created), view, err)
}

// applyPolicy sets a till or gas wallet's Privy policy and makes it active.
// @Summary Apply a wallet policy
// @Description Sets a till or gas wallet's Privy policy and makes it active. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Param Idempotency-Key header string true "Unique key that makes the request safe to retry"
// @Param body body PolicyRequest true "Policy settings"
// @Success 200 {object} PolicyView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id}/policy [post]
func (h handler) applyPolicy(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	key, ok := h.retryKey(c)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	var req PolicyRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.svc.ApplyPolicy(c.Request.Context(), caller, id, key, req)
	h.reply(c, http.StatusOK, view, err)
}

// listWallets returns one page of platform wallets, optionally filtered by role and chain.
// @Summary List platform wallets
// @Description Optionally by role and chain.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param role query string false "Only wallets with this role"
// @Param chain_id query string false "Only wallets on this chain"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[WalletView]
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets [get]
func (h handler) listWallets(c *gin.Context) {
	if _, ok := h.caller(c, nil); !ok {
		return
	}
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	role := c.Query("role")
	if role != "" && !slices.Contains([]string{roleReserve, roleTill, roleGas, roleBuilder}, role) {
		h.d.Fail(c, httperror.BadRequest("role must be reserve, till or gas"))
		return
	}
	rows, err := h.svc.Wallets(c.Request.Context(), role, c.Query("chain_id"), page)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, func(w model.PlatformWallet) uuid.UUID { return w.ID }, walletView))
}

// showWallet returns one platform wallet.
// @Summary Get a platform wallet
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Success 200 {object} WalletView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id} [get]
func (h handler) showWallet(c *gin.Context) {
	if _, ok := h.caller(c, nil); !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	view, err := h.svc.Wallet(c.Request.Context(), id)
	h.reply(c, http.StatusOK, view, err)
}

// pauseWallet stops all signing for one platform wallet.
// @Summary Pause a platform wallet
// @Description Stops all signing for the wallet. Risk, engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Param body body PauseRequest true "Reason"
// @Success 200 {object} WalletView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id}/pause [post]
func (h handler) pauseWallet(c *gin.Context) {
	caller, ok := h.caller(c, pauseRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	var req PauseRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.svc.Pause(c.Request.Context(), caller, id, req.Reason)
	h.reply(c, http.StatusOK, view, err)
}

// resumeWallet lets a paused platform wallet sign again.
// @Summary Resume a platform wallet
// @Description Lets a paused wallet sign again. Risk, engineers and admins.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Success 200 {object} WalletView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id}/resume [post]
func (h handler) resumeWallet(c *gin.Context) {
	caller, ok := h.caller(c, pauseRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	view, err := h.svc.Resume(c.Request.Context(), caller, id)
	h.reply(c, http.StatusOK, view, err)
}

// proposeLimit stores a spending limit and returns the reserve transaction that adds it.
// @Summary Propose a spending limit
// @Description Stores a till spending limit on a reserve and returns the reserve transaction that adds it. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param body body SpendingLimitRequest true "Reserve, till, asset and amount"
// @Success 201 {object} SpendingLimitView
// @Success 200 {object} SpendingLimitView "The limit already existed"
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/spending-limits [post]
func (h handler) proposeLimit(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	var req SpendingLimitRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, created, err := h.svc.ProposeSpendingLimit(c.Request.Context(), caller, req)
	h.reply(c, httpapi.CreatedStatus(created), view, err)
}

// syncLimit reads a spending limit back from the chain.
// @Summary Sync a spending limit
// @Description Reads a spending limit back from the chain. Engineers and admins.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param limit_id path string true "Spending limit id"
// @Success 200 {object} SpendingLimitView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/spending-limits/{limit_id}/sync [post]
func (h handler) syncLimit(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramLimit)
	if !ok {
		return
	}
	view, err := h.svc.SyncSpendingLimit(c.Request.Context(), caller, id)
	h.reply(c, http.StatusOK, view, err)
}

// revokeLimit marks a spending limit revoked once the chain no longer holds it, or returns the transaction that removes it.
// @Summary Revoke a spending limit
// @Description Marks a limit revoked once the chain no longer holds it, or returns the transaction that removes it. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param limit_id path string true "Spending limit id"
// @Param body body ProposerRequest false "Squads member proposing the change"
// @Success 200 {object} SpendingLimitView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/spending-limits/{limit_id}/revoke [post]
func (h handler) revokeLimit(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramLimit)
	if !ok {
		return
	}
	req, ok := h.proposer(c)
	if !ok {
		return
	}
	view, err := h.svc.RevokeSpendingLimit(c.Request.Context(), caller, id, req.Proposer)
	h.reply(c, http.StatusOK, view, err)
}

// listLimits returns every spending limit that is not revoked.
// @Summary List spending limits
// @Description Every spending limit that is not revoked.
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Success 200 {object} httpapi.List[SpendingLimitView]
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/spending-limits [get]
func (h handler) listLimits(c *gin.Context) {
	if _, ok := h.caller(c, nil); !ok {
		return
	}
	views, err := h.svc.SpendingLimits(c.Request.Context())
	h.reply(c, http.StatusOK, httpapi.List[SpendingLimitView]{Items: views}, err)
}

// setFloatRule writes a till's float rule for one asset.
// @Summary Set a till float rule
// @Description Writes a till's float rule for one asset. Engineers and admins.
// @Tags platform
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Param asset_id path int true "Asset id"
// @Param body body FloatRuleRequest true "Float rule"
// @Success 200 {object} FloatRuleView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id}/float-rules/{asset_id} [put]
func (h handler) setFloatRule(c *gin.Context) {
	caller, ok := h.caller(c, setupRoles)
	if !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	assetID, err := strconv.Atoi(c.Param(paramAsset))
	if err != nil {
		h.d.Fail(c, httperror.NotFound("asset not found"))
		return
	}
	var req FloatRuleRequest
	if err := httpapi.Bind(c, &req); err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.svc.SetFloatRule(c.Request.Context(), caller, id, assetID, req)
	h.reply(c, http.StatusOK, view, err)
}

// listFloatRules returns a till's float rules.
// @Summary List a till's float rules
// @Tags platform
// @Produce json
// @Security StaffAuth
// @Param wallet_id path string true "Platform wallet id"
// @Success 200 {object} httpapi.List[FloatRuleView]
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/platform/wallets/{wallet_id}/float-rules [get]
func (h handler) listFloatRules(c *gin.Context) {
	if _, ok := h.caller(c, nil); !ok {
		return
	}
	id, ok := h.id(c, paramID)
	if !ok {
		return
	}
	views, err := h.svc.FloatRules(c.Request.Context(), id)
	h.reply(c, http.StatusOK, httpapi.List[FloatRuleView]{Items: views}, err)
}
