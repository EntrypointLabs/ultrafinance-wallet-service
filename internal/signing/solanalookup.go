// Serves GET /internal/v1/solana/accounts/:address for the routing service: it finds the business and customer behind a
// Solana account, the Solana venues the account trades on, and the spot fee the customer's Jupiter swaps carry now (the
// business's spot fee less any referee discount, the same way the Hyperliquid lookup works out the builder fee).

package signing

import (
	"context"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// solanaVenues lists the venues whose accounts are a customer's Solana wallet.
var solanaVenues = []string{venueJupiter, venuePhoenix, venueWorld, venueJupiterPM}

// SolanaAccount is the business and customer behind a Solana account, the venues it trades on and the spot fee its swaps carry.
type SolanaAccount struct {
	AppID      int
	CustomerID uuid.UUID
	Venues     []string
	SpotFee    int
}

// SolanaCustomer returns the business and customer whose Solana venue accounts are at address, those venues and the customer's spot fee.
func (s *SolanaTradeSigner) SolanaCustomer(ctx context.Context, address string) (SolanaAccount, error) {
	var rows []model.VenueAccount
	err := s.db.NewSelect().Model(&rows).Column("app_id", "customer_id", "venue").
		Where("account_address = ?", address).Where("venue IN (?)", bun.In(solanaVenues)).
		Order("venue").Scan(ctx)
	if err != nil {
		return SolanaAccount{}, err
	}
	if len(rows) == 0 {
		return SolanaAccount{}, ErrNoTradingAccount
	}
	out := SolanaAccount{AppID: rows[0].AppID, CustomerID: rows[0].CustomerID}
	for _, r := range rows {
		out.Venues = append(out.Venues, r.Venue)
	}
	out.SpotFee, err = EffectiveSpotFee(ctx, s.db, out.AppID, out.CustomerID, s.now())
	return out, err
}

// SolanaAccountView names the business and customer that own a Solana account, its venues and its spot fee in tenths of a basis point.
type SolanaAccountView struct {
	AppID           int      `json:"app_id"`
	CustomerID      string   `json:"customer_id"`
	Venues          []string `json:"venues"`
	SpotFeeTenthBps int      `json:"spot_fee_tenth_bps"`
}

// account returns the business and customer that own a Solana account address.
//
// @Summary  Find the customer behind a Solana account
// @Description Lets the routing service turn the Solana account it trades for into the business and customer the Solana sign route needs, the venues the account is open on, and the spot fee in tenths of a basis point the customer's Jupiter swaps carry now (0 for none).
// @Tags     internal
// @Produce  json
// @Param    address path string true "Solana account address"
// @Success  200 {object} SolanaAccountView
// @Failure  404 {object} httperror.Response "No customer has a Solana venue account at this address"
// @Failure  403 {object} httperror.Response "Service token lacks the solana:sign scope"
// @Security ServiceAuth
// @Router   /internal/v1/solana/accounts/{address} [get]
func (h solanaHandler) account(c *gin.Context) {
	address := c.Param("address")
	if _, err := sol.PublicKeyFromBase58(address); err != nil {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return
	}
	acc, err := h.signer.SolanaCustomer(c.Request.Context(), address)
	if err != nil {
		h.deps.Fail(c, solanaError(err))
		return
	}
	c.JSON(http.StatusOK, SolanaAccountView{AppID: acc.AppID, CustomerID: acc.CustomerID.String(), Venues: acc.Venues, SpotFeeTenthBps: acc.SpotFee})
}
