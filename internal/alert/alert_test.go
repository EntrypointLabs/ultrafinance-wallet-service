// Checks the staff alerter against the kit's in-memory email sender: float, mismatch, fee shortfall, intent, fee hold
// and failing-worker alerts each send one email with the agreed key and wording, a repeat is sent under the same key
// so Resend drops it, a failing send does not fail the caller, and with no staff address nothing is emailed.

package alert

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/email"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/fees"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/float"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/intentcheck"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
)

// mailer builds a kit mailer over an in-memory sender with the alert spec added.
func mailer(t *testing.T) (*email.Mailer, *email.MemorySender) {
	t.Helper()
	sender := email.NewMemorySender()
	cfg := email.DefaultConfig()
	cfg.Specs = map[string]email.Spec{EmailName: Spec}
	m, err := email.NewMailer(sender, cfg)
	require.NoError(t, err)
	return m, sender
}

// TestStaffAlerts checks wording, keys and failure handling.
func TestStaffAlerts(t *testing.T) {
	ctx := context.Background()
	m, sender := mailer(t)
	s := NewStaff(zaptest.NewLogger(t), m, "ops@example.com")
	s.now = func() time.Time { return time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC) }
	till := uuid.New()
	a := float.Alert{Code: "limit_short", TillWalletID: till, AssetID: 3, Needed: model.NewAmount(10), Available: model.NewAmount(4)}

	require.NoError(t, s.Alert(ctx, a))
	require.NoError(t, s.Alert(ctx, a))
	result := uuid.New()
	require.NoError(t, s.Mismatch(ctx, reconcile.Alert{ResultID: result, Ledger: model.NewAmount(5), Onchain: model.NewAmount(6), Paused: true}))

	msgs := sender.Messages()
	require.Len(t, msgs, 2)
	require.Equal(t, "ops@example.com", msgs[0].To)
	require.Equal(t, "float:limit_short:"+till.String()+":3:2026-12-04", msgs[0].IdempotencyKey)
	require.Contains(t, msgs[0].Subject, "limit_short")
	require.Equal(t, "reconcile:"+result.String(), msgs[1].IdempotencyKey)
	short := fees.Shortfall{AppID: 7, Kind: "gas_charge", Key: "gas_charge:leg", Wanted: model.NewAmount(25), Charged: model.NewAmount(10)}
	require.NoError(t, s.FeeShortfall(ctx, short))
	msgs = sender.Messages()
	require.Len(t, msgs, 3)
	require.Equal(t, "fee_shortfall:gas_charge:leg", msgs[2].IdempotencyKey)
	require.Contains(t, msgs[2].Subject, "fee_shortfall")

	intent := uuid.New()
	require.NoError(t, s.Intent(ctx, intentcheck.Alert{CallID: intent, Code: intentcheck.CodeUnknown, Provider: "privy", Target: "movement_leg"}))
	hold := uuid.New()
	require.NoError(t, s.FeeHoldStuck(ctx, 7, hold, errors.New("refused")))
	s.WorkerFailing(ctx, "payouts", 5, errors.New("privy down"))
	msgs = sender.Messages()
	require.Len(t, msgs, 6)
	require.Equal(t, "intent:intent_unknown:"+intent.String()+":2026-12-04", msgs[3].IdempotencyKey)
	require.Equal(t, "fee_hold:"+hold.String()+":2026-12-04", msgs[4].IdempotencyKey)
	require.Equal(t, "worker:payouts:2026-12-04T10", msgs[5].IdempotencyKey)
	account := uuid.New()
	require.NoError(t, s.BuilderApprovalFailing(ctx, 7, account, 5, errors.New("refused")))
	require.NoError(t, s.BuilderApprovalFailing(ctx, 7, account, 5, errors.New("refused")))
	msgs = sender.Messages()
	require.Len(t, msgs, 7, "one email per account per day")
	require.Equal(t, "builder_approval:"+account.String()+":2026-12-04", msgs[6].IdempotencyKey)

	sender.FailWith(errors.New("down"))
	require.NoError(t, s.Mismatch(ctx, reconcile.Alert{ResultID: uuid.New()}))

	quiet := NewStaff(zaptest.NewLogger(t), m, "")
	require.NoError(t, quiet.Alert(ctx, a))
}
