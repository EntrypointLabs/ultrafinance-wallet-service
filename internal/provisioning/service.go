// Package provisioning creates business deposit addresses (one live per business per chain) and gets customers ready to
// trade: EnsureCustomerReady makes or finds their Privy wallet, Hyperliquid account row and HyperCore till allowlist
// entry (solana.go does Solana). Both run under advisory locks, and every row is insert-on-conflict-do-nothing then
// read back.
package provisioning

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/tradepolicy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

// These are the names this package writes into venue_account, customer_wallet and provider_call.
const (
	VenueHyperliquid     = "hyperliquid"
	familyEVM            = "evm"
	familySolana         = "solana"
	opCreateWallet       = "create_wallet"
	opAllowRecipient     = "allow_till_recipient"
	targetDeposit        = "business_deposit_address"
	targetWallet         = "customer_wallet"
	actionDepositCreated = "deposit_address.created"
)

var ErrChainNotAllowed = errors.New("provisioning: deposit addresses are not offered on this chain")

var ErrCustomerNotActive = errors.New("provisioning: customer is not active")

var ErrAddressMismatch = errors.New("provisioning: stored address does not match the wallet")

// Wallets is the part of the Privy client this package uses.
type Wallets interface {
	CreateWallet(ctx context.Context, idempotencyKey string, req privy.CreateWalletRequest) (*privy.Wallet, error)
	FindWalletByExternalID(ctx context.Context, chainType privy.ChainType, externalID string) (*privy.Wallet, error)
}

// TillAllowlist adds a customer's address to the HyperCore till's Privy allowlist, so the till may fund it.
type TillAllowlist interface {
	AllowRecipient(ctx context.Context, idempotencyKey, address string) error
}

// Options holds the Privy policies new wallets get and the chains businesses may deposit on.
type Options struct {
	CustomerWalletPolicyID       string
	CustomerSolanaWalletPolicyID string
	DepositPolicyIDs             map[string]string
	DepositChains                []string
}

// Service makes and finds wallets for businesses and their customers.
type Service struct {
	db          *bun.DB
	wallet      Wallets
	allow       TillAllowlist
	solanaAllow TillAllowlist
	opts        Options
	policies    *tradepolicy.Reader
}

// Ready is everything a customer needs before the HyperCore till can fund them.
type Ready struct {
	Wallet       model.CustomerWallet
	VenueAccount model.VenueAccount
}

// NewService returns a Service; db is the pool itself, so intents commit before calls and locks get their own connection.
func NewService(db *bun.DB, wallets Wallets, allow TillAllowlist, opts Options) *Service {
	return &Service{db: db, wallet: wallets, allow: allow, opts: opts, policies: tradepolicy.New(db, 0)}
}

// ListDepositAddresses returns the business's live deposit addresses on the offered chains, making none.
func (s *Service) ListDepositAddresses(ctx context.Context, appID int) ([]model.BusinessDepositAddress, error) {
	rows := []model.BusinessDepositAddress{}
	if len(s.opts.DepositChains) == 0 {
		return rows, nil
	}
	err := s.db.NewSelect().Model(&rows).
		Where("app_id = ?", appID).Where("chain_id in (?)", bun.In(s.opts.DepositChains)).Where("status = 'active'").
		Order("chain_id").Scan(ctx)
	return rows, store.Wrap(err)
}

