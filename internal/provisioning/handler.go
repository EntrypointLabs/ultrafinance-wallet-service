// Serves /v1/treasury/deposit-addresses (GET lists, POST makes missing ones behind an Idempotency-Key and an audit
// event; app and actor come from the CallerOf function passed in), the same two for the vendoring console under
// /internal/v1/apps/:app_id/deposit-addresses, and two read-only internal lookups: accounts/:address, which tells
// routing or vendoring whose customer wallet an address is, and customer-wallets, which lists up to a page of customers' wallets.

package provisioning

import (
	"errors"
	"net/http"
	"time"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// CodeAccountNotFound is the error code sent when an address is not a wallet of the business's customers.
const CodeAccountNotFound = "account_not_found"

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

// AccountOwnerView names the customer whose wallet an address is and the address as stored, with the customer's KYC tier, country and trading rules.
type AccountOwnerView struct {
	CustomerID uuid.UUID   `json:"customer_id"`
	Address    string      `json:"address"`
	Tier       int         `json:"tier"`
	Country    *string     `json:"country" example:"NG"`
	Trading    TradingView `json:"trading"`
}

// CustomerWalletView is one active wallet of a customer: its chain family (evm or solana) and its address.
type CustomerWalletView struct {
	CustomerID  uuid.UUID `json:"customer_id"`
	ChainFamily string    `json:"chain_family" example:"evm"`
	Address     string    `json:"address" example:"0x52908400098527886e0f7030069857d2e4169ee7"`
}

// CustomerWalletList is the reply of the customer wallet lookup.
type CustomerWalletList struct {
	Items []CustomerWalletView `json:"items"`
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
		writes := apikey.RequireWrite(kitkey.ScopeTreasuryWrite)
		if idempotent != nil {
			writes = append(writes, idempotent)
		}
		r.API.POST("/treasury/deposit-addresses", append(writes, h.createDepositAddresses)...)
		serviceWrites := gin.HandlersChain{httpapi.RequireServiceScope(d, httpapi.ScopeInternalWrite), httpapi.RequireVendoringApp(d)}
		if idempotent != nil {
			serviceWrites = append(serviceWrites, idempotent)
		}
		r.Internal.GET("/apps/:app_id/deposit-addresses", httpapi.RequireVendoringApp(d), h.serviceDepositAddresses)
		r.Internal.POST("/apps/:app_id/deposit-addresses", append(serviceWrites, h.serviceCreateDepositAddresses)...)
		r.Internal.GET("/apps/:app_id/accounts/:address", httpapi.RequireAccountLookup(d), h.accountOwner)
		r.Internal.GET("/apps/:app_id/customer-wallets", httpapi.RequireVendoringApp(d), h.customerWallets)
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
// @Failure 403 {object} httperror.Response "Key is not a secret key, is a test key (test_key_read_only) or lacks treasury:write"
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

// serviceDepositAddresses handles GET /internal/v1/apps/{app_id}/deposit-addresses.
// @Summary List a business's deposit addresses (service)
// @Description For the vendoring console. Same response as GET /v1/treasury/deposit-addresses. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:read.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Success 200 {object} provisioning.DepositAddressList
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Router /internal/v1/apps/{app_id}/deposit-addresses [get]
func (h handler) serviceDepositAddresses(c *gin.Context) {
	h.depositAddresses(c)
}

// serviceCreateDepositAddresses handles POST /internal/v1/apps/{app_id}/deposit-addresses.
// @Summary Create a business's deposit addresses (service)
// @Description For the vendoring console. Same as POST /v1/treasury/deposit-addresses: makes the missing USDC deposit addresses and returns them all, and is safe to repeat. Answers 503 not_configured while the platform wallets are not set up. Needs a token from the vendoring service (VENDORING_ISSUER) with wallet:write and an Idempotency-Key.
// @Tags internal
// @Produce json
// @Security ServiceAuth
// @Param app_id path int true "Business id"
// @Param Idempotency-Key header string true "Retry key"
// @Success 200 {object} provisioning.DepositAddressList
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:write"
// @Failure 404 {object} httperror.Response "No such business"
// @Failure 503 {object} httperror.Response "The platform wallets are not set up yet (code not_configured)"
// @Router /internal/v1/apps/{app_id}/deposit-addresses [post]
func (h handler) serviceCreateDepositAddresses(c *gin.Context) {
	h.createDepositAddresses(c)
}

// accountOwner answers which of the business's customers holds a wallet at an address, without writing anything.
// @Summary Find the customer behind a wallet address
// @Description Lets the routing service (or vendoring) check that an address is a wallet of one of this business's customers, on any chain. EVM addresses match ignoring case; Solana addresses match exactly. Archived wallets still count. An unknown business, another business's wallet and an address that is not a wallet all answer 404 account_not_found. The reply also carries the customer's KYC tier and country (null when the business gave none) and the trading rules routing enforces: the products the tier in force may open (both when the tier has no row), max_leverage as the lower of the business's policy cap and the tier's (null for none), the policy's leverage caps per asset class (crypto, stocks, commodities, forex; only those set), blocked ("" for not blocked, "all" or "perps", from the customer's country) and the venue each product is pinned to (only pins that are set). A business with no trading policy answers no caps, no block and no pins. Read-only; rate limited per calling service.
// @Tags internal
// @Produce json
// @Param app_id path int true "Business id"
// @Param address path string true "EVM (0x...) or Solana (base58) address"
// @Success 200 {object} provisioning.AccountOwnerView
// @Failure 401 {object} httperror.Response "Missing or invalid service token"
// @Failure 403 {object} httperror.Response "Token is not from the routing or vendoring service, or lacks wallet:read"
// @Failure 404 {object} httperror.Response "Not a wallet of this business's customers (code account_not_found)"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Security ServiceAuth
// @Router /internal/v1/apps/{app_id}/accounts/{address} [get]
func (h handler) accountOwner(c *gin.Context) {
	caller, ok := httpapi.ServiceCallerFrom(c.Request.Context())
	if !ok {
		h.deps.Fail(c, httperror.Forbidden("this service may not do this"))
		return
	}
	view, err := h.svc.Account(c.Request.Context(), caller.AppID, c.Param("address"))
	if errors.Is(err, store.ErrNotFound) {
		err = httperror.New(http.StatusNotFound, CodeAccountNotFound, "no customer of this business has a wallet at this address")
	}
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// customerWallets lists the active wallets of the customers named in the query, without writing anything.
// @Summary List customers' wallets
// @Description For the vendoring service, which adds them to its customer responses so a business can send a wallet's address to trading as account. Lists the active wallets of the named customers of this business, ordered by customer and chain family; a customer with no wallet yet, or of another business, lists none. Read-only.
// @Tags internal
// @Produce json
// @Param app_id path int true "Business id"
// @Param customer_id query []string true "Customer ids, 1 to 200, repeated" collectionFormat(multi)
// @Success 200 {object} provisioning.CustomerWalletList
// @Failure 400 {object} httperror.Response "No customer id, more than 200, or one that is not an id"
// @Failure 401 {object} httperror.Response "Missing or invalid service token"
// @Failure 403 {object} httperror.Response "Token is not the vendoring service's or lacks wallet:read"
// @Failure 404 {object} httperror.Response "No such business"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Security ServiceAuth
// @Router /internal/v1/apps/{app_id}/customer-wallets [get]
func (h handler) customerWallets(c *gin.Context) {
	caller, ok := httpapi.ServiceCallerFrom(c.Request.Context())
	if !ok {
		h.deps.Fail(c, httperror.Forbidden("this service may not do this"))
		return
	}
	ids, err := httpapi.CustomerIDs(c)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	rows, err := h.svc.CustomerWallets(c.Request.Context(), caller.AppID, ids)
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	out := CustomerWalletList{Items: make([]CustomerWalletView, 0, len(rows))}
	for _, row := range rows {
		out.Items = append(out.Items, CustomerWalletView{CustomerID: row.CustomerID, ChainFamily: row.ChainFamily, Address: row.Address})
	}
	c.JSON(http.StatusOK, out)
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
