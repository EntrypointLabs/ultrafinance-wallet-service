// Runs the referral engine against a real database as uf_app: rewards are recorded once however often replicas run,
// caps cut then cancel, holds end on the database clock, auto mode pays from fee revenue then treasury, a short
// business waits and is told once, a failed transfer pays again, business mode releases, cancels and marks paid, and the
// vendoring service does the same for one business through the internal routes.

package referral_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/movement"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/referral"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// usdc is one USDC in base units.
const usdc = 1_000_000

// env is one test database with a business, its rules, a referrer, a referee linked to them and a HyperCore till.
type env struct {
	t        *testing.T
	d        testdb.DB
	assets   testdb.Assets
	app      model.App
	staff    model.ConsoleUser
	referrer model.Customer
	referee  model.Customer
	code     uuid.UUID
	link     uuid.UUID
	treasury model.LedgerAccount
	alerts   *fakeAlerts
	payer    *referral.Payer
	accruer  *referral.Accruer
}

// rules is the referral settings a test saves, in the vendoring table's column names.
type rules map[string]any

// fakeProvisioner returns the customer's existing HyperCore account.
type fakeProvisioner struct {
	db bun.IDB
}

// EnsureCustomerReady reads the customer's venue account.
func (p fakeProvisioner) EnsureCustomerReady(ctx context.Context, appID int, customerID uuid.UUID) (provisioning.Ready, error) {
	var va model.VenueAccount
	err := p.db.NewSelect().Model(&va).Where("app_id = ?", appID).Where("customer_id = ?", customerID).Scan(ctx)
	return provisioning.Ready{VenueAccount: va}, err
}

// fakeAlerts counts the unfunded alerts staff would get.
type fakeAlerts struct {
	mu       sync.Mutex
	unfunded int
}

// ReferralUnfunded counts one alert.
func (f *fakeAlerts) ReferralUnfunded(context.Context, int, uuid.UUID, error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unfunded++
	return nil
}

// setup builds an env whose treasury holds funded base units and whose rules are r, linking the referee now.
func setup(t *testing.T, funded int64, r rules) *env {
	t.Helper()
	d := testdb.New(t)
	e := &env{t: t, d: d, assets: testdb.Seed(t, d.Admin), alerts: &fakeAlerts{}}
	e.app = testdb.App(t, d.Admin)
	e.staff = testdb.ConsoleUser(t, d.Admin)
	e.referrer, e.referee = testdb.Customer(t, d.Admin, e.app), testdb.Customer(t, d.Admin, e.app)
	if funded > 0 {
		e.treasury = testdb.FundTreasury(t, d, e.app, e.assets.USDCBase, model.NewAmount(funded))
	}
	e.saveRules(1, r)
	e.exec("insert into referral_code (app_id, id, code, customer_id, kind) values (?, ?, ?, ?, 'auto')",
		e.app.AppID, uuid.Must(uuid.NewV7()), "CODE"+strings.ToUpper(uuid.NewString()[:6]), e.referrer.ID)
	require.NoError(t, d.Admin.NewSelect().Table("referral_code").Column("id").Where("app_id = ?", e.app.AppID).Scan(context.Background(), &e.code))
	e.link = e.linkReferee(e.referee, 1, "active")
	e.addTillAndAccounts()
	funder := allocation.NewService(d.App.DB, fakeProvisioner{db: d.App}, nil, allocation.Options{})
	e.payer = referral.NewPayer(d.App.DB, funder, e.alerts, zap.NewNop())
	e.accruer = referral.NewAccruer(d.App.DB, zap.NewNop())
	return e
}

// exec runs one fixture statement as the superuser.
func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	_, err := e.d.Admin.ExecContext(context.Background(), query, args...)
	require.NoError(e.t, err)
}