// CreateDepositAddresses returns the business's live deposit address on every offered chain, making any that are missing.
func (s *Service) CreateDepositAddresses(ctx context.Context, appID int, actor audit.Actor) ([]model.BusinessDepositAddress, error) {
	out := make([]model.BusinessDepositAddress, 0, len(s.opts.DepositChains))
	for _, chainID := range s.opts.DepositChains {
		row, err := s.DepositAddress(ctx, appID, chainID, actor)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// DepositAddress returns the business's live deposit address on one chain, making it the first time.
func (s *Service) DepositAddress(ctx context.Context, appID int, chainID string, actor audit.Actor) (model.BusinessDepositAddress, error) {
	if row, err := s.liveDeposit(ctx, appID, chainID); err == nil || !errors.Is(err, store.ErrNotFound) {
		return row, err
	}
	var row model.BusinessDepositAddress
	err := lock.Advisory(ctx, s.db, fmt.Sprintf("provisioning:deposit:%d:%s", appID, chainID), func(ctx context.Context) error {
		var err error
		row, err = s.makeDeposit(ctx, appID, chainID, actor)
		return err
	})
	return row, err
}

// makeDeposit finds the live deposit address again under the lock, or creates it at Privy and saves it.
func (s *Service) makeDeposit(ctx context.Context, appID int, chainID string, actor audit.Actor) (model.BusinessDepositAddress, error) {
	row, err := s.liveDeposit(ctx, appID, chainID)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return row, err
	}
	family, err := s.depositFamily(ctx, chainID)
	if err != nil {
		return row, err
	}
	used, err := s.db.NewSelect().Model((*model.BusinessDepositAddress)(nil)).
		Where("app_id = ?", appID).Where("chain_id = ?", chainID).Count(ctx)
	if err != nil {
		return row, store.Wrap(err)
	}
	externalID := fmt.Sprintf("dep_%d_%s_%d", appID, chainID, used)
	req := privy.CreateWalletRequest{ChainType: chainType(family), ExternalID: externalID}
	if id := s.opts.DepositPolicyIDs[chainID]; id != "" {
		req.PolicyIDs = []string{id}
	}
	_, err = run(ctx, s.db, step{
		intent: providercall.Intent{
			AppID: &appID, Provider: providercall.ProviderPrivy, Operation: opCreateWallet,
			IdempotencyKey: externalID, Request: req, TargetType: targetDeposit,
		},
		call: func(ctx context.Context, key string) (string, error) {
			w, err := s.findOrCreate(ctx, key, req)
			if err != nil {
				return "", err
			}
			return w.ID, s.saveDeposit(ctx, appID, chainID, family, w, actor)
		},
		save: func(context.Context, string) error { return nil },
	})
	if err != nil {
		return row, err
	}
	return s.liveDeposit(ctx, appID, chainID)
}

// EnsureCustomerReady makes sure the customer has a wallet, a Hyperliquid account and a till allowlist entry.
func (s *Service) EnsureCustomerReady(ctx context.Context, appID int, customerID uuid.UUID) (Ready, error) {
	var ready Ready
	err := lock.Advisory(ctx, s.db, fmt.Sprintf("provisioning:customer:%d:%s", appID, customerID), func(ctx context.Context) error {
		var err error
		ready, err = s.prepareCustomer(ctx, appID, customerID)
		return err
	})
	return ready, err
}

// prepareCustomer does the work of EnsureCustomerReady while the customer's lock is held.
func (s *Service) prepareCustomer(ctx context.Context, appID int, customerID uuid.UUID) (Ready, error) {
	if err := s.checkActive(ctx, appID, customerID); err != nil {
		return Ready{}, err
	}
	wallet, err := s.customerWallet(ctx, appID, customerID, familyEVM)
	if err != nil {
		return Ready{}, err
	}
	venue, err := s.venueAccount(ctx, appID, customerID, VenueHyperliquid, wallet.Address)
	if err != nil {
		return Ready{}, err
	}
	if err := s.allowOnTill(ctx, appID, wallet, s.allow, "till_allow_", wallet.Address); err != nil {
		return Ready{}, err
	}
	return Ready{Wallet: wallet, VenueAccount: venue}, nil
}

// checkActive refuses a customer that is missing, not active or blocked.
func (s *Service) checkActive(ctx context.Context, appID int, customerID uuid.UUID) error {
	customer, err := s.customer(ctx, appID, customerID)
	if err != nil {
		return err
	}
	if customer.Status != "active" || customer.RiskState == "blocked" {
		return ErrCustomerNotActive
	}
	return nil
}

// customerWallet returns the customer's live wallet of one chain family, creating it at Privy the first time.
func (s *Service) customerWallet(ctx context.Context, appID int, customerID uuid.UUID, family string) (model.CustomerWallet, error) {
	row, err := s.liveWallet(ctx, appID, customerID, family)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return row, err
	}
	externalID, policyID := "cus_"+customerID.String(), s.opts.CustomerWalletPolicyID
	if family == familySolana {
		externalID, policyID = "cus_sol_"+customerID.String(), s.opts.CustomerSolanaWalletPolicyID
	}
	req := privy.CreateWalletRequest{ChainType: chainType(family), ExternalID: externalID}
	if policyID != "" {
		req.PolicyIDs = []string{policyID}
	}
	_, err = run(ctx, s.db, step{
		intent: providercall.Intent{
			AppID: &appID, Provider: providercall.ProviderPrivy, Operation: opCreateWallet,
			IdempotencyKey: externalID, Request: req, TargetType: targetWallet,
		},
		call: func(ctx context.Context, key string) (string, error) {
			w, err := s.findOrCreate(ctx, key, req)
			if err != nil {
				return "", err
			}
			return w.ID, s.saveWallet(ctx, appID, customerID, family, w)
		},
		save: func(context.Context, string) error { return nil },
	})
	if err != nil {
		return row, err
	}
	return s.liveWallet(ctx, appID, customerID, family)
}

