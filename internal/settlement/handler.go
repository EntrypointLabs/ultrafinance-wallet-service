// The staff route that lists settlement streams the ledger stopped, oldest first, with the event that stopped
// each one and the ledger's reason, so staff can fix the balance or account and let the next pass carry on.

package settlement

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// StallView is one stopped settlement stream as staff see it.
type StallView struct {
	AppID          int       `json:"app_id"`
	VenueAccountID uuid.UUID `json:"venue_account_id"`
	Stream         string    `json:"stream"`
	SyncedToMS     int64     `json:"synced_to_ms"`
	Ref            string    `json:"ref"`
	Error          string    `json:"error"`
	StalledAt      time.Time `json:"stalled_at"`
}

// StallList is the reply of the stalled streams route.
type StallList struct {
	Items []StallView `json:"items"`
}

// Module returns the staff route that lists stopped settlement streams.
func Module() httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		r.Admin.GET("/settlement/stalls", httpapi.RequireStaff(d), stalls(d))
	}
}

// stalls lists the settlement streams the ledger has stopped, oldest first.
//
// @Summary  List stalled settlement streams
// @Tags     settlement
// @Produce  json
// @Success  200 {object} StallList
// @Failure  401 {object} httperror.Response "Missing or invalid staff token"
// @Failure  403 {object} httperror.Response "Not platform staff"
// @Security StaffAuth
// @Router   /admin/v1/settlement/stalls [get]
func stalls(d httpapi.Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		rows, err := Stalled(c.Request.Context(), d.DB.DB, httpapi.MaxLimit)
		if err != nil {
			d.Fail(c, err)
			return
		}
		out := StallList{Items: make([]StallView, 0, len(rows))}
		for _, r := range rows {
			out.Items = append(out.Items, stallView(r))
		}
		c.JSON(http.StatusOK, out)
	}
}

// stallView turns a stalled cursor row into what staff see.
func stallView(r model.VenueSettlementCursor) StallView {
	v := StallView{AppID: r.AppID, VenueAccountID: r.VenueAccountID, Stream: r.Stream, SyncedToMS: r.SyncedToMS}
	if r.StalledRef != nil {
		v.Ref = *r.StalledRef
	}
	if r.StalledError != nil {
		v.Error = *r.StalledError
	}
	if r.StalledAt != nil {
		v.StalledAt = *r.StalledAt
	}
	return v
}
