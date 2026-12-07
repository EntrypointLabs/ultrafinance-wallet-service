// Errors returned by the Privy client. A non-2xx answer becomes an APIError that
// keeps the status, Privy's code and message, and unwraps to one of the
// sentinel errors below so callers can use errors.Is.

package privy

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var (
	ErrInvalidConfig         = errors.New("privy: invalid config")
	ErrMissingIdempotencyKey = errors.New("privy: idempotency key is required")
	ErrInvalidExternalID     = errors.New("privy: external id must be 1-128 letters, digits, '_' or '-'")
	ErrInvalidAuthKey        = errors.New("privy: invalid authorization key")
	ErrBadRequest            = errors.New("privy: bad request")
	ErrUnauthorized          = errors.New("privy: unauthorized")
	ErrNotFound              = errors.New("privy: not found")
	ErrPolicyViolation       = errors.New("privy: policy violation")
	ErrIdempotencyKeyReused  = errors.New("privy: idempotency key reused for a different request")
	ErrRateLimited           = errors.New("privy: rate limited")
	ErrServer                = errors.New("privy: server error")
)

// APIError is a failed answer from Privy with its status code, code and message.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Body       string
}

// Error returns a short description of the failed answer.
func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Body
	}
	if e.Code != "" {
		return fmt.Sprintf("privy: status %d %s: %s", e.StatusCode, e.Code, msg)
	}
	return fmt.Sprintf("privy: status %d: %s", e.StatusCode, msg)
}

// Unwrap returns the sentinel error that matches the failed answer.
func (e *APIError) Unwrap() error {
	lower := strings.ToLower(e.Code + " " + e.Message)
	switch {
	case strings.Contains(lower, "policy_violation") || strings.Contains(lower, "policy violation"):
		return ErrPolicyViolation
	case e.StatusCode == http.StatusBadRequest && strings.Contains(lower, "idempotency"):
		return ErrIdempotencyKeyReused
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case e.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case e.StatusCode == http.StatusTooManyRequests:
		return ErrRateLimited
	case e.StatusCode >= 500:
		return ErrServer
	default:
		return ErrBadRequest
	}
}

// Retryable reports whether sending the same request again may succeed.
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500 || errors.Is(e, ErrPolicyViolation)
}

// NeedsNewKey reports whether Privy will keep replaying this failure for the same idempotency key.
func (e *APIError) NeedsNewKey() bool {
	return e.StatusCode >= 500
}