// venueAccount returns the customer's account row on a venue, adding it with the wallet's address the first time.
func (s *Service) venueAccount(ctx context.Context, appID int, customerID uuid.UUID, venue, address string) (model.VenueAccount, error) {
	row := model.VenueAccount{AppID: appID, ID: store.NewID(), CustomerID: customerID, Venue: venue, AccountAddress: address}
	if _, err := s.db.NewInsert().Model(&row).On("conflict do nothing").Exec(ctx); err != nil {
		return row, store.Wrap(err)
	}
	var found model.VenueAccount
	err := s.db.NewSelect().Model(&found).
		Where("app_id = ?", appID).Where("customer_id = ?", customerID).Where("venue = ?", venue).Scan(ctx)
	if err != nil {
		return found, store.Wrap(err)
	}
	if found.AccountAddress != address {
		return found, ErrAddressMismatch
	}
	return found, nil
}

// allowOnTill adds a value for the customer's wallet to a till's allowlist once, keyed by prefix and value.
func (s *Service) allowOnTill(ctx context.Context, appID int, wallet model.CustomerWallet, allow TillAllowlist, prefix, value string) error {
	if allow == nil {
		return httpapi.NotConfigured(errNoConditionSet)
	}
	key := prefix + value
	_, err := run(ctx, s.db, step{
		intent: providercall.Intent{
			AppID: &appID, Provider: providercall.ProviderPrivy, Operation: opAllowRecipient,
			IdempotencyKey: key, Request: map[string]string{"address": value}, TargetType: targetWallet, TargetID: &wallet.ID,
		},
		call: func(ctx context.Context, key string) (string, error) {
			return value, allow.AllowRecipient(ctx, key, value)
		},
		save: func(context.Context, string) error { return nil },
	})
	return err
}

// findOrCreate returns the Privy wallet with the request's external id, creating it only when Privy has none.
func (s *Service) findOrCreate(ctx context.Context, key string, req privy.CreateWalletRequest) (*privy.Wallet, error) {
	w, err := s.wallet.FindWalletByExternalID(ctx, req.ChainType, req.ExternalID)
	if err == nil {
		return w, nil
	}
	if !errors.Is(err, privy.ErrNotFound) {
		return nil, err
	}
	return s.wallet.CreateWallet(ctx, key, req)
}

// saveDeposit stores a Privy wallet as the business's deposit address on a chain, auditing it when it is new.
func (s *Service) saveDeposit(ctx context.Context, appID int, chainID, family string, w *privy.Wallet, actor audit.Actor) error {
	row := model.BusinessDepositAddress{AppID: appID, ID: store.NewID(), ChainID: chainID, Address: normalize(family, w.Address), PrivyWalletID: w.ID}
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewInsert().Model(&row).On("conflict do nothing").Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return audit.Record(ctx, tx, audit.App(appID, actor, actionDepositCreated, targetDeposit, row.ID.String()).With(nil, depositView(row)))
	})
	return store.Wrap(err)
}

