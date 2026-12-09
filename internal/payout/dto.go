// Request and reply shapes for payout destinations and payouts. Amounts are strings of whole base units, and a
// destination's bank details are only ever a provider's reference, never account numbers.

package payout

import (
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// destinationRequest is a payout destination to add, as vendoring sends it for the console.
type destinationRequest struct {
	Kind               string `json:"kind" binding:"required,oneof=bank usdc"`
	Label              string `json:"label" binding:"required,min=1,max=100"`
	ChainID            string `json:"chain_id" binding:"omitempty,max=32"`
	Address            string `json:"address" binding:"omitempty,max=64"`
	Provider           string `json:"provider" binding:"omitempty,max=64"`
	ProviderAccountRef string `json:"provider_account_ref" binding:"omitempty,max=255"`
}

// serviceDestinationRequest is the body of POST /internal/v1/apps/{app_id}/payout-destinations: a destination and the console user who asked for it.
type serviceDestinationRequest struct {
	destinationRequest
	RequestedBy uuid.UUID `json:"requested_by" binding:"required"`
}

// payoutRequest is the body of POST /v1/payouts.
type payoutRequest struct {
	DestinationID uuid.UUID    `json:"destination_id" binding:"required"`
	Source        string       `json:"source" binding:"required,oneof=treasury fee_revenue"`
	AssetID       int          `json:"asset_id" binding:"required,min=1"`
	Amount        model.Amount `json:"amount"`
}

// servicePayoutRequest is the body of POST /internal/v1/apps/{app_id}/payouts: the payout and the console user who asked for it; without asset_id a payout to a USDC destination is made in USDC on the destination's chain.
type servicePayoutRequest struct {
	DestinationID uuid.UUID    `json:"destination_id" binding:"required"`
	Source        string       `json:"source" binding:"required,oneof=treasury fee_revenue"`
	AssetID       int          `json:"asset_id" binding:"omitempty,min=1"`
	Amount        model.Amount `json:"amount"`
	RequestedBy   uuid.UUID    `json:"requested_by" binding:"required"`
}

// DestinationView is a payout destination as the API shows it.
type DestinationView struct {
	ID                 uuid.UUID  `json:"id"`
	Kind               string     `json:"kind"`
	Label              string     `json:"label"`
	ChainID            *string    `json:"chain_id,omitempty"`
	Address            *string    `json:"address,omitempty"`
	Provider           *string    `json:"provider,omitempty"`
	ProviderAccountRef *string    `json:"provider_account_ref,omitempty"`
	Status             string     `json:"status"`
	ActiveFrom         time.Time  `json:"active_from"`
	RemovedAt          *time.Time `json:"removed_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
}

// PayoutView is a payout as the API shows it.
type PayoutView struct {
	ID             uuid.UUID    `json:"id"`
	DestinationID  uuid.UUID    `json:"destination_id"`
	Source         string       `json:"source"`
	AssetID        int          `json:"asset_id"`
	Amount         model.Amount `json:"amount"`
	Status         string       `json:"status"`
	FiatTransferID *uuid.UUID   `json:"fiat_transfer_id,omitempty"`
	FailureCode    *string      `json:"failure_code,omitempty"`
	CompletedAt    *time.Time   `json:"completed_at,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`

	ApprovalsRequired int16      `json:"approvals_required,omitempty"`
	ApprovedAt        *time.Time `json:"approved_at,omitempty"`
}

// destinationView converts a destination row into its API shape.
func destinationView(d model.PayoutDestination) DestinationView {
	return DestinationView{
		ID: d.ID, Kind: d.Kind, Label: d.Label, ChainID: d.ChainID, Address: d.Address, Provider: d.Provider,
		ProviderAccountRef: d.ProviderAccountRef, Status: d.Status, ActiveFrom: d.ActiveFrom, RemovedAt: d.RemovedAt, CreatedAt: d.CreatedAt,
	}
}

// payoutView converts a payout row into its API shape.
func payoutView(p model.Payout) PayoutView {
	return PayoutView{
		ID: p.ID, DestinationID: p.PayoutDestinationID, Source: p.Source, AssetID: p.AssetID, Amount: p.Amount, Status: p.Status,
		FiatTransferID: p.FiatTransferID, FailureCode: p.FailureCode, CompletedAt: p.CompletedAt, CreatedAt: p.CreatedAt,
		ApprovalsRequired: p.ApprovalsRequired, ApprovedAt: p.ApprovedAt,
	}
}

// destinationID returns a destination view's id, the cursor of the list.
func destinationID(d model.PayoutDestination) uuid.UUID { return d.ID }

// payoutID returns a payout's id, the cursor of the list.
func payoutID(p model.Payout) uuid.UUID { return p.ID }

// proposalRow is the reserve proposal of one payout and the signers its reserve needs.
type proposalRow struct {
	PayoutID   uuid.UUID `bun:"payout_id"`
	ProposalID uuid.UUID `bun:"proposal_id"`
	Status     string    `bun:"status"`
	Threshold  *int      `bun:"threshold"`
}

// DecisionView is one person's approval or rejection of a payout.
type DecisionView struct {
	DecidedBy uuid.UUID `json:"decided_by"`
	Decision  string    `json:"decision"`
	CreatedAt time.Time `json:"created_at"`
}

// ApprovalView is a payout with who asked for it, whether it still waits for the business's own people and what they decided, and, when the reserve pays it, its reserve transaction and how many of the reserve's signers approved it so far.
type ApprovalView struct {
	PayoutView
	RequestedBy      uuid.UUID      `json:"requested_by"`
	AwaitingApproval bool           `json:"awaiting_approval"`
	Decisions        []DecisionView `json:"decisions"`
	ProposalID       *uuid.UUID     `json:"proposal_id"`
	ProposalStatus   *string        `json:"proposal_status"`
	Signatures       int            `json:"signatures"`
	Threshold        *int           `json:"threshold"`
}

// StaffPayoutView is a payout as staff see it: its business, who asked for it, its approvals and its reserve transaction.
type StaffPayoutView struct {
	ApprovalView
	AppID int `json:"app_id"`
}

// policyRequest is the body of PUT /internal/v1/apps/{app_id}/payout-approval-policy: the policy and the console user who saved it.
type policyRequest struct {
	ThresholdUSD      *decimal.Decimal `json:"threshold_usd" binding:"required" swaggertype:"string"`
	ApprovalsRequired *int16           `json:"approvals_required" binding:"required,min=0,max=3"`
	AdminsMayApprove  *bool            `json:"admins_may_approve" binding:"required"`
	RequestedBy       uuid.UUID        `json:"requested_by" binding:"required"`
}

// PolicyView is a business's payout approval policy; approvals_required 0 means approvals are off.
type PolicyView struct {
	ThresholdUSD      decimal.Decimal `json:"threshold_usd" swaggertype:"string"`
	ApprovalsRequired int16           `json:"approvals_required"`
	AdminsMayApprove  bool            `json:"admins_may_approve"`
	UpdatedBy         *uuid.UUID      `json:"updated_by"`
	UpdatedAt         *time.Time      `json:"updated_at"`
}

// policyView converts a policy row into its API shape; a policy never saved has nobody and no time on it.
func policyView(p model.PayoutApprovalPolicy, saved bool) PolicyView {
	view := PolicyView{ThresholdUSD: p.ThresholdUSD, ApprovalsRequired: p.ApprovalsRequired, AdminsMayApprove: p.AdminsMayApprove}
	if saved {
		view.UpdatedBy, view.UpdatedAt = &p.UpdatedBy, &p.UpdatedAt
	}
	return view
}

// approveRequest is the body of POST /internal/v1/apps/{app_id}/payouts/{id}/approve: the console user who approves.
type approveRequest struct {
	DecidedBy uuid.UUID `json:"decided_by" binding:"required"`
}

// rejectRequest is the body of POST /internal/v1/apps/{app_id}/payouts/{id}/reject: the console user who rejects and why.
type rejectRequest struct {
	DecidedBy uuid.UUID `json:"decided_by" binding:"required"`
	Reason    string    `json:"reason" binding:"omitempty,max=500"`
}

// approvalsReply lists a business's open payouts and their signing progress.
type approvalsReply struct {
	Items []ApprovalView `json:"items"`
}

// SampleEvents returns a realistic payload for each payout webhook, built the way the real ones are, for console test sends.
func SampleEvents() map[string]any {
	now := time.Now().UTC()
	created := now.Add(-10 * time.Minute)
	done := model.Payout{
		ID: uuid.New(), PayoutDestinationID: uuid.New(), Source: "treasury", AssetID: 1, Amount: model.MustAmount("500000000"),
		Status: statusCompleted, CompletedAt: &now, CreatedAt: created,
	}
	failed := done
	code := failureMovementError
	failed.ID, failed.Status, failed.CompletedAt, failed.FailureCode = uuid.New(), statusFailed, nil, &code
	waiting := done
	waiting.ID, waiting.Status, waiting.CompletedAt, waiting.ApprovalsRequired = uuid.New(), statusRequested, nil, 2
	approved := waiting
	approved.ApprovedAt = &now
	rejected := waiting
	rejectedCode := failureDeclined
	rejected.Status, rejected.FailureCode = statusCancelled, &rejectedCode
	return map[string]any{
		TopicCompleted: payoutView(done), TopicFailed: payoutView(failed),
		TopicApprovalRequested: payoutView(waiting), TopicApproved: payoutView(approved), TopicRejected: payoutView(rejected),
	}
}
