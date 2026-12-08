// Package alert is the staff alerter. Each alert becomes one error-level log line and, when a staff address is set, one
// email built from the EmailName spec this package adds to the kit's catalogue. The email key comes from the alert so a
// repeat inside Resend's 24-hour window is not sent twice; send failures are logged, never returned.
package alert

import (
	"context"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/email"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/chainreader"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/float"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/intentcheck"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reserve"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/settlement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

// EmailName is the name of the staff alert email in the kit's email catalogue.
const EmailName = "wallet_staff_alert"

// Spec is the wording of the staff alert email, for adding to the mailer's Config.Specs under EmailName.
var Spec = email.Spec{
	Required:  []string{"Code", "Summary"},
	Subject:   "Wallet alert: {{.Code}}",
	Preheader: "{{.Summary}}",
	Heading:   "Wallet alert",
	Body:      []string{"{{.Summary}}"},
	Facts:     []email.Fact{{Label: "Alert", Value: "{{.Code}}", Bad: true}},
	Reason:    "You are receiving this because this address is set as the wallet service's staff alert address.",
}

// Mailer sends one named email; the kit's *email.Mailer is one.
type Mailer interface {
	Send(ctx context.Context, to, idempotencyKey, name string, data map[string]any, attachments ...email.Attachment) (string, error)
}

// Staff logs every alert and emails it to the staff address when one is set.
type Staff struct {
	log    *zap.Logger
	mailer Mailer
	to     string
	now    func() time.Time
}

// NewStaff returns an alerter that logs through log and, when mailer and to are both set, emails to.
func NewStaff(log *zap.Logger, mailer Mailer, to string) *Staff {
	return &Staff{log: log, mailer: mailer, to: to, now: time.Now}
}

// Alert reports a till float problem, emailing it at most once a day per till, asset and code.
func (s *Staff) Alert(ctx context.Context, a float.Alert) error {
	summary := fmt.Sprintf("Till %s needs %s of asset %d but only %s is available.", a.TillWalletID, a.Needed, a.AssetID, a.Available)
	s.log.Error("staff alert: till float", zap.String("code", a.Code), zap.String("till", a.TillWalletID.String()),
		zap.Int("asset", a.AssetID), zap.Stringer("needed", a.Needed), zap.Stringer("available", a.Available))
	key := fmt.Sprintf("float:%s:%s:%d:%s", a.Code, a.TillWalletID, a.AssetID, s.now().UTC().Format(time.DateOnly))
	s.email(ctx, key, a.Code, summary)
	return nil
}

// Mismatch reports a reconciliation mismatch, emailing it once per result.
func (s *Staff) Mismatch(ctx context.Context, a reconcile.Alert) error {
	summary := fmt.Sprintf("Account %s holds %s on the ledger but %s on chain; paused: %t.", a.Holding.AccountID, a.Ledger, a.Onchain, a.Paused)
	s.log.Error("staff alert: reconciliation mismatch", zap.String("run", a.RunID.String()), zap.String("result", a.ResultID.String()),
		zap.String("account", a.Holding.AccountID.String()), zap.Stringer("ledger", a.Ledger), zap.Stringer("onchain", a.Onchain), zap.Bool("paused", a.Paused))
	s.email(ctx, "reconcile:"+a.ResultID.String(), "reconciliation_mismatch", summary)
	return nil
}

// FeeShortfall reports a business fee that could not be charged in full, emailing it once per charge.
func (s *Staff) FeeShortfall(ctx context.Context, f fees.Shortfall) error {
	unpaid := f.Wanted.Sub(f.Charged)
	summary := fmt.Sprintf("App %d owes a %s of %s USDC base units but only %s could be charged; %s is unpaid (charge %s).",
		f.AppID, f.Kind, f.Wanted, f.Charged, unpaid, f.Key)
	s.log.Error("staff alert: fee shortfall", zap.Int("app", f.AppID), zap.String("kind", f.Kind), zap.String("key", f.Key),
		zap.Stringer("wanted", f.Wanted), zap.Stringer("charged", f.Charged))
	s.email(ctx, "fee_shortfall:"+f.Key, "fee_shortfall", summary)
	return nil
}

// StuckLeg reports a movement leg left waiting on Circle, emailing it at most once a day per leg and code.
func (s *Staff) StuckLeg(ctx context.Context, l transit.StuckLeg) error {
	summary := fmt.Sprintf("Leg %s of movement %s has waited since %s: %s %s.", l.LegID, l.MovementID, l.Since.UTC().Format(time.RFC3339), l.Code, l.Detail)
	s.log.Error("staff alert: stuck leg", zap.String("code", l.Code), zap.String("movement", l.MovementID.String()),
		zap.String("leg", l.LegID.String()), zap.String("detail", l.Detail), zap.Time("since", l.Since))
	key := fmt.Sprintf("transit:%s:%s:%s", l.Code, l.LegID, s.now().UTC().Format(time.DateOnly))
	s.email(ctx, key, l.Code, summary)
	return nil
}

// ReserveProposal reports a reserve transaction that needs a person, emailing it at most once a day per proposal and code.
func (s *Staff) ReserveProposal(ctx context.Context, a reserve.Alert) error {
	summary := fmt.Sprintf("Reserve %s transaction %s (%s) on reserve %s: %s.", a.Purpose, a.ProposalID, a.Code, a.ReserveID, a.Detail)
	s.log.Error("staff alert: reserve proposal", zap.String("code", a.Code), zap.String("proposal", a.ProposalID.String()),
		zap.String("reserve", a.ReserveID.String()), zap.String("purpose", a.Purpose), zap.String("detail", a.Detail))
	key := fmt.Sprintf("reserve:%s:%s:%s", a.Code, a.ProposalID, s.now().UTC().Format(time.DateOnly))
	s.email(ctx, key, a.Code, summary)
	return nil
}

// LedgerRefused reports a movement closed because the ledger refused its post, emailing it once per movement.
func (s *Staff) LedgerRefused(ctx context.Context, r movement.Refusal) error {
	summary := fmt.Sprintf("Movement %s (%s) was closed as ledger_refused while recording it as %s: %s. Settle it by hand.", r.MovementID, r.Kind, r.Phase, r.Cause)
	s.log.Error("staff alert: ledger refused movement", zap.String("movement", r.MovementID.String()), zap.String("kind", r.Kind),
		zap.String("phase", r.Phase), zap.String("cause", r.Cause))
	s.email(ctx, "movement:ledger_refused:"+r.MovementID.String(), "ledger_refused", summary)
	return nil
}

// SettlementStalled reports a settlement stream the ledger stopped, emailing it once per account, stream and event.
func (s *Staff) SettlementStalled(ctx context.Context, st settlement.Stall) error {
	summary := fmt.Sprintf("Settlement of venue account %s (app %d, customer %s) stopped on its %s stream at event %s: %s. Later results wait until it posts.",
		st.VenueAccountID, st.AppID, st.CustomerID, st.Stream, st.Ref, st.Cause)
	s.log.Error("staff alert: settlement stalled", zap.Int("app", st.AppID), zap.String("venue_account", st.VenueAccountID.String()),
		zap.String("stream", st.Stream), zap.String("ref", st.Ref), zap.String("cause", st.Cause))
	s.email(ctx, fmt.Sprintf("settlement:%s:%s:%s", st.VenueAccountID, st.Stream, st.Ref), "settlement_stalled", summary)
	return nil
}

// Intent reports an outside call nobody can settle on their own, emailing it at most once a day per intent and code.
func (s *Staff) Intent(ctx context.Context, a intentcheck.Alert) error {
	summary := fmt.Sprintf("Intent %s (%s %s for %s, platform: %t) has been open since %s: %s.",
		a.CallID, a.Provider, a.Op, a.Target, a.Platform, a.Since.UTC().Format(time.RFC3339), a.Detail)
	s.log.Error("staff alert: intent", zap.String("code", a.Code), zap.String("intent", a.CallID.String()), zap.String("provider", a.Provider),
		zap.String("operation", a.Op), zap.String("target", a.Target), zap.Time("since", a.Since))
	key := fmt.Sprintf("intent:%s:%s:%s", a.Code, a.CallID, s.now().UTC().Format(time.DateOnly))
	s.email(ctx, key, a.Code, summary)
	return nil
}

// FeeHoldStuck reports a fee hold the releaser could not give back, emailing it at most once a day per hold.
func (s *Staff) FeeHoldStuck(ctx context.Context, appID int, refID uuid.UUID, err error) error {
	summary := fmt.Sprintf("The fee hold of app %d for %s could not be released: %v.", appID, refID, err)
	s.log.Error("staff alert: fee hold stuck", zap.Int("app", appID), zap.String("ref", refID.String()), zap.Error(err))
	s.email(ctx, "fee_hold:"+refID.String()+":"+s.now().UTC().Format(time.DateOnly), "fee_hold_stuck", summary)
	return nil
}

// ReferralUnfunded reports a referral reward the business's fee revenue and treasury cannot cover, emailing it once per reward.
func (s *Staff) ReferralUnfunded(ctx context.Context, appID int, rewardID uuid.UUID, err error) error {
	summary := fmt.Sprintf("Referral reward %s of app %d cannot be paid: the business's fee revenue and treasury are short (%v). It waits and is retried.", rewardID, appID, err)
	s.log.Error("staff alert: referral reward unfunded", zap.Int("app", appID), zap.String("reward", rewardID.String()), zap.Error(err))
	s.email(ctx, "referral_unfunded:"+rewardID.String(), "referral_unfunded", summary)
	return nil
}

// TransferNeedsReview reports an on-chain transfer the reader could not settle on its own, emailing it once per transfer and reason.
func (s *Staff) TransferNeedsReview(ctx context.Context, r chainreader.Review) error {
	summary := fmt.Sprintf("Transfer %s on %s (tx %s) needs a person: %s: %s.", r.TransferID, r.ChainID, r.TxHash, r.Code, r.Detail)
	s.log.Error("staff alert: transfer needs review", zap.String("code", r.Code), zap.String("transfer", r.TransferID.String()),
		zap.String("chain", r.ChainID), zap.String("tx", r.TxHash), zap.String("detail", r.Detail))
	s.email(ctx, "transfer:"+r.Code+":"+r.TransferID.String(), r.Code, summary)
	return nil
}

// BuilderApprovalFailing reports a customer account whose approval of our builder keeps failing, emailing it once a day per account.
func (s *Staff) BuilderApprovalFailing(ctx context.Context, appID int, venueAccountID uuid.UUID, failures int, err error) error {
	summary := fmt.Sprintf("Venue account %s (app %d) could not approve our builder after %d tries: %v. Its orders carry no trading fee until it does.",
		venueAccountID, appID, failures, err)
	s.log.Error("staff alert: builder approval failing", zap.Int("app", appID), zap.String("venue_account", venueAccountID.String()),
		zap.Int("failures", failures), zap.Error(err))
	s.email(ctx, "builder_approval:"+venueAccountID.String()+":"+s.now().UTC().Format(time.DateOnly), "builder_approval_failing", summary)
	return nil
}

// WorkerFailing reports a background worker whose rounds keep failing, emailing it at most once an hour per worker.
func (s *Staff) WorkerFailing(ctx context.Context, name string, failures int, err error) {
	summary := fmt.Sprintf("Worker %q has failed %d rounds in a row and is backing off: %v.", name, failures, err)
	s.log.Error("staff alert: worker failing", zap.String("worker", name), zap.Int("failures", failures), zap.Error(err))
	s.email(ctx, "worker:"+name+":"+s.now().UTC().Format("2006-01-02T15"), "worker_failing", summary)
}

// email sends the alert to the staff address when one is set, logging a failure instead of returning it.
func (s *Staff) email(ctx context.Context, key, code, summary string) {
	if s.mailer == nil || s.to == "" {
		return
	}
	data := map[string]any{"Code": code, "Summary": summary}
	if _, err := s.mailer.Send(ctx, s.to, key, EmailName, data); err != nil {
		s.log.Error("staff alert email not sent", zap.String("key", key), zap.Error(err))
	}
}
