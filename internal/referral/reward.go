// The rows this package reads and writes, the business's rules in force, and the webhook every reward change sends.
// USD amounts in the rules are turned into USDC base units here, cut toward zero.

package referral

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/outbox"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the states a reward can be in.
const (
	StatusPending   = "pending"
	StatusPayable   = "payable"
	StatusPaid      = "paid"
	StatusReleased  = "released"
	StatusCancelled = "cancelled"
)

// These are the events that earn a reward.
const (
	TriggerSignup   = "signup"
	TriggerDeposit  = "deposit"
	TriggerTrade    = "trade"
	TriggerFeeShare = "fee_share"
)

// These are the sides of a link a reward can go to, and the settings' choice of who gets fixed bonuses.
const (
	RoleReferrer   = "referrer"
	RoleReferee    = "referee"
	recipientBoth  = "both"
	ModeAuto       = "auto"
	ModeBusiness   = "business"
	linkActive     = "active"
	linkVoid       = "void"
	usdcDecimals   = 6
	unitUSDC       = "USDC"
	targetReward   = "referral_reward"
	systemActorID  = "referral-worker"
	reasonBusiness = "business"
	reasonStaff    = "staff"
	reasonVoid     = "referral_void"
	reasonCap      = "cap_reached"
	reasonTooSmall = "below_one_unit"
)

// These are the webhook topics a reward change sends.
const (
	TopicDue       = "referral.reward.due"
	TopicPaid      = "referral.reward.paid"
	TopicCancelled = "referral.reward.cancelled"
	TopicUnfunded  = "referral.reward.unfunded"
)

// These are the audit actions for reward changes.
const (
	ActionPaid       = "referral.reward_paid"
	ActionReleased   = "referral.reward_released"
	ActionCancelled  = "referral.reward_cancelled"
	ActionMarkedPaid = "referral.reward_marked_paid"
)

var ErrNotCancellable = errors.New("referral: only a reward still in its holding period can be cancelled")

var ErrNotReleased = errors.New("referral: only a reward released to the business can be marked paid")

// systemActor is the actor recorded for changes the workers make.
var systemActor = audit.Actor{Type: audit.ActorSystem, ID: systemActorID}

// Reward is one row of referral_reward.
type Reward struct {
	bun.BaseModel `bun:"table:referral_reward,alias:w"`

	AppID               int           `bun:"app_id,pk" json:"-"`
	ID                  uuid.UUID     `bun:"id,pk,default:uuidv7()" json:"id"`
	ReferralID          uuid.UUID     `bun:"referral_id" json:"referral_id"`
	RecipientCustomerID uuid.UUID     `bun:"recipient_customer_id" json:"recipient_customer_id"`
	RecipientRole       string        `bun:"recipient_role" json:"recipient_role"`
	Trigger             string        `bun:"trigger" json:"trigger"`
	SourceRef           string        `bun:"source_ref" json:"source_ref"`
	Amount              model.Amount  `bun:"amount,type:numeric" json:"amount"`
	CappedFrom          *model.Amount `bun:"capped_from,type:numeric" json:"capped_from,omitempty"`
	SettingsVersion     int           `bun:"settings_version" json:"settings_version"`
	Status              string        `bun:"status" json:"status"`
	HoldUntil           time.Time     `bun:"hold_until" json:"hold_until"`
	PayAttempt          int           `bun:"pay_attempt" json:"-"`
	MovementID          *uuid.UUID    `bun:"movement_id" json:"movement_id,omitempty"`
	LedgerTransactionID *uuid.UUID    `bun:"ledger_transaction_id" json:"ledger_transaction_id,omitempty"`
	PaidAt              *time.Time    `bun:"paid_at" json:"paid_at,omitempty"`
	PaidRef             *string       `bun:"paid_ref" json:"paid_ref,omitempty"`
	ReleasedAt          *time.Time    `bun:"released_at" json:"released_at,omitempty"`
	CancelledAt         *time.Time    `bun:"cancelled_at" json:"cancelled_at,omitempty"`
	CancelReason        *string       `bun:"cancel_reason" json:"cancel_reason,omitempty"`
	CancelledBy         *string       `bun:"cancelled_by" json:"-"`
	CreatedAt           time.Time     `bun:"created_at,nullzero,default:now()" json:"created_at"`
	UpdatedAt           time.Time     `bun:"updated_at,nullzero,default:now()" json:"updated_at"`
}

