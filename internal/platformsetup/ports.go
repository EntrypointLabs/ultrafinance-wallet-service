// The outside systems platform setup talks to, as small interfaces the caller fills in: where intents are
// recorded before an outside call, the Privy wallet API, an EVM chain for reading Safes, and Solana for reading
// Squads accounts and getting a block hash. Keeping them small lets tests swap in fakes.

package platformsetup

import (
	"context"

	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// Intent describes one outside call about to be made, recorded before it goes out.
type Intent struct {
	Provider       string
	Operation      string
	IdempotencyKey string
	Request        any
	TargetType     string
	TargetID       uuid.UUID
}

// IntentRecorder records outside calls before they are made and what happened after.
type IntentRecorder interface {
	Begin(ctx context.Context, in Intent) error
	MarkSucceeded(ctx context.Context, idempotencyKey, providerRef string) error
	MarkFailed(ctx context.Context, idempotencyKey, reason string) error
}

// Wallets is the part of the Privy client that platform setup uses.
type Wallets interface {
	CreateWallet(ctx context.Context, idempotencyKey string, req privy.CreateWalletRequest) (*privy.Wallet, error)
	FindWalletByExternalID(ctx context.Context, chainType privy.ChainType, externalID string) (*privy.Wallet, error)
	CreatePolicy(ctx context.Context, idempotencyKey string, in privy.PolicyInput) (*privy.Policy, error)
	CreateAggregation(ctx context.Context, idempotencyKey string, in privy.AggregationInput) (*privy.Aggregation, error)
	UpdateWallet(ctx context.Context, walletID string, req privy.UpdateWalletRequest) (*privy.Wallet, error)
	GetWallet(ctx context.Context, walletID string) (*privy.Wallet, error)
}

// SolanaChain reads Solana accounts and gives a recent block hash to build transactions with.
type SolanaChain interface {
	squads.AccountReader
	LatestBlockhash(ctx context.Context) (solana.Blockhash, error)
}

// EVMChain runs read-only contract calls on the EVM chain that holds the Safe reserve.
type EVMChain interface {
	safe.Caller
}
