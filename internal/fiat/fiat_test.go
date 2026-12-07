// Runs fiat events against a real Postgres as the app role: a completed deposit is stored once and credited
// once when its USDC reaches the reserve, a returned deposit takes the money back (the rest owed as a
// receivable), the webhook refuses an unknown provider or a bad signature, and five replicas applying the same
// event or credit at once store, audit and post it once. The ledger nets to zero after. A provider's final refusal
// is told apart from an unknown outcome, even when wrapped.

package fiat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// noPayouts is a settler for tests with no payouts.
type noPayouts struct{}

// SettleFiat refuses, since these tests send no payouts.
func (noPayouts) SettleFiat(context.Context, bun.IDB, model.FiatTransfer, bool, string) error {
	return errors.New("unexpected payout")
}

// stubProvider returns a fixed event, or an error when bad is set.
type stubProvider struct {
	ev  Event
	bad bool
}

// Name returns the provider's name.
func (p stubProvider) Name() string { return "testbank" }

// CreatePayout is not used here.
func (p stubProvider) CreatePayout(context.Context, PayoutRequest) (PayoutResult, error) {
	return PayoutResult{}, errors.New("unused")
}

// ParseWebhook returns the stub event or a signature error.
func (p stubProvider) ParseWebhook(*http.Request) (Event, error) {
	if p.bad {
		return Event{}, errors.New("bad signature")
	}
	return p.ev, nil
}

// treasuryBalance returns the app's treasury balance.
func treasuryBalance(t *testing.T, d testdb.DB, appID int) int64 {
	t.Helper()
	acc, err := ledger.EnsureAccount(context.Background(), d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: unitUSDC, AppID: &appID})
	require.NoError(t, err)
	bal, err := ledger.Balance(context.Background(), d.App, acc.ID)
	require.NoError(t, err)
	return bal.BigInt().Int64()
}

// reserveWallet inserts an active Base reserve.
func reserveWallet(t *testing.T, db bun.IDB) model.PlatformWallet {
	t.Helper()
	addr := "0x00000000000000000000000000000000000000b2"
	w := model.PlatformWallet{
		Role: "reserve", ChainID: testdb.ChainBase, Custody: "safe", Label: "reserve", Address: &addr,
		Threshold: ledger.Ptr(int16(2)), DeploySalt: ledger.Ptr("salt-" + uuid.NewString()), Status: "active",
	}
	_, err := db.NewInsert().Model(&w).Returning("*").Exec(context.Background())
	require.NoError(t, err)
	return w
}

// TestDepositCreditAndReturn checks a deposit is stored and credited once, then a return takes it back with the shortfall owed.
func TestDepositCreditAndReturn(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	reserve := reserveWallet(t, d.Admin)
	svc := NewService(d.App.DB, noPayouts{})
	amount := model.NewAmount(1_000)
	ev := Event{
		ID: "e1", Kind: EventDepositCompleted, ProviderRef: "dep-1", AppID: app.AppID, Currency: "USD",
		FiatAmountMinor: 100, AssetID: &assets.USDCBase, USDCAmount: &amount,
	}
	require.NoError(t, svc.Apply(ctx, "testbank", ev))
	require.NoError(t, svc.Apply(ctx, "testbank", ev))
	ft, err := transferByRef(ctx, d.App, "testbank", "dep-1")
	require.NoError(t, err)
	require.Equal(t, statusCompleted, ft.Status)

	for range 2 {
		require.NoError(t, d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return CreditDeposit(ctx, tx, app.AppID, ft.ID, reserve.ID)
		}))
	}
	require.EqualValues(t, 1_000, treasuryBalance(t, d, app.AppID))
	n, err := d.Admin.NewSelect().Table("outbox").Where("app_id = ?", app.AppID).Where("topic = ?", TopicDepositCredited).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	spend(t, d, app.AppID, 600)
	back := Event{ID: "e2", Kind: EventDepositReturned, ProviderRef: "dep-1", AppID: app.AppID}
	require.NoError(t, svc.Apply(ctx, "testbank", back))
	require.NoError(t, svc.Apply(ctx, "testbank", back))
	require.EqualValues(t, 0, treasuryBalance(t, d, app.AppID))
	owed, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountBusinessReceivable, Unit: unitUSDC, AppID: &app.AppID})
	require.NoError(t, err)
	bal, err := ledger.Balance(ctx, d.App, owed.ID)
	require.NoError(t, err)
	require.EqualValues(t, 600, bal.BigInt().Int64())
	testdb.LedgerBalanced(t, d)
}

