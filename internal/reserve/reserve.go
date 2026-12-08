// Package reserve holds the reserve proposer's types and its two calls from the payout code: Propose writes the pending
// proposal for a reserve movement, keyed by the movement so a repeat writes nothing; Withdraw voids it when the payout
// is cancelled and refuses once staff have prepared it. Both run inside the caller's transaction when given one.
package reserve

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// These are the states a proposal moves through.
const (
	StatusPending   = "pending"
	StatusPrepared  = "prepared"
	StatusExecuted  = "executed"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusVoid      = "void"
)

// These are the movement and chain values the proposer reads.
const (
	kindPayout    = "business_payout"
	kindReturn    = "unattributed_return"
	roleReserve   = "reserve"
	familyEVM     = "evm"
	custodySafe   = "safe"
	custodySquads = "squads"
)

var (
	ErrNotPending     = httperror.Conflict("the reserve proposal is no longer waiting to be prepared")
	ErrNotPrepared    = httperror.Conflict("the reserve proposal is not prepared")
	ErrBeingSigned    = httperror.Conflict("payout's reserve transaction is already being signed")
	ErrNotSigner      = httperror.Unprocessable("that address is not an active signer of this reserve")
	ErrBadSignature   = httperror.Unprocessable("the signature is not a valid signature by that signer over the SafeTx hash")
	ErrWrongChain     = httperror.Unprocessable("this step does not apply to the reserve's chain")
	ErrOtherExecution = httperror.Conflict("a different execution transaction is already recorded")
	ErrNoChainReader  = errors.New("reserve: no chain reader for this chain")
	ErrWrongVaultTx   = errors.New("reserve: the vault transaction at the proposal's index is not ours")
	ErrUnknownCustody = errors.New("reserve: reserve custody is neither safe nor squads")
	ErrNotRebuildable = errors.New("reserve: this service does not rebuild that kind of reserve transaction")
)

// Completer closes the payout behind a movement; *payout.Service is one.
type Completer interface {
	MovementCompleted(ctx context.Context, tx bun.IDB, mv model.Movement) error
	MovementFailed(ctx context.Context, tx bun.IDB, mv model.Movement) error
}

// EVMChain is the part of *evm.Client the proposer reads: receipts, blocks and logs, to find what used a Safe nonce.
type EVMChain interface {
	evm.Headers
	evm.LogFilterer
	Receipt(ctx context.Context, hash common.Hash) (*types.Receipt, error)
}

// SafeNonces reads a Safe's current nonce; *safe.Reader is one.
type SafeNonces interface {
	Nonce(ctx context.Context, safe common.Address) (*big.Int, error)
}

// MultisigOf returns the Squads multisig behind a reserve wallet.
type MultisigOf func(reserve model.PlatformWallet) (sol.PublicKey, error)

// Chains holds what the proposer reads from each chain, keyed by chain id; Solana is shared by every Solana reserve.
type Chains struct {
	EVM        map[string]EVMChain
	Safes      map[string]SafeNonces
	EVMIDs     map[string]*big.Int
	Solana     squads.AccountReader
	MultisigOf MultisigOf
	// SafeLookback is how many blocks back the worker searches for what used a Safe nonce; zero means 200000.
	SafeLookback uint64
}

// Service proposes, prepares and settles reserve transactions.
type Service struct {
	app      *bun.DB
	platform bun.IDB
	chains   Chains
	gate     *signing.Gate
	payouts  Completer
	alerts   Alerter
	log      *zap.Logger
}

// New returns the proposer: app is a uf_app connection for the payout side and the worker, platform a uf_platform one for staff.
func New(app *bun.DB, platform bun.IDB, chains Chains, gate *signing.Gate, payouts Completer, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{app: app, platform: platform, chains: chains, gate: gate, payouts: payouts, log: log}
}

// SetAlerter sets who hears about reserve transactions that need a person.
func (s *Service) SetAlerter(a Alerter) {
	s.alerts = a
}

// SetCompleter sets who closes payouts, for wiring where the payout service is built after the proposer.
func (s *Service) SetCompleter(payouts Completer) {
	s.payouts = payouts
}

// Propose writes the pending proposal for a queued reserve movement; proposing it again writes nothing.
func (s *Service) Propose(ctx context.Context, mv model.Movement) error {
	return propose(ctx, s.app, mv)
}

// propose writes the pending proposal for one movement through db.
func propose(ctx context.Context, db bun.IDB, mv model.Movement) error {
	if mv.FromPlatformWalletID == nil {
		return fmt.Errorf("reserve: movement %s does not leave a platform wallet", mv.ID)
	}
	var w model.PlatformWallet
	if err := db.NewSelect().Model(&w).Where("id = ?", *mv.FromPlatformWalletID).Scan(ctx); err != nil {
		return fmt.Errorf("reserve: wallet of movement %s: %w", mv.ID, err)
	}
	if w.Role != roleReserve {
		return fmt.Errorf("reserve: movement %s does not leave a reserve", mv.ID)
	}
	p := model.ReserveProposal{MovementID: mv.ID, PlatformWalletID: w.ID, ChainID: w.ChainID, Status: StatusPending}
	_, err := db.NewInsert().Model(&p).ExcludeColumn("created_at", "updated_at").On("conflict (movement_id) do nothing").Exec(ctx)
	if err != nil {
		return fmt.Errorf("reserve: propose movement %s: %w", mv.ID, err)
	}
	return nil
}

// Withdraw voids the pending proposal of a payout being cancelled, inside the cancel's transaction, and refuses once it is prepared.
func (s *Service) Withdraw(ctx context.Context, tx bun.IDB, payoutID uuid.UUID) error {
	_, err := tx.NewUpdate().Model((*model.ReserveProposal)(nil)).Set("status = ?", StatusVoid).Set("updated_at = now()").
		Where("status = ?", StatusPending).
		Where("movement_id in (select id from movement where payout_id = ?)", payoutID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("reserve: void proposal of payout %s: %w", payoutID, err)
	}
	live, err := tx.NewSelect().Model((*model.ReserveProposal)(nil)).
		Where("status in (?)", bun.List([]string{StatusPrepared, StatusExecuted, StatusCompleted, StatusAbandoned})).
		Where("movement_id in (select id from movement where payout_id = ?)", payoutID).Exists(ctx)
	if err != nil {
		return fmt.Errorf("reserve: read proposal of payout %s: %w", payoutID, err)
	}
	if live {
		return ErrBeingSigned
	}
	return nil
}
