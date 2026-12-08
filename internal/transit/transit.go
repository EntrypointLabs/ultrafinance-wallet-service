// Package transit holds the executor's types and what it needs from outside: a Chain per chain id that signs,
// broadcasts and checks steps, an Attestor for Circle's Iris API, and a SigningGate that decides whether a wallet may
// sign. New wires them together; the executor itself owns every database write.
package transit

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
)

// These are the movement kinds and routes the executor runs.
const (
	KindDepositSweep  = "deposit_sweep"
	KindReserveToTill = "reserve_to_till"
	KindTillRebalance = "till_rebalance"
	KindPayout        = "business_payout"
	RouteSameChain    = "same_chain"
	RouteCCTPFast     = "cctp_fast"
	RouteCCTPStandard = "cctp_standard"
)

// These are the leg actions the executor writes.
const (
	ActionTransfer          = "transfer"
	ActionSpendingLimitPull = "spending_limit_pull"
	ActionCCTPBurn          = "cctp_burn"
	ActionCCTPMint          = "cctp_mint"
)

// These are the states a leg moves through.
const (
	LegPending   = "pending"
	LegSigning   = "signing"
	LegBroadcast = "broadcast"
	LegConfirmed = "confirmed"
	LegFailed    = "failed"
	LegDropped   = "dropped"
)

// These are the states a movement moves through.
const (
	MovementRequested  = "requested"
	MovementQueued     = "queued"
	MovementInProgress = "in_progress"
	MovementCompleted  = "completed"
	MovementFailed     = "failed"
)

// These are the states a chain reports for a sent step.
const (
	StatePending   = "pending"
	StateConfirmed = "confirmed"
	StateFailed    = "failed"
	StateGone      = "gone"
)

var (
	ErrNotHandled      = errors.New("transit: movement is not one the executor runs")
	ErrNoChain         = errors.New("transit: no chain adapter for this chain")
	ErrBadMovement     = errors.New("transit: movement is missing what its kind needs")
	ErrAmountMismatch  = errors.New("transit: attested amount differs from the movement")
	ErrNoMessageHash   = errors.New("transit: confirmed burn carried no CCTP message")
	ErrUnsupportedStep = errors.New("transit: chain cannot run this step")
	ErrNoPayouts       = errors.New("transit: no payout completer is configured")
)

// End is one side of a movement: the chain and address the coins sit at, and how the ledger names that place.
type End struct {
	ChainID        string
	Address        string
	Account        ledger.AccountKey
	PlatformWallet *model.PlatformWallet
}

// Step is everything a chain adapter needs to sign one leg.
type Step struct {
	Movement      model.Movement
	Leg           model.MovementLeg
	From          End
	To            End
	Token         string
	Decimals      int16
	Amount        *big.Int
	Confirmations int
	Burn          *cctp.BurnRequest
	Message       []byte
	Attestation   []byte
	SpendingLimit *model.ReserveSpendingLimit
	Withdraw      *Withdrawal
	Taken         []string
	// Earlier are the hashes of earlier attempts of the leg that used the same nonce, newest first.
	Earlier []string
}

// Signed is a signed transaction that has not been broadcast yet, and for a Solana burn the event account it creates.
type Signed struct {
	TxHash       string
	Raw          []byte
	Nonce        *int64
	EventAccount string
}

// Outcome is what a chain says about a sent step; TxHash replaces the leg's reference when the step's real
// transaction is only learned on checking, as for the HyperEVM burn of a HyperCore withdrawal.
type Outcome struct {
	State       string
	FeeAmount   *big.Int
	MessageHash string
	NonceFree   bool
	Reason      string
	TxHash      string
}

// Chain signs, broadcasts and checks steps on one chain.
type Chain interface {
	Prepare(ctx context.Context, step Step) (Signed, error)
	Broadcast(ctx context.Context, step Step, signed Signed) error
	Check(ctx context.Context, step Step) (Outcome, error)
}

// Attestor reads fees and attested messages from Circle's Iris API and asks it to attest again; *cctp.Client is one.
type Attestor interface {
	Fees(ctx context.Context, q cctp.FeeQuery) ([]cctp.RouteFee, error)
	Messages(ctx context.Context, source cctp.Domain, txHash string) ([]cctp.IrisMessage, cctp.AttestationStatus, error)
	Reattest(ctx context.Context, eventNonce string) error
}