// spend allocates part of the treasury to a customer, so a later return cannot be fully covered.
func spend(t *testing.T, d testdb.DB, appID int, amount int64) {
	t.Helper()
	ctx := context.Background()
	c := testdb.Customer(t, d.Admin, model.App{AppID: appID})
	treasury, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: unitUSDC, AppID: &appID})
	require.NoError(t, err)
	bal, err := ledger.EnsureAccount(ctx, d.App, ledger.AccountKey{Kind: ledger.AccountCustomerBalance, Unit: unitUSDC, AppID: &appID, CustomerID: &c.ID})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.App, ledger.PostRequest{
		Kind: ledger.KindAllocate, AppID: &appID, CustomerID: &c.ID, IdempotencyKey: "spend:" + c.ID.String(),
		Entries: []ledger.Entry{
			{AccountID: treasury.ID, Direction: ledger.Debit, Amount: model.NewAmount(amount)},
			{AccountID: bal.ID, Direction: ledger.Credit, Amount: model.NewAmount(amount)},
		},
	})
	require.NoError(t, err)
}

// TestWebhookRefusals checks unknown providers and bad signatures are refused before anything is written.
func TestWebhookRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(p Provider, name string) int {
		e := gin.New()
		e.POST("/fiat/:provider", NewService(nil, noPayouts{}, p).Webhook(zap.NewNop()))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/fiat/"+name, nil))
		return w.Code
	}
	require.Equal(t, http.StatusNotFound, run(stubProvider{}, "other"))
	require.Equal(t, http.StatusUnauthorized, run(stubProvider{bad: true}, "testbank"))
}

// replicas runs fn from five goroutines at once, as five replicas of the service would, and returns their errors.
func replicas(fn func() error) []error {
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	return errs
}

// rows counts the rows of a table that match a condition.
func rows(t *testing.T, d testdb.DB, table, where string, args ...any) int {
	t.Helper()
	n, err := d.Admin.NewSelect().Table(table).Where(where, args...).Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// TestReplicasApplyOnce applies one event and one credit from five replicas at once, then races credits against a return.
func TestReplicasApplyOnce(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	reserve := reserveWallet(t, d.Admin)
	svc := NewService(d.App.DB, noPayouts{})
	amount := model.NewAmount(1_000)
	deposit := func(ref string) Event {
		return Event{
			ID: "e-" + ref, Kind: EventDepositCompleted, ProviderRef: ref, AppID: app.AppID, Currency: "USD",
			FiatAmountMinor: 100, AssetID: &assets.USDCBase, USDCAmount: &amount,
		}
	}
	credit := func(id uuid.UUID) func() error {
		return func() error {
			return d.App.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				err := CreditDeposit(ctx, tx, app.AppID, id, reserve.ID)
				if errors.Is(err, ErrNotCompleted) {
					return nil
				}
				return err
			})
		}
	}

	for _, err := range replicas(func() error { return svc.Apply(ctx, "testbank", deposit("rep-1")) }) {
		require.NoError(t, err)
	}
	require.Equal(t, 1, rows(t, d, "fiat_transfer", "provider_ref = 'rep-1'"))
	require.Equal(t, 1, rows(t, d, "audit_event", "action = 'fiat_transfer.completed'"))
	ft, err := transferByRef(ctx, d.App, "testbank", "rep-1")
	require.NoError(t, err)
	for _, err := range replicas(credit(ft.ID)) {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1_000, treasuryBalance(t, d, app.AppID))
	require.Equal(t, 1, rows(t, d, "ledger_transaction", "kind = 'fiat_deposit'"))
	require.Equal(t, 1, rows(t, d, "audit_event", "action = 'deposit.credited'"))
	require.Equal(t, 1, rows(t, d, "outbox", "topic = ?", TopicDepositCredited))

	require.NoError(t, svc.Apply(ctx, "testbank", deposit("rep-2")))
	second, err := transferByRef(ctx, d.App, "testbank", "rep-2")
	require.NoError(t, err)
	back := Event{ID: "e-back", Kind: EventDepositReturned, ProviderRef: "rep-2", AppID: app.AppID}
	errs := replicas(func() error { return svc.Apply(ctx, "testbank", back) })
	errs = append(errs, replicas(credit(second.ID))...)
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1_000, treasuryBalance(t, d, app.AppID))
	credited := rows(t, d, "ledger_transaction", "kind = 'fiat_deposit' and fiat_transfer_id = ?", second.ID)
	takenBack := rows(t, d, "ledger_transaction", "kind = 'fiat_return' and fiat_transfer_id = ?", second.ID)
	require.Equal(t, credited, takenBack)
	testdb.LedgerBalanced(t, d)
}

// TestRejectedIsToldApart checks a final refusal is found through wrapping and an ordinary error is not taken for one.
func TestRejectedIsToldApart(t *testing.T) {
	cause := errors.New("account closed")
	wrapped := fmt.Errorf("calling provider: %w", Rejected("account_closed", cause))
	rejected, ok := AsRejected(wrapped)
	require.True(t, ok)
	require.Equal(t, "account_closed", rejected.Code)
	require.ErrorIs(t, wrapped, cause)
	_, ok = AsRejected(errors.New("timeout"))
	require.False(t, ok)
	_, ok = AsRejected(nil)
	require.False(t, ok)
}
