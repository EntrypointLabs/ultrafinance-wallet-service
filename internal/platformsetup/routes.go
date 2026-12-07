// Wires the platform setup routes onto the staff router under /admin/v1/platform. Reads are open to every
// active staff member; the handlers check the stored role for each write: engineers and admins set wallets
// up, and risk, engineers and admins pause and resume them.

package platformsetup

import (
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
)

// Module returns the httpapi module that adds the platform setup routes for this service.
func Module(svc *Service) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{d: d, svc: svc}
		g := r.Admin.Group("/platform")
		w := g.Group("", d.Strict(httpapi.LimitStaffSign)...)

		w.POST("/reserves", h.createReserve)
		g.GET("/reserves/:"+paramID, h.showReserve)
		w.POST("/reserves/:"+paramID+"/activate", h.activateReserve)
		w.POST("/reserves/:"+paramID+"/signers", h.addSigner)
		w.POST("/reserves/:"+paramID+"/signers/sync", h.syncSigners)
		w.POST("/reserves/:"+paramID+"/signers/:"+paramSigner+"/remove", h.removeSigner)
		w.POST("/reserves/:"+paramID+"/signers/:"+paramSigner+"/swap", h.swapSigner)

		g.GET("/wallets", h.listWallets)
		w.POST("/wallets", h.createWallet)
		g.GET("/wallets/:"+paramID, h.showWallet)
		w.POST("/wallets/:"+paramID+"/policy", h.applyPolicy)
		w.POST("/wallets/:"+paramID+"/pause", h.pauseWallet)
		w.POST("/wallets/:"+paramID+"/resume", h.resumeWallet)
		g.GET("/wallets/:"+paramID+"/float-rules", h.listFloatRules)
		w.PUT("/wallets/:"+paramID+"/float-rules/:"+paramAsset, h.setFloatRule)

		g.GET("/spending-limits", h.listLimits)
		w.POST("/spending-limits", h.proposeLimit)
		w.POST("/spending-limits/:"+paramLimit+"/sync", h.syncLimit)
		w.POST("/spending-limits/:"+paramLimit+"/revoke", h.revokeLimit)
	}
}