// StuckLeg is a leg that has waited on Circle longer than it should, for staff to look at.
type StuckLeg struct {
	MovementID uuid.UUID
	LegID      uuid.UUID
	Code       string
	Detail     string
	Since      time.Time
}

// Alerter tells staff about a leg that is stuck; *alert.Staff is one.
type Alerter interface {
	StuckLeg(ctx context.Context, s StuckLeg) error
}

// PayoutCompleter closes the payout behind a business_payout movement in the transaction that finishes it; *payout.Service is one.
type PayoutCompleter interface {
	MovementCompleted(ctx context.Context, tx bun.IDB, mv model.Movement) error
	MovementFailed(ctx context.Context, tx bun.IDB, mv model.Movement) error
}

// SigningGate is the service's one signing gate, *signing.Gate; it runs inside the transaction that claims the leg.
type SigningGate interface {
	Check(ctx context.Context, db bun.IDB, mv model.Movement, leg model.MovementLeg, from signing.Party, lockCaps bool) error
}

// Options tunes the executor; zero values take the defaults.
type Options struct {
	Network        cctp.Network
	FeeBufferPct   int64
	EVMDropAfter   time.Duration
	BatchSize      int
	StepsPerRun    int
	ForwardDexPerp bool
	Fees           *fees.Service
	// ForwardAlertAfter is how long a forwarded mint may wait on Circle before staff are told.
	ForwardAlertAfter time.Duration
	// ReclaimAfter is how long after a Solana burn its event account's rent is reclaimed; Circle's window is five days.
	ReclaimAfter time.Duration
	Alerts       Alerter
	// Payouts closes the payout of a till's business_payout movement when it confirms or fails.
	Payouts PayoutCompleter
	// PrepareTries is how often a leg may fail to be signed before it fails and, on EVM, its nonce is filled.
	PrepareTries int
	// PrepareGiveUpAfter is how old a leg must also be before the executor gives up signing it.
	PrepareGiveUpAfter time.Duration
}

// Executor advances movements leg by leg.
type Executor struct {
	db     *bun.DB
	chains map[string]Chain
	iris   Attestor
	gate   SigningGate
	log    *zap.Logger
	addrs  cctp.Addresses
	opts   Options
	turns  *turns
}

// New builds an executor from one chain adapter per chain id, the Iris client and the signing gate.
func New(db *bun.DB, chains map[string]Chain, iris Attestor, gate SigningGate, log *zap.Logger, opts Options) (*Executor, error) {
	if opts.Network == "" {
		opts.Network = cctp.Testnet
	}
	addrs, ok := cctp.AddressesFor(opts.Network)
	if !ok {
		return nil, errors.New("transit: unknown CCTP network")
	}
	if opts.FeeBufferPct <= 0 {
		opts.FeeBufferPct = 20
	}
	if opts.EVMDropAfter <= 0 {
		opts.EVMDropAfter = 10 * time.Minute
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 50
	}
	if opts.StepsPerRun <= 0 {
		opts.StepsPerRun = 8
	}
	if log == nil {
		log = zap.NewNop()
	}
	if opts.ForwardAlertAfter <= 0 {
		opts.ForwardAlertAfter = 30 * time.Minute
	}
	if opts.ReclaimAfter <= 0 {
		opts.ReclaimAfter = 5*24*time.Hour + time.Hour
	}
	if opts.Fees == nil {
		opts.Fees = fees.NewService(nil, nil, log)
	}
	if opts.PrepareTries <= 0 {
		opts.PrepareTries = 10
	}
	if opts.PrepareGiveUpAfter <= 0 {
		opts.PrepareGiveUpAfter = 30 * time.Minute
	}
	return &Executor{
		db: db, chains: chains, iris: iris, gate: gate, log: log, addrs: addrs, opts: opts,
		turns: &turns{},
	}, nil
}

// Handles reports whether the executor runs this movement; a business_payout counts only when it pays from a till.
func Handles(m model.Movement) bool {
	if m.Route == RouteCCTPFast || m.Route == RouteCCTPStandard {
		return true
	}
	return m.Route == RouteSameChain && (slices.Contains(sameChainKinds, m.Kind) || m.Kind == KindPayout)
}

// sameChainKinds are the movement kinds the executor runs as one transfer on one chain.
var sameChainKinds = []string{KindDepositSweep, KindReserveToTill, KindTillToReserve}
