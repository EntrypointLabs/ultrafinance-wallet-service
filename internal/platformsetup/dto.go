// Request and reply bodies of the platform setup routes, and the conversions from database rows to replies.
// Amounts travel as strings of whole base units. Addresses in replies are as stored: lower case for EVM
// chains, base58 for Solana. Transactions for staff to submit are returned unsigned, except that a Squads
// create carries the create key's signature, which only this service can give.

package platformsetup

import (
	"time"

	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// SignerInput names one person who will sign for a reserve.
type SignerInput struct {
	Label   string `json:"label" binding:"required,max=100"`
	Address string `json:"address" binding:"required,max=100"`
	Device  string `json:"device" binding:"required,oneof=hardware_wallet mobile_wallet other"`
}

// AddSignerRequest adds or swaps in a reserve signer; on a live Squads reserve, proposer is the active signer
// who pays for and proposes the change.
type AddSignerRequest struct {
	SignerInput
	Proposer string `json:"proposer" binding:"max=100"`
}

// ProposerRequest names the active Squads signer who pays for and proposes a reserve change.
type ProposerRequest struct {
	Proposer string `json:"proposer" binding:"max=100"`
}

// CreateReserveRequest asks for a reserve multisig on one chain.
type CreateReserveRequest struct {
	ChainID    string        `json:"chain_id" binding:"required,max=32"`
	Label      string        `json:"label" binding:"required,max=100"`
	DeploySalt string        `json:"deploy_salt" binding:"required,min=8,max=100"`
	Threshold  int           `json:"threshold" binding:"required,min=2,max=10"`
	Signers    []SignerInput `json:"signers" binding:"required,min=3,max=10,dive"`
}

// CreateWalletRequest asks for a till, gas or builder wallet held in Privy; the builder lives on HyperCore only.
type CreateWalletRequest struct {
	Role    string `json:"role" binding:"required,oneof=till gas builder"`
	ChainID string `json:"chain_id" binding:"required,max=32"`
	Label   string `json:"label" binding:"required,max=100"`
}

// PolicyRequest sets what a till or gas wallet may sign.
type PolicyRequest struct {
	Recipients              []string          `json:"recipients" binding:"max=100,dive,max=100"`
	RecipientConditionSetID string            `json:"recipient_condition_set_id" binding:"max=100"`
	WithdrawDestinations    []string          `json:"withdraw_destinations" binding:"max=100,dive,max=100"`
	CCTPDestinations        []CCTPDestination `json:"cctp_destinations" binding:"max=20,dive"`
	CCTPWithdrawals         []CCTPDestination `json:"cctp_withdrawals" binding:"max=20,dive"`
	ExtraPrograms           []string          `json:"extra_programs" binding:"max=10,dive,max=100"`
	MaxPerTransfer          *string           `json:"max_per_transfer"`
	DailyCap                *string           `json:"daily_cap"`
}

// CCTPDestination names one of our own tills, by chain and address, that a till may send USDC to through Circle: an
// EVM till's burns, or the HyperCore till's withdrawals. The policy pins the Circle domain, the mint recipient, the
// caller that may mint and the exact hook data worked out from it, so no other place can be reached.
type CCTPDestination struct {
	ChainID string `json:"chain_id" binding:"required,max=32"`
	Address string `json:"address" binding:"required,max=100"`
}

// SpendingLimitRequest proposes a till's standing pull on its reserve.
type SpendingLimitRequest struct {
	TillWalletID  uuid.UUID `json:"till_wallet_id" binding:"required"`
	AssetID       int       `json:"asset_id" binding:"required"`
	Amount        string    `json:"amount" binding:"required"`
	PeriodSeconds int       `json:"period_seconds" binding:"required,min=60"`
	Proposer      string    `json:"proposer" binding:"max=100"`
}

// FloatRuleRequest sets how much a till holds and where it refills from.
type FloatRuleRequest struct {
	SourceWalletID uuid.UUID `json:"source_wallet_id" binding:"required"`
	LowWater       string    `json:"low_water" binding:"required"`
	Target         string    `json:"target" binding:"required"`
	HighWater      *string   `json:"high_water"`
	MaxPerTransfer *string   `json:"max_per_transfer"`
	MaxPerDay      *string   `json:"max_per_day"`
}

// PauseRequest gives the reason a wallet is paused.
type PauseRequest struct {
	Reason string `json:"reason" binding:"required,max=500"`
}

// WalletView is a platform wallet as the API shows it.
type WalletView struct {
	ID            uuid.UUID  `json:"id"`
	Role          string     `json:"role"`
	ChainID       string     `json:"chain_id"`
	Custody       string     `json:"custody"`
	Label         string     `json:"label"`
	Address       *string    `json:"address"`
	PrivyWalletID *string    `json:"privy_wallet_id,omitempty"`
	Threshold     *int16     `json:"threshold,omitempty"`
	Status        string     `json:"status"`
	PausedReason  *string    `json:"paused_reason,omitempty"`
	ActivatedAt   *time.Time `json:"activated_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// SignerView is a reserve signer as the API shows it.
type SignerView struct {
	ID            uuid.UUID  `json:"id"`
	Label         string     `json:"label"`
	SignerAddress string     `json:"signer_address"`
	Device        string     `json:"device"`
	Status        string     `json:"status"`
	AddedAt       *time.Time `json:"added_at,omitempty"`
	RemovedAt     *time.Time `json:"removed_at,omitempty"`
}

// EVMCall is a contract call staff submit from their own wallet.
type EVMCall struct {
	To   string `json:"to"`
	Data string `json:"data"`
}

// SafeProposal is a reserve transaction the Safe signers sign and execute.
type SafeProposal struct {
	Safe       string `json:"safe"`
	To         string `json:"to"`
	Value      string `json:"value"`
	Data       string `json:"data"`
	Operation  uint8  `json:"operation"`
	Nonce      string `json:"nonce"`
	SafeTxHash string `json:"safe_tx_hash"`
}

// SolanaProposal is a Solana transaction for staff to sign with their own keys and send; with OnChain set it is already there and there is nothing to send.
type SolanaProposal struct {
	Transaction      string `json:"transaction,omitempty"`
	FeePayer         string `json:"fee_payer"`
	TransactionIndex uint64 `json:"transaction_index,omitempty"`
	OnChain          bool   `json:"on_chain,omitempty"`
}

// ReserveView is a reserve, its signers, and what staff must submit to create it or change its signers on chain.
type ReserveView struct {
	Wallet         WalletView      `json:"wallet"`
	Signers        []SignerView    `json:"signers"`
	SafeDeploy     *EVMCall        `json:"safe_deploy,omitempty"`
	SquadsCreate   *SolanaProposal `json:"squads_create,omitempty"`
	SafeProposal   *SafeProposal   `json:"safe_proposal,omitempty"`
	SquadsProposal *SolanaProposal `json:"squads_proposal,omitempty"`
}

// SpendingLimitView is a spending limit and, while it is being added or revoked, the reserve transaction that does it.
type SpendingLimitView struct {
	ID              uuid.UUID       `json:"id"`
	ChainID         string          `json:"chain_id"`
	ReserveWalletID uuid.UUID       `json:"reserve_wallet_id"`
	TillWalletID    uuid.UUID       `json:"till_wallet_id"`
	AssetID         int             `json:"asset_id"`
	Amount          model.Amount    `json:"amount"`
	PeriodSeconds   int             `json:"period_seconds"`
	OnchainRef      *string         `json:"onchain_ref,omitempty"`
	Status          string          `json:"status"`
	SyncedAt        *time.Time      `json:"synced_at,omitempty"`
	DriftDetectedAt *time.Time      `json:"drift_detected_at,omitempty"`
	SafeProposal    *SafeProposal   `json:"safe_proposal,omitempty"`
	SquadsProposal  *SolanaProposal `json:"squads_proposal,omitempty"`
}

// FloatRuleView is a till's float rule as the API shows it.
type FloatRuleView struct {
	TillWalletID   uuid.UUID     `json:"till_wallet_id"`
	ChainID        string        `json:"chain_id"`
	AssetID        int           `json:"asset_id"`
	SourceWalletID uuid.UUID     `json:"source_wallet_id"`
	LowWater       model.Amount  `json:"low_water"`
	Target         model.Amount  `json:"target"`
	HighWater      *model.Amount `json:"high_water"`
	MaxPerTransfer *model.Amount `json:"max_per_transfer"`
	MaxPerDay      *model.Amount `json:"max_per_day"`
	UpdatedAt      time.Time     `json:"updated_at"`
}

// PolicyView reports the Privy policy now attached to a wallet.
type PolicyView struct {
	Wallet        WalletView `json:"wallet"`
	PolicyID      string     `json:"policy_id"`
	AggregationID string     `json:"aggregation_id,omitempty"`
}

// walletView turns a platform wallet row into its reply.
func walletView(w model.PlatformWallet) WalletView {
	return WalletView{
		ID: w.ID, Role: w.Role, ChainID: w.ChainID, Custody: w.Custody, Label: w.Label, Address: w.Address,
		PrivyWalletID: w.PrivyWalletID, Threshold: w.Threshold, Status: w.Status, PausedReason: w.PausedReason,
		ActivatedAt: w.ActivatedAt, CreatedAt: w.CreatedAt,
	}
}

// signerView turns a signer row into its reply.
func signerView(s model.PlatformWalletSigner) SignerView {
	return SignerView{
		ID: s.ID, Label: s.Label, SignerAddress: s.SignerAddress, Device: s.Device, Status: s.Status,
		AddedAt: s.AddedAt, RemovedAt: s.RemovedAt,
	}
}

// signerViews turns signer rows into their replies.
func signerViews(rows []model.PlatformWalletSigner) []SignerView {
	out := make([]SignerView, 0, len(rows))
	for _, s := range rows {
		out = append(out, signerView(s))
	}
	return out
}

// limitView turns a spending limit row into its reply.
func limitView(l model.ReserveSpendingLimit) SpendingLimitView {
	return SpendingLimitView{
		ID: l.ID, ChainID: l.ChainID, ReserveWalletID: l.ReserveWalletID, TillWalletID: l.TillWalletID, AssetID: l.AssetID,
		Amount: l.Amount, PeriodSeconds: l.PeriodSeconds, OnchainRef: l.OnchainRef, Status: l.Status,
		SyncedAt: l.SyncedAt, DriftDetectedAt: l.DriftDetectedAt,
	}
}

// floatRuleView turns a float rule row into its reply.
func floatRuleView(r model.TillFloatRule) FloatRuleView {
	return FloatRuleView{
		TillWalletID: r.TillWalletID, ChainID: r.ChainID, AssetID: r.AssetID, SourceWalletID: r.SourceWalletID,
		LowWater: r.LowWater, Target: r.Target, HighWater: r.HighWater, MaxPerTransfer: r.MaxPerTransfer, MaxPerDay: r.MaxPerDay, UpdatedAt: r.UpdatedAt,
	}
}