// Settings is one version of a business's referral rules, as the vendoring service saved it.
type Settings struct {
	bun.BaseModel `bun:"table:referral_settings,alias:s"`

	AppID              int              `bun:"app_id,pk"`
	Version            int              `bun:"version,pk"`
	EffectiveAt        time.Time        `bun:"effective_at"`
	Enabled            bool             `bun:"enabled"`
	PayoutMode         string           `bun:"payout_mode"`
	HoldDays           int              `bun:"hold_days"`
	FeeSharePct        *decimal.Decimal `bun:"fee_share_pct"`
	FeeShareDays       *int             `bun:"fee_share_days"`
	SignupBonusUSD     *decimal.Decimal `bun:"signup_bonus_usd"`
	DepositBonusUSD    *decimal.Decimal `bun:"deposit_bonus_usd"`
	DepositBonusMinUSD *decimal.Decimal `bun:"deposit_bonus_min_usd"`
	TradeBonusUSD      *decimal.Decimal `bun:"trade_bonus_usd"`
	BonusRecipient     string           `bun:"bonus_recipient"`
	ReferrerCapUSD     *decimal.Decimal `bun:"referrer_cap_usd"`
	AppMonthlyCapUSD   *decimal.Decimal `bun:"app_monthly_cap_usd"`
}

// code is the rates a referral code sets in place of the settings; nil means the setting applies.
type code struct {
	bun.BaseModel `bun:"table:referral_code,alias:c"`

	AppID           int              `bun:"app_id,pk"`
	ID              uuid.UUID        `bun:"id,pk"`
	FeeSharePct     *decimal.Decimal `bun:"fee_share_pct"`
	SignupBonusUSD  *decimal.Decimal `bun:"signup_bonus_usd"`
	DepositBonusUSD *decimal.Decimal `bun:"deposit_bonus_usd"`
	TradeBonusUSD   *decimal.Decimal `bun:"trade_bonus_usd"`
}

// Link is one row of referral: who referred whom, under which settings version.
type Link struct {
	bun.BaseModel `bun:"table:referral,alias:r"`

	AppID              int       `bun:"app_id,pk"`
	ID                 uuid.UUID `bun:"id,pk"`
	ReferrerCustomerID uuid.UUID `bun:"referrer_customer_id"`
	RefereeCustomerID  uuid.UUID `bun:"referee_customer_id"`
	CodeID             uuid.UUID `bun:"code_id"`
	SettingsVersion    int       `bun:"settings_version"`
	Status             string    `bun:"status"`
	LinkedAt           time.Time `bun:"linked_at"`
}

// terms is what one link earns: its settings version with the code's rates laid over it.
type terms struct {
	settings Settings
	code     code
}

// Webhook is the payload of every referral reward webhook.
type Webhook struct {
	RewardID            uuid.UUID    `json:"reward_id"`
	ReferralID          uuid.UUID    `json:"referral_id"`
	RecipientCustomerID uuid.UUID    `json:"recipient_customer_id"`
	RecipientRole       string       `json:"recipient_role"`
	Trigger             string       `json:"trigger"`
	Amount              model.Amount `json:"amount"`
	Status              string       `json:"status"`
	MovementID          *uuid.UUID   `json:"movement_id,omitempty"`
	CancelReason        *string      `json:"cancel_reason,omitempty"`
}

// webhookOf builds the webhook payload of a reward.
func webhookOf(w Reward) Webhook {
	return Webhook{
		RewardID: w.ID, ReferralID: w.ReferralID, RecipientCustomerID: w.RecipientCustomerID, RecipientRole: w.RecipientRole,
		Trigger: w.Trigger, Amount: w.Amount, Status: w.Status, MovementID: w.MovementID, CancelReason: w.CancelReason,
	}
}

// announce writes a reward's webhook, once per reward and topic, and an audit event when action is set.
func announce(ctx context.Context, tx bun.IDB, w Reward, topic, action string, actor audit.Actor, before *Reward) error {
	if err := outbox.Enqueue(ctx, tx, w.AppID, topic, w.ID.String(), webhookOf(w)); err != nil {
		return err
	}
	if action == "" {
		return nil
	}
	var old any
	if before != nil {
		old = webhookOf(*before)
	}
	return audit.Record(ctx, tx, audit.App(w.AppID, actor, action, targetReward, w.ID.String()).With(old, webhookOf(w)))
}

