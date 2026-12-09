// The staff route that lists settlement streams the ledger stopped, oldest first, with the event that stopped
// each one and the ledger's reason, so staff can fix the balance or account and let the next pass carry on; and the
// internal route other services read one venue account's settled fills from, newest first.

package settlement

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/uptrace/bun"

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

// fillVenues are the venues whose fills can be read.
var fillVenues = []string{venueHyperliquid, venuePhoenix, venueJupiter, venueWorld, venueJupiterPM}

// These are the default and largest number of fills one read returns.
const (
	defaultFillLimit = 100
	maxFillLimit     = 1000
)

// VenueFillView is one settled fill as other services read it: decimals as text, fee empty when unknown.
type VenueFillView struct {
	Venue    string    `json:"venue" bun:"venue"`
	Symbol   string    `json:"symbol" bun:"symbol"`
	Side     string    `json:"side" bun:"side"`
	Size     string    `json:"size" bun:"size"`
	Price    string    `json:"price" bun:"price"`
	Fee      string    `json:"fee" bun:"fee"`
	OrderID  string    `json:"order_id" bun:"order_id"`
	TradeID  string    `json:"trade_id" bun:"trade_id"`
	FilledAt time.Time `json:"filled_at" bun:"filled_at"`
}

// VenueFillList is the reply of the venue fills route.
type VenueFillList struct {
	Fills []VenueFillView `json:"fills"`
}

// Module returns the staff route that lists stopped settlement streams and the internal route that lists an account's fills.
func Module() httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		r.Admin.GET("/settlement/stalls", httpapi.RequireStaff(d), stalls(d))
		r.Internal.GET("/venue-fills", httpapi.RequireServiceScope(d, httpapi.ScopeInternalRead), fills(d))
	}
}

// fills lists one venue account's settled fills, newest first.
//
// @Summary  List a venue account's settled fills
// @Description Lists the fills settlement recorded for the account at address on venue, newest first: Hyperliquid and Phoenix fills, Jupiter and World swaps (symbol is the market the signed order named, else the token mint; size in whole tokens; price in USDC per token before our fee; fee is our fee; order_id the transaction signature) and Jupiter prediction market fills (symbol <marketId>:YES or :NO, size in contracts, order_id the order account). A Hyperliquid address is matched ignoring case. An unknown account gives an empty list. trade_id is the fill's unique ledger reference. side and fee are empty on fills settled before they were recorded.
// @Tags     internal
// @Produce  json
// @Param    venue query string true "Venue" Enums(hyperliquid, phoenix, jupiter, world, jupiter_pm)
// @Param    account query string true "The account's address on the venue"
// @Param    limit query int false "Most fills to return, 1 to 1000" default(100)
// @Success  200 {object} VenueFillList
// @Failure  400 {object} httperror.Response "Unknown venue, missing account or a limit outside 1 to 1000"
// @Failure  403 {object} httperror.Response "Service token lacks the wallet:read scope"
// @Security ServiceAuth
// @Router   /internal/v1/venue-fills [get]
func fills(d httpapi.Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		venue, account := c.Query("venue"), c.Query("account")
		if !slices.Contains(fillVenues, venue) {
			d.Fail(c, httperror.BadRequest("venue must be one of "+strings.Join(fillVenues, ", ")))
			return
		}
		if account == "" || len(account) > 100 {
			d.Fail(c, httperror.BadRequest("account must be the account's address"))
			return
		}
		limit := defaultFillLimit
		if raw := c.Query("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > maxFillLimit {
				d.Fail(c, httperror.BadRequest("limit must be between 1 and "+strconv.Itoa(maxFillLimit)))
				return
			}
			limit = n
		}
		rows, err := Fills(c.Request.Context(), d.DB.DB, venue, account, limit)
		if err != nil {
			d.Fail(c, err)
			return
		}
		c.JSON(http.StatusOK, VenueFillList{Fills: rows})
	}
}

// Fills reads up to limit fills of the account at address on venue, newest first, a Hyperliquid address ignoring case.
func Fills(ctx context.Context, db bun.IDB, venue, address string, limit int) ([]VenueFillView, error) {
	if venue == venueHyperliquid {
		address = strings.ToLower(address)
	}
	rows := []VenueFillView{}
	err := db.NewSelect().
		TableExpr("venue_fill AS f").
		Join("JOIN venue_account AS va ON va.app_id = f.app_id AND va.id = f.venue_account_id").
		ColumnExpr("f.venue, f.symbol, coalesce(f.side, '') AS side, f.size::text AS size, f.price::text AS price").
		ColumnExpr("coalesce(f.fee::text, '') AS fee, coalesce(f.order_id, '') AS order_id, f.external_ref AS trade_id, f.filled_at").
		Where("va.venue = ?", venue).
		Where("va.account_address = ?", address).
		OrderExpr("f.filled_at DESC, f.external_ref DESC").
		Limit(int64(limit)).
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("settlement: read fills: %w", err)
	}
	return rows, nil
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
