// Builds the staff ledger and business statement routes, and the vendoring service's reads of one business's treasury,
// treasury activity, holdings per network, trading activity, open interest, liquidations and signup cohorts.
// The caller passes the connections and identity functions: a uf_platform connection for staff postings, a uf_reconciler
// connection for stamping reconciliation results, the reconciler for on-demand runs, and the mover that sends funds back.

package staffledger

import (
	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
)

// Config holds what the routes need beyond the shared dependencies.
type Config struct {
	Platform bun.IDB
	Recon    bun.IDB
	Runner   Runner
	Returns  ReturnRequester
	AppOf    AppOf
	StaffOf  StaffOf
}

// Module returns the routes of this package for httpapi.Register.
func Module(cfg Config) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{
			d:          d,
			svc:        NewService(cfg.Platform, cfg.Recon, cfg.Runner, cfg.Returns),
			statements: NewStatements(d.DB.DB),
			appOf:      cfg.AppOf,
			staffOf:    cfg.StaffOf,
		}

		ledger := apikey.RequireScope(kitkey.ScopeLedgerRead)
		r.API.GET("/treasury", apikey.RequireScope(kitkey.ScopeTreasuryRead), h.treasury)
		r.API.GET("/ledger/transactions", ledger, h.transactions)
		r.API.GET("/ledger/accounts/:id/entries", ledger, h.entries)
		r.Internal.GET("/apps/:app_id/treasury", httpapi.RequireVendoringApp(d), h.serviceTreasury)
		r.Internal.GET("/apps/:app_id/treasury/activity", httpapi.RequireVendoringApp(d), h.serviceTreasuryActivity)
		r.Internal.GET("/apps/:app_id/networks", httpapi.RequireVendoringApp(d), h.serviceNetworks)
		r.Internal.GET("/apps/:app_id/trading-activity", httpapi.RequireVendoringApp(d), h.serviceTradingActivity)
		r.Internal.GET("/apps/:app_id/open-interest", httpapi.RequireVendoringApp(d), h.serviceOpenInterest)
		r.Internal.GET("/apps/:app_id/liquidations", httpapi.RequireVendoringApp(d), h.serviceLiquidations)
		r.Internal.GET("/apps/:app_id/cohorts", httpapi.RequireVendoringApp(d), h.serviceCohorts)

		admin := httpapi.RequireStaff(d, httpapi.StaffAdmin)
		risk := httpapi.RequireStaff(d, httpapi.StaffAdmin, httpapi.StaffRisk)
		anyStaff := httpapi.RequireStaff(d)
		r.Admin.POST("/ledger/accounts/:id/status", risk, h.setStatus)
		r.Admin.POST("/ledger/transactions/:id/reverse", admin, h.reverse)
		r.Admin.POST("/ledger/equity-contributions", admin, h.contribute)
		r.Admin.POST("/ledger/reserve-withdrawals", admin, h.withdraw)
		r.Admin.POST("/unattributed/:id/claim", admin, h.claim)
		r.Admin.POST("/unattributed/:id/return", admin, h.requestReturn)
		r.Admin.POST("/unattributed/:id/return/retry", admin, h.retryReturn)
		r.Admin.GET("/reconciliation/results", anyStaff, h.listResults)
		r.Admin.POST("/reconciliation/results/:id/resolve", admin, h.resolve)
		r.Admin.GET("/reconciliation/runs", anyStaff, h.listRuns)
		r.Admin.POST("/reconciliation/runs", anyStaff, h.startRun)
		r.Admin.GET("/reconciliation/runs/:id", anyStaff, h.getRun)
		r.Admin.GET("/accounting-periods", anyStaff, h.listPeriods)
		r.Admin.POST("/accounting-periods", admin, h.openPeriod)
		r.Admin.POST("/accounting-periods/:id/close", admin, h.closePeriod)
	}
}