// baseUnits turns a USD amount into whole USDC base units, cutting toward zero; nil stays zero.
func baseUnits(usd *decimal.Decimal) model.Amount {
	if usd == nil {
		return model.NewAmount(0)
	}
	return model.MustAmount(usd.Shift(usdcDecimals).Truncate(0).String())
}

// pick returns the code's rate when it set one, else the setting's.
func pick(fromCode, fromSettings *decimal.Decimal) *decimal.Decimal {
	if fromCode != nil {
		return fromCode
	}
	return fromSettings
}

// bonus returns what a fixed bonus trigger pays under these terms, in base units; zero means switched off.
func (t terms) bonus(trigger string) model.Amount {
	switch trigger {
	case TriggerSignup:
		return baseUnits(pick(t.code.SignupBonusUSD, t.settings.SignupBonusUSD))
	case TriggerDeposit:
		return baseUnits(pick(t.code.DepositBonusUSD, t.settings.DepositBonusUSD))
	case TriggerTrade:
		return baseUnits(pick(t.code.TradeBonusUSD, t.settings.TradeBonusUSD))
	}
	return model.NewAmount(0)
}

// share returns the referrer's cut of a business fee under these terms, cut toward zero.
func (t terms) share(fee model.Amount) model.Amount {
	pct := pick(t.code.FeeSharePct, t.settings.FeeSharePct)
	if pct == nil {
		return model.NewAmount(0)
	}
	cut := decimal.NewFromBigInt(fee.BigInt(), 0).Mul(*pct).Div(decimal.NewFromInt(100)).Truncate(0)
	return model.MustAmount(cut.String())
}

// recipients returns who a fixed bonus goes to: the referrer, the referee or both.
func (t terms) recipients(l Link) []recipient {
	referrer, referee := recipient{l.ReferrerCustomerID, RoleReferrer}, recipient{l.RefereeCustomerID, RoleReferee}
	switch t.settings.BonusRecipient {
	case RoleReferee:
		return []recipient{referee}
	case recipientBoth:
		return []recipient{referrer, referee}
	}
	return []recipient{referrer}
}

// recipient is one customer a reward goes to, and which side of the link they are.
type recipient struct {
	customerID uuid.UUID
	role       string
}

// inForce returns the business's referral settings in force now; found is false when none was ever saved.
func inForce(ctx context.Context, db bun.IDB, appID int) (Settings, bool, error) {
	var s Settings
	err := db.NewSelect().Model(&s).Where("app_id = ?", appID).Where("effective_at <= now()").
		Order("version DESC").Limit(1).Scan(ctx)
	if errors.Is(store.Wrap(err), store.ErrNotFound) {
		return Settings{}, false, nil
	}
	if err != nil {
		return Settings{}, false, fmt.Errorf("referral: read settings: %w", err)
	}
	return s, true, nil
}

// termsOf returns what a link earns: the settings version it was made under and its code's rates.
func termsOf(ctx context.Context, db bun.IDB, l Link) (terms, error) {
	var t terms
	err := db.NewSelect().Model(&t.settings).Where("app_id = ?", l.AppID).Where("version = ?", l.SettingsVersion).Scan(ctx)
	if err != nil {
		return terms{}, fmt.Errorf("referral: read settings version %d: %w", l.SettingsVersion, err)
	}
	if err := db.NewSelect().Model(&t.code).Where("app_id = ?", l.AppID).Where("id = ?", l.CodeID).Scan(ctx); err != nil {
		return terms{}, fmt.Errorf("referral: read code: %w", err)
	}
	return t, nil
}

// SampleEvents returns a realistic payload for each reward webhook, built the way the real ones are, for console test sends.
func SampleEvents() map[string]any {
	due := Reward{
		ID: uuid.New(), ReferralID: uuid.New(), RecipientCustomerID: uuid.New(), RecipientRole: RoleReferrer,
		Trigger: TriggerDeposit, Amount: model.MustAmount("5000000"), Status: StatusPayable,
	}
	paid, cancelled, unfunded := due, due, due
	movementID, reason := uuid.New(), reasonBusiness
	paid.Status, paid.MovementID = StatusPaid, &movementID
	cancelled.Status, cancelled.CancelReason = StatusCancelled, &reason
	return map[string]any{
		TopicDue:       webhookOf(due),
		TopicPaid:      webhookOf(paid),
		TopicCancelled: webhookOf(cancelled),
		TopicUnfunded:  webhookOf(unfunded),
	}
}
