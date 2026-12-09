// The messages a payout approval queues: the payout.approval_requested, payout.approved and payout.rejected webhook
// events, each carrying the payout, and the rows that have the vendoring service email the people who may approve
// and the person who asked. Every row is keyed by the payout, so a retried request queues nothing twice.

package payout

import (
	"context"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the webhook events of a payout approval and the outbox topics that have its people emailed.
const (
	TopicApprovalRequested      = "payout.approval_requested"
	TopicApproved               = "payout.approved"
	TopicRejected               = "payout.rejected"
	TopicApprovalRequestedEmail = "payout_approval.requested"
	TopicApprovalDecidedEmail   = "payout_approval.decided"
)

// ApprovalEmail is the payload of the approval emails: the payout, its amount and destination in words, who asked, who may approve and, once decided, who decided and why.
type ApprovalEmail struct {
	Payout           PayoutView `json:"payout"`
	Amount           string     `json:"amount"`
	Unit             string     `json:"unit"`
	Destination      string     `json:"destination"`
	RequestedBy      uuid.UUID  `json:"requested_by"`
	AdminsMayApprove bool       `json:"admins_may_approve"`
	Decision         string     `json:"decision,omitempty"`
	DecidedBy        *uuid.UUID `json:"decided_by,omitempty"`
	Reason           string     `json:"reason,omitempty"`
	At               time.Time  `json:"at"`
}

// announceApproval queues one approval webhook event and its email for a payout, once per payout and topic; decision is nil while the payout still waits.
func announceApproval(ctx context.Context, tx bun.IDB, p model.Payout, topic, emailTopic string, decision *model.PayoutDecision) error {
	p, err := getPayout(ctx, tx, p.AppID, p.ID)
	if err != nil {
		return err
	}
	if err := outbox.Enqueue(ctx, tx, p.AppID, topic, p.ID.String(), payoutView(p)); err != nil {
		return err
	}
	asset, err := getAsset(ctx, tx, p.AssetID)
	if err != nil {
		return err
	}
	dest, err := getDestination(ctx, tx, p.AppID, p.PayoutDestinationID)
	if err != nil {
		return err
	}
	policy, _, err := getPolicy(ctx, tx, p.AppID)
	if err != nil {
		return err
	}
	mail := ApprovalEmail{
		Payout: payoutView(p), Amount: decimal.NewFromBigInt(p.Amount.BigInt(), -int32(asset.Decimals)).String(), Unit: asset.Unit,
		Destination: dest.Label, RequestedBy: p.RequestedBy, AdminsMayApprove: policy.AdminsMayApprove, At: p.UpdatedAt,
	}
	if decision != nil {
		mail.Decision, mail.DecidedBy = decision.Decision, &decision.ConsoleUserID
		if decision.Reason != nil {
			mail.Reason = *decision.Reason
		}
	}
	return outbox.Enqueue(ctx, tx, p.AppID, emailTopic, p.ID.String(), mail)
}
