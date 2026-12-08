// Request and reply shapes for payout destinations and payouts. Amounts are strings of whole base units, and a
// destination's bank details are only ever a provider's reference, never account numbers.

package payout

import (
	"time"

	"github.com/google/uuid"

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

// ApprovalView is an open payout with who asked for it and, when the reserve pays it, how many of the reserve's signers approved its transaction so far.
type ApprovalView struct {
	PayoutView
	RequestedBy    uuid.UUID `json:"requested_by"`
	ProposalStatus *string   `json:"proposal_status"`
	Signatures     int       `json:"signatures"`
	Threshold      *int      `json:"threshold"`
}

// approvalsReply lists a business's open payouts and their signing progress.
type approvalsReply struct {
	Items []ApprovalView `json:"items"`
}