// saveRules saves one version of the business's referral settings, on with auto payout and no hold unless r says otherwise.
func (e *env) saveRules(version int, r rules) {
	e.t.Helper()
	full := rules{"enabled": true, "payout_mode": "auto", "hold_days": 0, "bonus_recipient": "referrer"}
	for k, v := range r {
		full[k] = v
	}
	cols, marks, args := []string{"app_id", "version", "changed_by"}, []string{"?", "?", "?"}, []any{e.app.AppID, version, e.staff.ID}
	for k, v := range full {
		cols, marks, args = append(cols, k), append(marks, "?"), append(args, v)
	}
	e.exec("insert into referral_settings ("+strings.Join(cols, ", ")+") values ("+strings.Join(marks, ", ")+")", args...)
}

// linkReferee links a customer to the referrer's code under a settings version and returns the link id.
func (e *env) linkReferee(c model.Customer, version int, status string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	reason := any(nil)
	if status == "review" {
		reason = "shared_ip"
	}
	err := e.d.Admin.QueryRowContext(context.Background(), `insert into referral (app_id, referrer_customer_id, referee_customer_id, code_id, settings_version, status, review_reason)
		values (?, ?, ?, ?, ?, ?, ?) returning id`, e.app.AppID, e.referrer.ID, c.ID, e.code, version, status, reason).Scan(&id)
	require.NoError(e.t, err)
	return id
}

// addTillAndAccounts adds an active HyperCore till holding coins and an activated HyperCore account for both customers.
func (e *env) addTillAndAccounts() {
	e.t.Helper()
	ctx := context.Background()
	address := "0x00000000000000000000000000000000000000c1"
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainHyperCore, Custody: "privy", Label: "core till", Address: &address,
		PrivyWalletID: ledger.Ptr("privy-core-till"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err := e.d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(e.t, err)
	holding, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &e.assets.USDCHyperCore, PlatformWalletID: &till.ID})
	require.NoError(e.t, err)
	equity, err := ledger.EnsureAccount(ctx, e.d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(e.t, err)
	_, err = ledger.Post(ctx, e.d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: ledger.Key(ledger.KindEquityContribution, till.ID),
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(1_000 * usdc)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(1_000 * usdc)},
		},
	})
	require.NoError(e.t, err)
	for i, c := range []model.Customer{e.referrer, e.referee} {
		va := model.VenueAccount{AppID: e.app.AppID, CustomerID: c.ID, Venue: "hyperliquid", AccountAddress: "0x" + strings.Repeat(string(rune('a'+i)), 40), ActivatedAt: ledger.Ptr(time.Now())}
		_, err := e.d.Admin.NewInsert().Model(&va).Exec(ctx)
		require.NoError(e.t, err)
	}
}

// customerBalance returns a customer's balance account.
func (e *env) customerBalance(c model.Customer) model.LedgerAccount {
	e.t.Helper()
	acc, err := ledger.EnsureAccount(context.Background(), e.d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: "USDC", AppID: &e.app.AppID, CustomerID: &c.ID})
	require.NoError(e.t, err)
	return acc
}

// feeRevenue returns the business's fee revenue account.
func (e *env) feeRevenue() model.LedgerAccount {
	e.t.Helper()
	acc, err := ledger.EnsureAccount(context.Background(), e.d.App, ledger.AccountKey{Kind: ledger.AccountBusinessFeeRevenue, Unit: "USDC", AppID: &e.app.AppID})
	require.NoError(e.t, err)
	return acc
}

// balance returns an account's balance.
func (e *env) balance(acc model.LedgerAccount) int64 {
	e.t.Helper()
	b, err := ledger.Balance(context.Background(), e.d.App, acc.ID)
	require.NoError(e.t, err)
	return b.BigInt().Int64()
}