// saveWallet stores a Privy wallet as the customer's wallet of one chain family.
func (s *Service) saveWallet(ctx context.Context, appID int, customerID uuid.UUID, family string, w *privy.Wallet) error {
	row := model.CustomerWallet{AppID: appID, ID: store.NewID(), CustomerID: customerID, PrivyWalletID: w.ID, ChainFamily: family, Address: normalize(family, w.Address)}
	_, err := s.db.NewInsert().Model(&row).On("conflict do nothing").Exec(ctx)
	return store.Wrap(err)
}

// liveDeposit reads the business's active deposit address on one chain.
func (s *Service) liveDeposit(ctx context.Context, appID int, chainID string) (model.BusinessDepositAddress, error) {
	var row model.BusinessDepositAddress
	err := s.db.NewSelect().Model(&row).
		Where("app_id = ?", appID).Where("chain_id = ?", chainID).Where("status = 'active'").Scan(ctx)
	return row, store.Wrap(err)
}

// liveWallet reads the customer's active wallet of one chain family.
func (s *Service) liveWallet(ctx context.Context, appID int, customerID uuid.UUID, family string) (model.CustomerWallet, error) {
	var row model.CustomerWallet
	err := s.db.NewSelect().Model(&row).
		Where("app_id = ?", appID).Where("customer_id = ?", customerID).
		Where("chain_family = ?", family).Where("status = 'active'").Scan(ctx)
	return row, store.Wrap(err)
}

// depositFamily checks the chain is offered for deposits and returns its family.
func (s *Service) depositFamily(ctx context.Context, chainID string) (string, error) {
	offered := false
	for _, c := range s.opts.DepositChains {
		offered = offered || c == chainID
	}
	if !offered {
		return "", ErrChainNotAllowed
	}
	var chain model.Chain
	if err := s.db.NewSelect().Model(&chain).Where("id = ?", chainID).Where("status = 'active'").Scan(ctx); err != nil {
		return "", store.Wrap(err)
	}
	if chain.Family != familyEVM && chain.Family != familySolana {
		return "", ErrChainNotAllowed
	}
	return chain.Family, nil
}

// chainType maps a chain family to the Privy wallet type that holds it.
func chainType(family string) privy.ChainType {
	if family == familySolana {
		return privy.ChainSolana
	}
	return privy.ChainEthereum
}

// normalize lowercases EVM addresses and leaves Solana addresses alone, since base58 is case sensitive.
func normalize(family, address string) string {
	if family == familyEVM {
		return strings.ToLower(address)
	}
	return address
}

// WalletOwner returns the business's customer wallet at address on any chain, EVM ignoring case and Solana exactly, or store.ErrNotFound.
func (s *Service) WalletOwner(ctx context.Context, appID int, address string) (model.CustomerWallet, error) {
	var row model.CustomerWallet
	family, ok := addressFamily(address)
	if !ok {
		return row, store.ErrNotFound
	}
	err := s.db.NewSelect().Model(&row).Column("customer_id", "address").
		Where("chain_family = ?", family).
		Where("address = ?", normalize(family, address)).
		Where("app_id = ?", appID).
		Scan(ctx)
	return row, store.Wrap(err)
}

// CustomerWallets returns the active wallets of the given customers of a business, ordered by customer and chain family.
func (s *Service) CustomerWallets(ctx context.Context, appID int, customerIDs []uuid.UUID) ([]model.CustomerWallet, error) {
	var rows []model.CustomerWallet
	err := s.db.NewSelect().Model(&rows).Column("customer_id", "chain_family", "address").
		Where("app_id = ?", appID).
		Where("customer_id in (?)", bun.List(customerIDs)).
		Where("status = 'active'").
		Order("customer_id", "chain_family").
		Scan(ctx)
	return rows, err
}

// addressFamily names the chain family an address is written for: a 0x-prefixed hex address is EVM, a base58 public key Solana.
func addressFamily(address string) (string, bool) {
	if len(address) == 2+2*common.AddressLength && common.IsHexAddress(address) {
		return familyEVM, true
	}
	if _, err := sol.PublicKeyFromBase58(address); err == nil {
		return familySolana, true
	}
	return "", false
}
