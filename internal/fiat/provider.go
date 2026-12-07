// The boundary to a fiat provider, and the event shape every provider's webhook is turned into. A provider
// implementation lives behind this interface; this package never talks to one directly. CreatePayout returns a
// RejectedError only when the provider definitely refused and will never pay; any other error is an unknown outcome.

package fiat

import (
	"context"
	"errors"
	"net/http"

	"github.com/shopspring/decimal"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the kinds of event a provider reports.
const (
	EventDepositCompleted = "deposit.completed"
	EventDepositFailed    = "deposit.failed"
	EventDepositReturned  = "deposit.returned"
	EventPayoutCompleted  = "payout.completed"
	EventPayoutFailed     = "payout.failed"
)

// Provider is one fiat provider: it pays out to bank accounts (idempotent on Reference) and turns its signed webhooks into events.
type Provider interface {
	Name() string
	CreatePayout(ctx context.Context, req PayoutRequest) (PayoutResult, error)
	ParseWebhook(r *http.Request) (Event, error)
}

// PayoutRequest asks the provider to pay a bank account; Reference is our payout id and must make the call idempotent at the provider.
type PayoutRequest struct {
	Reference  string
	AppID      int
	AccountRef string
	AssetID    int
	USDCAmount model.Amount
}

// PayoutResult is the provider's answer to a payout: its own reference and the fiat it will pay.
type PayoutResult struct {
	ProviderRef     string
	Currency        string
	FiatAmountMinor int64
	Rate            *decimal.Decimal
}

// Event is one provider webhook after its signature was checked.
type Event struct {
	ID              string
	Kind            string
	ProviderRef     string
	AppID           int
	Currency        string
	FiatAmountMinor int64
	AssetID         *int
	USDCAmount      *model.Amount
	Rate            *decimal.Decimal
	FailureCode     string
}

// RejectedError is a provider's final refusal of a payout: nothing was sent and nothing will be, so the payout may be failed and its money given back.
type RejectedError struct {
	Code string
	Err  error
}

// Error describes the refusal.
func (e *RejectedError) Error() string {
	if e.Err == nil {
		return "fiat: provider rejected the payout: " + e.Code
	}
	return "fiat: provider rejected the payout: " + e.Code + ": " + e.Err.Error()
}

// Unwrap returns the provider's own error.
func (e *RejectedError) Unwrap() error {
	return e.Err
}

// Rejected returns the error a provider gives when it refused a payout for good, with a short code for the business.
func Rejected(code string, err error) error {
	return &RejectedError{Code: code, Err: err}
}

// AsRejected reports whether err is a provider's final refusal and returns it.
func AsRejected(err error) (*RejectedError, bool) {
	var rejected *RejectedError
	ok := errors.As(err, &rejected)
	return rejected, ok
}
