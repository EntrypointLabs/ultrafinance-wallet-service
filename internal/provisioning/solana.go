// Gets a customer ready for the Solana venues: one Privy Solana wallet shared by jupiter, phoenix and world, one
// venue_account row per Solana venue holding that wallet's public key, and the wallet's USDC token account on the
// Solana till's allowlist so the till may fund it. It runs under the same per-customer lock as EnsureCustomerReady and
// reuses its steps, so every outside call is written to provider_call first and every row is insert-on-conflict.
// SOLFloatTopUp is the rule for the SOL a funding sends along so the customer can pay fees and token account rent.

package provisioning

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the Solana venues a customer's Solana wallet trades on.
const (
	VenueJupiter = "jupiter"
	VenuePhoenix = "phoenix"
	VenueWorld   = "world"
)

// DefaultSOLFloatLamports is the SOL, in lamports, a customer's Solana wallet is topped up to on each funding: 0.01 SOL.
const DefaultSOLFloatLamports uint64 = 10_000_000

// SolanaVenues lists every Solana venue; the first Solana funding opens an account on each of them.
var SolanaVenues = []string{VenueJupiter, VenuePhoenix, VenueWorld}

var ErrUnknownVenue = errors.New("provisioning: unknown venue")

// IsSolanaVenue reports whether the venue trades through the customer's Solana wallet.
func IsSolanaVenue(venue string) bool {
	return slices.Contains(SolanaVenues, venue)
}

// WithSolanaTill sets the allowlist of the Solana till's Privy policy that customer USDC token accounts are added to.
func (s *Service) WithSolanaTill(allow TillAllowlist) *Service {
	s.solanaAllow = allow
	return s
}

// EnsureCustomerVenue gets the customer ready for the venue a funding is for: Hyperliquid exactly as EnsureCustomerReady, a Solana venue through the customer's Solana wallet.
func (s *Service) EnsureCustomerVenue(ctx context.Context, appID int, customerID uuid.UUID, venue string) (Ready, error) {
	switch {
	case venue == VenueHyperliquid:
		return s.EnsureCustomerReady(ctx, appID, customerID)
	case IsSolanaVenue(venue):
		var ready Ready
		err := lock.Advisory(ctx, s.db, fmt.Sprintf("provisioning:customer:%d:%s", appID, customerID), func(ctx context.Context) error {
			var err error
			ready, err = s.prepareSolana(ctx, appID, customerID, venue)
			return err
		})
		return ready, err
	default:
		return Ready{}, fmt.Errorf("%w: %q", ErrUnknownVenue, venue)
	}
}

// EnsureCustomerSolana gets the customer ready for a Solana venue and returns their Solana wallet's public key.
func (s *Service) EnsureCustomerSolana(ctx context.Context, appID int, customerID uuid.UUID, venue string) (string, error) {
	if !IsSolanaVenue(venue) {
		return "", fmt.Errorf("%w: %q is not a Solana venue", ErrUnknownVenue, venue)
	}
	ready, err := s.EnsureCustomerVenue(ctx, appID, customerID, venue)
	return ready.Wallet.Address, err
}

// prepareSolana makes the Solana wallet, every Solana venue account and the till allowlist entry while the customer's lock is held.
func (s *Service) prepareSolana(ctx context.Context, appID int, customerID uuid.UUID, venue string) (Ready, error) {
	if err := s.checkActive(ctx, appID, customerID); err != nil {
		return Ready{}, err
	}
	wallet, err := s.customerWallet(ctx, appID, customerID, familySolana)
	if err != nil {
		return Ready{}, err
	}
	ready := Ready{Wallet: wallet}
	for _, v := range SolanaVenues {
		account, err := s.venueAccount(ctx, appID, customerID, v, wallet.Address)
		if err != nil {
			return Ready{}, err
		}
		if v == venue {
			ready.VenueAccount = account
		}
	}
	ata, err := s.usdcAccount(ctx, wallet.Address)
	if err != nil {
		return Ready{}, err
	}
	if err := s.allowOnTill(ctx, appID, wallet, s.solanaAllow, "solana_till_allow_", ata); err != nil {
		return Ready{}, err
	}
	return ready, nil
}

// usdcAccount returns the owner's USDC associated token account on Solana, the value the Solana till's policy checks.
func (s *Service) usdcAccount(ctx context.Context, owner string) (string, error) {
	usdc, err := store.USDC(ctx, s.db, seed.ChainSolana)
	if err != nil {
		return "", err
	}
	if usdc.ContractAddress == nil {
		return "", fmt.Errorf("provisioning: USDC on %s has no mint", seed.ChainSolana)
	}
	return solana.FindATA(owner, *usdc.ContractAddress, sol.TokenProgramID.String())
}

// SOLFloatTopUp returns the lamports to send so a wallet holding currentLamports reaches floatLamports, and 0 when it already has that much.
func SOLFloatTopUp(currentLamports, floatLamports uint64) uint64 {
	if currentLamports >= floatLamports {
		return 0
	}
	return floatLamports - currentLamports
}
