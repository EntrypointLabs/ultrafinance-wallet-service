// Payout approvals: a business's own rule that a payout of a set size waits until enough of its people approve it.
// The policy is read when a payout is made and the number of approvals it needs is kept on the payout. Each person
// decides once; a repeat changes nothing. A rejection cancels the payout and gives the held amount back.

package payout

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the decisions a person can make on a payout, the audit names of this file and its error and failure codes.
const (
	decisionApproved  = "approved"
	decisionRejected  = "rejected"
	actionPolicySaved = "payout_approval_policy.saved"
	actionApproved    = "payout.approved"
	actionRejected    = "payout.rejected"
	targetPolicy      = "payout_approval_policy"
	failureDeclined   = "rejected"
	CodeOwnRequest    = "own_request"
	maxDecisionReason = 500
)

var errOwnRequest = httperror.New(http.StatusConflict, CodeOwnRequest, "the person who asked for a payout cannot approve it")

var errNotWaiting = httperror.Conflict("payout is not waiting for approval")

// awaitsApproval reports whether a payout still waits for its business's people to approve it.
func awaitsApproval(p model.Payout) bool {
	return p.Status == statusRequested && p.ApprovalsRequired > 0 && p.ApprovedAt == nil
}

// Policy returns the app's payout approval policy, or the policy with approvals off when it never saved one.
func (s *Service) Policy(ctx context.Context, appID int) (model.PayoutApprovalPolicy, error) {
	row, _, err := getPolicy(ctx, s.db, appID)
	return row, err
}

// SavePolicy stores the app's payout approval policy; saving the policy already in place changes nothing.
func (s *Service) SavePolicy(ctx context.Context, who Caller, req policyRequest) (model.PayoutApprovalPolicy, error) {
	if req.ThresholdUSD.IsNegative() {
		return model.PayoutApprovalPolicy{}, httperror.Unprocessable("threshold_usd must not be negative")
	}
	next := model.PayoutApprovalPolicy{
		AppID: who.AppID, ThresholdUSD: *req.ThresholdUSD, ApprovalsRequired: *req.ApprovalsRequired,
		AdminsMayApprove: *req.AdminsMayApprove, UpdatedBy: req.RequestedBy,
	}
	var out model.PayoutApprovalPolicy
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, fmt.Sprintf("payout_approval_policy:%d", who.AppID)); err != nil {
			return err
		}
		cur, found, err := getPolicy(ctx, tx, who.AppID)
		if err != nil {
			return err
		}
		out = cur
		if found && samePolicy(cur, next) {
			return nil
		}
		next.UpdatedAt = store.Now()
		if err := savePolicy(ctx, tx, &next); err != nil {
			return err
		}
		out = next
		event := audit.App(who.AppID, who.actor(), actionPolicySaved, targetPolicy, strconv.Itoa(who.AppID))
		return audit.Record(ctx, tx, event.With(policyView(cur, found), policyView(next, true)))
	})
	return out, err
}

// samePolicy reports whether two policies ask for the same thing.
func samePolicy(a, b model.PayoutApprovalPolicy) bool {
	return a.ThresholdUSD.Equal(b.ThresholdUSD) && a.ApprovalsRequired == b.ApprovalsRequired && a.AdminsMayApprove == b.AdminsMayApprove
}

// approvalsNeeded returns how many approvals a new payout of this amount needs under the app's policy, or 0 for none.
func approvalsNeeded(ctx context.Context, tx bun.IDB, appID, assetID int, amount model.Amount) (int16, error) {
	policy, found, err := getPolicy(ctx, tx, appID)
	if err != nil || !found || policy.ApprovalsRequired == 0 {
		return 0, err
	}
	asset, err := getAsset(ctx, tx, assetID)
	if err != nil {
		return 0, err
	}
	usd := decimal.NewFromBigInt(amount.BigInt(), -int32(asset.Decimals))
	if usd.LessThan(policy.ThresholdUSD) {
		return 0, nil
	}
	return policy.ApprovalsRequired, nil
}