// allocate posts an allocation of amount from the treasury to a customer, the way a deposit reaches them.
func (e *env) allocate(c model.Customer, amount int64) {
	e.t.Helper()
	_, err := ledger.Post(context.Background(), e.d.App, ledger.PostRequest{
		Kind: ledger.KindAllocate, AppID: &e.app.AppID, CustomerID: &c.ID, IdempotencyKey: "test-allocate:" + uuid.NewString(),
		Entries: []ledger.Entry{
			{AccountID: e.treasury.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: e.customerBalance(c).ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(e.t, err)
}

// chargeFee posts a business fee of amount taken from a customer's balance and returns its transaction id.
func (e *env) chargeFee(c model.Customer, amount int64) uuid.UUID {
	e.t.Helper()
	id, err := ledger.Post(context.Background(), e.d.App, ledger.PostRequest{
		Kind: ledger.KindBusinessFee, AppID: &e.app.AppID, CustomerID: &c.ID, IdempotencyKey: "test-fee:" + uuid.NewString(),
		Entries: []ledger.Entry{
			{AccountID: e.customerBalance(c).ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: e.feeRevenue().ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(e.t, err)
	return id
}

// accrue runs one accrual round.
func (e *env) accrue() {
	e.t.Helper()
	_, err := e.accruer.RunOnce(context.Background())
	require.NoError(e.t, err)
}

// pay runs one pay round.
func (e *env) pay() {
	e.t.Helper()
	_, err := e.payer.RunOnce(context.Background())
	require.NoError(e.t, err)
}

// rewards returns every reward of the business, oldest first.
func (e *env) rewards() []referral.Reward {
	e.t.Helper()
	var rows []referral.Reward
	require.NoError(e.t, e.d.Admin.NewSelect().Model(&rows).Where("w.app_id = ?", e.app.AppID).Order("w.created_at", "w.id").Scan(context.Background()))
	return rows
}

// topics returns how many webhooks of each topic were queued for the business.
func (e *env) topics() map[string]int {
	e.t.Helper()
	var rows []struct {
		Topic string `bun:"topic"`
	}
	require.NoError(e.t, e.d.Admin.NewSelect().Table("outbox").Column("topic").Where("app_id = ?", e.app.AppID).Scan(context.Background(), &rows))
	out := map[string]int{}
	for _, r := range rows {
		out[r.Topic]++
	}
	return out
}

// dec returns a decimal for a fixture value.
func dec(s string) decimal.Decimal {
	return decimal.RequireFromString(s)
}

// TestBonusesAreRecordedOnce checks the signup, deposit and trade bonuses each land once, for both sides, however
// many replicas accrue at once, and that a deposit under the minimum earns nothing.
func TestBonusesAreRecordedOnce(t *testing.T) {
	e := setup(t, 1_000*usdc, rules{
		"signup_bonus_usd": dec("1"), "deposit_bonus_usd": dec("5"), "deposit_bonus_min_usd": dec("50"),
		"trade_bonus_usd": dec("2.5"), "bonus_recipient": "both",
	})
	e.allocate(e.referee, 10*usdc)
	e.accrue()
	got := e.rewards()
	require.Len(t, got, 2)
	for _, w := range got {
		require.Equal(t, referral.TriggerSignup, w.Trigger)
		require.Equal(t, int64(usdc), w.Amount.BigInt().Int64())
	}

	e.allocate(e.referee, 60*usdc)
	e.chargeFee(e.referee, usdc/10)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			_, err := referral.NewAccruer(e.d.App.DB, zap.NewNop()).RunOnce(context.Background())
			require.NoError(t, err)
		})
	}
	wg.Wait()
	e.accrue()
	byTrigger := map[string]int{}
	for _, w := range e.rewards() {
		byTrigger[w.Trigger]++
		if w.Trigger == referral.TriggerTrade {
			require.Equal(t, int64(2_500_000), w.Amount.BigInt().Int64())
		}
	}
	require.Equal(t, map[string]int{"signup": 2, "deposit": 2, "trade": 2}, byTrigger)
	testdb.LedgerBalanced(t, e.d)
}

// TestFeeShareWindowAndCodeRate checks the referrer gets the code's share of each business fee inside the window,
// none for a fee before the link or after the window, and nothing for a share too small to be one base unit.
func TestFeeShareWindowAndCodeRate(t *testing.T) {
	e := setup(t, 1_000*usdc, rules{"fee_share_pct": dec("20"), "fee_share_days": 30})
	e.allocate(e.referee, 100*usdc)
	e.exec("update referral_code set kind = 'custom', fee_share_pct = 25 where id = ?", e.code)
	fee := e.chargeFee(e.referee, 4*usdc)
	e.chargeFee(e.referee, 3)
	e.accrue()
	e.accrue()
	got := e.rewards()
	require.Len(t, got, 2)
	require.Equal(t, fee.String(), got[0].SourceRef)
	require.Equal(t, int64(usdc), got[0].Amount.BigInt().Int64())
	require.Equal(t, e.referrer.ID, got[0].RecipientCustomerID)
	require.Equal(t, referral.StatusCancelled, got[1].Status)
	require.Equal(t, "below_one_unit", *got[1].CancelReason)

	e.exec("update referral set linked_at = now() - interval '40 days' where id = ?", e.link)
	e.chargeFee(e.referee, 4*usdc)
	e.accrue()
	require.Len(t, e.rewards(), 2)
}

// TestCaps checks the referrer's lifetime cap cuts a reward to what is left, recording the original, and then
// cancels the next one at zero, while the monthly cap counts every reward of the business.
func TestCaps(t *testing.T) {
	e := setup(t, 1_000*usdc, rules{"signup_bonus_usd": dec("3"), "referrer_cap_usd": dec("5"), "app_monthly_cap_usd": dec("100")})
	second, third := testdb.Customer(t, e.d.Admin, e.app), testdb.Customer(t, e.d.Admin, e.app)
	e.linkReferee(second, 1, "active")
	e.linkReferee(third, 1, "active")
	e.accrue()
	var amounts []int64
	var capped, cancelled int
	for _, w := range e.rewards() {
		amounts = append(amounts, w.Amount.BigInt().Int64())
		if w.CappedFrom != nil {
			capped++
		}
		if w.Status == referral.StatusCancelled {
			cancelled++
			require.Equal(t, "cap_reached", *w.CancelReason)
		}
	}
	require.ElementsMatch(t, []int64{3 * usdc, 2 * usdc, 0}, amounts)
	require.Equal(t, 2, capped)
	require.Equal(t, 1, cancelled)

	e.saveRules(2, rules{"signup_bonus_usd": dec("3"), "app_monthly_cap_usd": dec("6")})
	fourth := testdb.Customer(t, e.d.Admin, e.app)
	e.linkReferee(fourth, 2, "active")
	e.accrue()
	last := e.rewards()[3]
	require.Equal(t, int64(usdc), last.Amount.BigInt().Int64())
	require.Equal(t, int64(3*usdc), last.CappedFrom.BigInt().Int64())
}

// TestReviewWaitsAndVoidCancels checks a link in review earns nothing until made active, a program switched off
// records nothing, and voiding a link cancels its unpaid rewards with a webhook.
func TestReviewWaitsAndVoidCancels(t *testing.T) {
	e := setup(t, 0, rules{"signup_bonus_usd": dec("1"), "hold_days": 7})
	other := testdb.Customer(t, e.d.Admin, e.app)
	review := e.linkReferee(other, 1, "review")
	e.accrue()
	require.Len(t, e.rewards(), 1)

	e.exec("update referral set status = 'active', review_reason = null where id = ?", review)
	e.saveRules(2, rules{"signup_bonus_usd": dec("1"), "enabled": false})
	e.accrue()
	require.Len(t, e.rewards(), 1)
	e.saveRules(3, rules{"signup_bonus_usd": dec("1"), "hold_days": 7})
	e.accrue()
	require.Len(t, e.rewards(), 2)

	e.exec("update referral set status = 'void', voided_at = now(), void_reason = 'fraud' where id = ?", review)
	e.accrue()
	e.accrue()
	for _, w := range e.rewards() {
		if w.ReferralID == review {
			require.Equal(t, referral.StatusCancelled, w.Status)
			require.Equal(t, "referral_void", *w.CancelReason)
		} else {
			require.Equal(t, referral.StatusPending, w.Status)
		}
	}
	require.Equal(t, 1, e.topics()[referral.TopicCancelled])
}

// TestAutoPayFromRevenueThenTreasury checks a due reward is paid as a funding: fee revenue first, treasury for the
// rest, the recipient's balance credited, one movement however many replicas race, and paid announced on landing.
func TestAutoPayFromRevenueThenTreasury(t *testing.T) {
	e := setup(t, 100*usdc, rules{"signup_bonus_usd": dec("10")})
	e.allocate(e.referee, 20*usdc)
	e.chargeFee(e.referee, 4*usdc)
	e.accrue()

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			funder := allocation.NewService(e.d.App.DB, fakeProvisioner{db: e.d.App}, nil, allocation.Options{})
			_, err := referral.NewPayer(e.d.App.DB, funder, e.alerts, zap.NewNop()).RunOnce(context.Background())
			require.NoError(t, err)
		})
	}
	wg.Wait()
	w := e.rewards()[0]
	require.Equal(t, referral.StatusPaid, w.Status)
	require.NotNil(t, w.MovementID)
	require.NotNil(t, w.LedgerTransactionID)
	require.Equal(t, int64(0), e.balance(e.feeRevenue()))
	require.Equal(t, int64(100*usdc-20*usdc-6*usdc), e.balance(e.treasury))
	require.Equal(t, int64(10*usdc), e.balance(e.customerBalance(e.referrer)))
	n, err := e.d.Admin.NewSelect().Table("movement").Where("customer_id = ?", e.referrer.ID).Count(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	m := e.movement(*w.MovementID)
	completers := referral.Completers(allocation.Completers())
	e.inTx(func(ctx context.Context, tx bun.Tx) error {
		return completers[movement.KindFundCustomer].Confirmed(ctx, tx, m)
	})
	require.Equal(t, 1, e.topics()[referral.TopicPaid])
	testdb.LedgerBalanced(t, e.d)
}

// TestFailedTransferPaysAgain checks a reward whose transfer failed goes back to payable with its money returned,
// and the next round pays it again under a new attempt.
func TestFailedTransferPaysAgain(t *testing.T) {
	e := setup(t, 100*usdc, rules{"signup_bonus_usd": dec("10")})
	e.accrue()
	e.pay()
	first := e.rewards()[0]
	require.NotNil(t, first.MovementID, "the first round pays the reward")
	m := e.movement(*first.MovementID)
	completers := referral.Completers(allocation.Completers())
	e.inTx(func(ctx context.Context, tx bun.Tx) error {
		return completers[movement.KindFundCustomer].Failed(ctx, tx, m, "refused")
	})
	again := e.rewards()[0]
	require.Equal(t, referral.StatusPayable, again.Status)
	require.Nil(t, again.MovementID)
	require.Equal(t, int64(0), e.balance(e.customerBalance(e.referrer)))
	require.Equal(t, int64(100*usdc), e.balance(e.treasury))

	e.pay()
	paid := e.rewards()[0]
	require.Equal(t, referral.StatusPaid, paid.Status)
	require.NotEqual(t, *first.MovementID, *paid.MovementID)
	require.Equal(t, int64(10*usdc), e.balance(e.customerBalance(e.referrer)))
	testdb.LedgerBalanced(t, e.d)
}

// TestHoldEndsOnTheDatabaseClock checks a reward's hold is worked out from the database's clock, the same clock the
// pay worker compares it with, so a service clock running ahead of the database never keeps a due reward waiting.
func TestHoldEndsOnTheDatabaseClock(t *testing.T) {
	for _, days := range []int{0, 3} {
		e := setup(t, 0, rules{"signup_bonus_usd": dec("1"), "hold_days": days})
		e.accrue()
		var heldSeconds float64
		require.NoError(t, e.d.Admin.NewSelect().Table("referral_reward").
			ColumnExpr("extract(epoch from hold_until - created_at)::float8").
			Where("app_id = ?", e.app.AppID).Scan(context.Background(), &heldSeconds))
		require.Equal(t, (time.Duration(days) * 24 * time.Hour).Seconds(), heldSeconds, "hold_days %d", days)
	}
}

// TestShortBusinessWaitsAndIsToldOnce checks a reward the business cannot cover becomes payable, waits out its
// backoff, tells the business and staff once, and is paid once the treasury is funded.
func TestShortBusinessWaitsAndIsToldOnce(t *testing.T) {
	e := setup(t, 0, rules{"signup_bonus_usd": dec("10")})
	e.accrue()
	e.pay()
	e.pay()
	w := e.rewards()[0]
	require.Equal(t, referral.StatusPayable, w.Status)
	require.Equal(t, 1, e.alerts.unfunded)
	require.Equal(t, 1, e.topics()[referral.TopicUnfunded])

	e.treasury = testdb.FundTreasury(t, e.d, e.app, e.assets.USDCBase, model.NewAmount(50*usdc))
	e.exec("delete from work_backoff")
	e.pay()
	require.Equal(t, referral.StatusPaid, e.rewards()[0].Status)
	require.Equal(t, 1, e.alerts.unfunded)
	testdb.LedgerBalanced(t, e.d)
}

// TestBusinessMode checks the business can cancel a reward in its hold, a released one cannot be cancelled but can
// be marked paid, and repeats change nothing.
func TestBusinessMode(t *testing.T) {
	e := setup(t, 0, rules{"signup_bonus_usd": dec("1"), "payout_mode": "business", "bonus_recipient": "both", "hold_days": 1})
	e.accrue()
	svc := referral.NewService(e.d.App.DB)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorAPIKey, ID: uuid.NewString()}
	got := e.rewards()
	held, released := got[0], got[1]

	w, err := svc.Cancel(ctx, e.app.AppID, held.ID, actor)
	require.NoError(t, err)
	require.Equal(t, referral.StatusCancelled, w.Status)
	_, err = svc.Cancel(ctx, e.app.AppID, held.ID, actor)
	require.NoError(t, err)

	e.exec("update referral_reward set hold_until = now() where id = ?", released.ID)
	e.pay()
	w, err = svc.Get(ctx, e.app.AppID, released.ID)
	require.NoError(t, err)
	require.Equal(t, referral.StatusReleased, w.Status)
	_, err = svc.Cancel(ctx, e.app.AppID, released.ID, actor)
	require.ErrorIs(t, err, referral.ErrNotCancellable)

	w, err = svc.MarkPaid(ctx, e.app.AppID, released.ID, "bank-123", actor)
	require.NoError(t, err)
	require.Equal(t, referral.StatusPaid, w.Status)
	require.Equal(t, "bank-123", *w.PaidRef)
	_, err = svc.MarkPaid(ctx, e.app.AppID, released.ID, "bank-123", actor)
	require.NoError(t, err)
	_, err = svc.MarkPaid(ctx, e.app.AppID, held.ID, "", actor)
	require.ErrorIs(t, err, referral.ErrNotReleased)

	other := testdb.App(t, e.d.Admin)
	_, err = svc.Cancel(ctx, other.AppID, released.ID, actor)
	require.ErrorIs(t, err, store.ErrNotFound)

	topics := e.topics()
	require.Equal(t, 1, topics[referral.TopicDue])
	require.Equal(t, 1, topics[referral.TopicCancelled])
	require.Equal(t, 1, topics[referral.TopicPaid])
	rows, err := svc.List(ctx, e.app.AppID, referral.Filter{Status: referral.StatusPaid}, store.Page{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// TestServiceRoutes checks the vendoring service lists, cancels and marks paid one business's rewards through the
// internal routes, acting as the system, with each write replayed from its retry key and another business's reward unseen.
func TestServiceRoutes(t *testing.T) {
	e := setup(t, 0, rules{"signup_bonus_usd": dec("1"), "payout_mode": "business", "bonus_recipient": "both", "hold_days": 1})
	e.accrue()
	got := e.rewards()
	held, released := got[0], got[1]
	e.exec("update referral_reward set hold_until = now() where id = ?", released.ID)
	e.pay()

	gin.SetMode(gin.TestMode)
	signer, verifier := testdb.ServiceSigner(t, "ultrafinance-vendoring-service")
	engine := gin.New()
	deps := httpapi.Deps{DB: e.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper(), Cfg: config.Config{Vendoring: config.Vendoring{Issuer: "ultrafinance-vendoring-service"}}}
	retries := idempotency.New(e.d.App.DB, time.Minute, []byte("test-key"), httpapi.ServiceIdempotencyCaller, idempotency.WithNamespace("wallet"))
	idempotent := middleware.Idempotency(time.Hour, middleware.WithIdempotencyStore(retries))
	caller := func(c *gin.Context) (movement.Caller, error) {
		s, ok := httpapi.ServiceCallerFrom(c.Request.Context())
		if !ok {
			return movement.Caller{}, auth.ErrUnauthenticated
		}
		return movement.Caller{AppID: s.AppID, Actor: audit.Actor{Type: audit.ActorSystem, ID: s.Service}}, nil
	}
	internal := engine.Group("/internal/v1", auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead))
	referral.Module(referral.NewService(e.d.App.DB), caller, idempotent)(deps, httpapi.Routes{API: engine.Group("/v1"), Admin: engine.Group("/admin/v1"), Internal: internal})
	send := func(method, path, key, body string) *httptest.ResponseRecorder {
		token, err := signer.ServiceTokenWithScopes("wallet", httpapi.ScopeInternalRead, httpapi.ScopeInternalWrite)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	base := "/internal/v1/apps/" + strconv.Itoa(e.app.AppID) + "/referral-rewards"

	w := send(http.MethodGet, base+"?status=pending", "", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var page httpapi.List[referral.Reward]
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	require.Equal(t, held.ID, page.Items[0].ID)

	w = send(http.MethodPost, base+"/"+held.ID.String()+"/cancel", "c-1", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var cancelled referral.Reward
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &cancelled))
	require.Equal(t, referral.StatusCancelled, cancelled.Status)
	var by string
	require.NoError(t, e.d.Admin.NewSelect().Table("referral_reward").Column("cancelled_by").Where("id = ?", held.ID).Scan(context.Background(), &by))
	require.Equal(t, "ultrafinance-vendoring-service", by, "the service is named as who cancelled")
	again := send(http.MethodPost, base+"/"+held.ID.String()+"/cancel", "c-1", "")
	require.JSONEq(t, w.Body.String(), again.Body.String(), "the same retry key replays the answer")

	w = send(http.MethodPost, base+"/"+released.ID.String()+"/paid", "p-1", `{"reference":"bank-9"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var paid referral.Reward
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &paid))
	require.Equal(t, referral.StatusPaid, paid.Status)
	require.Equal(t, "bank-9", *paid.PaidRef)
	w = send(http.MethodPost, base+"/"+held.ID.String()+"/paid", "p-2", "")
	require.Equal(t, http.StatusConflict, w.Code, "a cancelled reward was never released")

	other := testdb.App(t, e.d.Admin)
	w = send(http.MethodPost, "/internal/v1/apps/"+strconv.Itoa(other.AppID)+"/referral-rewards/"+released.ID.String()+"/cancel", "c-2", "")
	require.Equal(t, http.StatusNotFound, w.Code, "another business's reward")
}

// TestRewardRowsGuardThemselves checks the database refuses to reopen a cancelled reward or change what one is for.
func TestRewardRowsGuardThemselves(t *testing.T) {
	e := setup(t, 0, rules{"signup_bonus_usd": dec("1"), "hold_days": 3})
	e.accrue()
	w := e.rewards()[0]
	ctx := context.Background()
	_, err := e.d.App.ExecContext(ctx, "update referral_reward set amount = 5 where id = ?", w.ID)
	require.Error(t, err)
	_, err = referral.NewService(e.d.App.DB).Cancel(ctx, e.app.AppID, w.ID, audit.Actor{Type: audit.ActorSystem, ID: "t"})
	require.NoError(t, err)
	_, err = e.d.App.ExecContext(ctx, "update referral_reward set status = 'pending' where id = ?", w.ID)
	require.Error(t, err)
	_, err = e.d.App.ExecContext(ctx, "delete from referral_reward where id = ?", w.ID)
	require.Error(t, err)
}

// movement reads one movement.
func (e *env) movement(id uuid.UUID) model.Movement {
	e.t.Helper()
	var m model.Movement
	require.NoError(e.t, e.d.App.NewSelect().Model(&m).Where("id = ?", id).Scan(context.Background()))
	return m
}

// inTx runs fn in one transaction as uf_app and fails the test on error.
func (e *env) inTx(fn func(ctx context.Context, tx bun.Tx) error) {
	e.t.Helper()
	require.NoError(e.t, store.InTx(context.Background(), e.d.App.DB, fn))
}
