// What the account lookup tells routing about the customer behind a wallet: their KYC tier and country, and the
// trading rules that apply to them from the tier in force and the business's trading policy. Read-only.

package provisioning

import (
	"context"

	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/tradepolicy"
)

// TradingView is one customer's trading rules: the tier's products, the lowest leverage cap, the caps per asset class, the country block and the venue pins.
type TradingView struct {
	SpotEnabled  bool              `json:"spot_enabled"`
	PerpsEnabled bool              `json:"perps_enabled"`
	MaxLeverage  *string           `json:"max_leverage" example:"20"`
	LeverageCaps map[string]string `json:"leverage_caps" example:"crypto:50,stocks:10"`
	Blocked      string            `json:"blocked" enums:",all,perps"`
	VenuePins    map[string]string `json:"venue_pins" example:"perps:phoenix"`
}

// WithPolicies sets the shared reader of the businesses' trading policies; without it each lookup reads the policy itself.
func (s *Service) WithPolicies(p *tradepolicy.Reader) *Service {
	s.policies = p
	return s
}

// Account returns the customer behind the business's wallet at address with their tier, country and trading rules, or store.ErrNotFound.
func (s *Service) Account(ctx context.Context, appID int, address string) (AccountOwnerView, error) {
	wallet, err := s.WalletOwner(ctx, appID, address)
	if err != nil {
		return AccountOwnerView{}, err
	}
	customer, err := s.customer(ctx, appID, wallet.CustomerID)
	if err != nil {
		return AccountOwnerView{}, err
	}
	tier, err := tradepolicy.TierFor(ctx, s.db, appID, customer.Tier)
	if err != nil {
		return AccountOwnerView{}, err
	}
	policy, err := s.policies.For(ctx, appID)
	if err != nil {
		return AccountOwnerView{}, err
	}
	trading := TradingView{
		SpotEnabled: tier.SpotEnabled, PerpsEnabled: tier.PerpsEnabled,
		LeverageCaps: policy.ClassCaps(), Blocked: policy.Blocked(customer.Country), VenuePins: policy.VenuePins(),
	}
	if limit := tradepolicy.Lowest(policy.MaxLeverage, tier.MaxLeverage); limit != nil {
		text := limit.String()
		trading.MaxLeverage = &text
	}
	return AccountOwnerView{
		CustomerID: wallet.CustomerID, Address: wallet.Address, Tier: int(customer.Tier), Country: customer.Country, Trading: trading,
	}, nil
}

// customer returns one of the business's customers.
func (s *Service) customer(ctx context.Context, appID int, customerID uuid.UUID) (model.Customer, error) {
	var row model.Customer
	err := s.db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("id = ?", customerID).Scan(ctx)
	return row, store.Wrap(err)
}