// Approve records one person's approval of a payout that waits for approval and, once enough people approved, lets it go and queues payout.approved; approving again changes nothing.
func (s *Service) Approve(ctx context.Context, appID int, id, by uuid.UUID) (ApprovalView, error) {
	decision := model.PayoutDecision{ConsoleUserID: by, Decision: decisionApproved}
	err := s.decide(ctx, appID, id, decision, func(ctx context.Context, tx bun.Tx, p model.Payout) error {
		approved, err := countApprovals(ctx, tx, p)
		if err != nil || approved < int(p.ApprovalsRequired) {
			return err
		}
		if err := markApproved(ctx, tx, p); err != nil {
			return err
		}
		return announceApproval(ctx, tx, p, TopicApproved, TopicApprovalDecidedEmail, &decision)
	})
	if err != nil {
		return ApprovalView{}, err
	}
	return s.approval(ctx, appID, id)
}

// Reject records one person's rejection of a payout that waits for approval, cancels it, gives the held amount back and queues payout.failed and payout.rejected; rejecting again changes nothing.
func (s *Service) Reject(ctx context.Context, appID int, id, by uuid.UUID, reason string) (ApprovalView, error) {
	if len(reason) > maxDecisionReason {
		return ApprovalView{}, httperror.BadRequest("reason must be at most 500 bytes")
	}
	decision := model.PayoutDecision{ConsoleUserID: by, Decision: decisionRejected}
	if reason != "" {
		decision.Reason = &reason
	}
	err := s.decide(ctx, appID, id, decision, func(ctx context.Context, tx bun.Tx, p model.Payout) error {
		if err := s.fail(ctx, tx, p, failureDeclined, statusCancelled, TopicFailed); err != nil {
			return err
		}
		return announceApproval(ctx, tx, p, TopicRejected, TopicApprovalDecidedEmail, &decision)
	})
	if err != nil {
		return ApprovalView{}, err
	}
	return s.approval(ctx, appID, id)
}

// decide holds the payout, writes one person's decision on it once, audits it and runs then; a repeat of the same decision does nothing.
func (s *Service) decide(ctx context.Context, appID int, id uuid.UUID, decision model.PayoutDecision, then func(ctx context.Context, tx bun.Tx, p model.Payout) error) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		p, _, err := waitPayout(ctx, tx, appID, id, statusRequested)
		if err != nil {
			return err
		}
		if p, err = getPayout(ctx, tx, appID, id); err != nil {
			return err
		}
		earlier, found, err := decisionBy(ctx, tx, p, decision.ConsoleUserID)
		if err != nil {
			return err
		}
		if found && earlier.Decision == decision.Decision {
			return nil
		}
		if found || !awaitsApproval(p) {
			return errNotWaiting
		}
		if decision.Decision == decisionApproved && decision.ConsoleUserID == p.RequestedBy {
			return errOwnRequest
		}
		decision.AppID, decision.PayoutID = appID, id
		if err := insertDecision(ctx, tx, &decision); err != nil {
			return err
		}
		action := actionApproved
		reason := ""
		if decision.Decision == decisionRejected {
			action = actionRejected
		}
		if decision.Reason != nil {
			reason = *decision.Reason
		}
		actor := audit.Actor{Type: audit.ActorConsoleUser, ID: decision.ConsoleUserID.String()}
		if err := audit.Record(ctx, tx, audit.App(appID, actor, action, targetPayout, id.String()).Because(reason)); err != nil {
			return err
		}
		return then(ctx, tx, p)
	})
}

// approval returns one payout with its decisions and signing progress.
func (s *Service) approval(ctx context.Context, appID int, id uuid.UUID) (ApprovalView, error) {
	p, err := getPayout(ctx, s.db, appID, id)
	if err != nil {
		return ApprovalView{}, err
	}
	views, err := s.approvalViews(ctx, appID, []model.Payout{p})
	if err != nil {
		return ApprovalView{}, err
	}
	return views[0], nil
}
