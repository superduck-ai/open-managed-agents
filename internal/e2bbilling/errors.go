package e2bbilling

import (
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

const (
	ReasonRateLimited        = "rate_limited"
	ReasonBillingUnavailable = "billing_unavailable"
)

var ErrInvalidResponse = errors.New("invalid e2b-router billing response")

type APIError struct {
	Status     int
	Reason     string
	Retryable  bool
	RetryAfter time.Duration
	RequestID  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("e2b-router billing request failed: status %d reason %q", e.Status, e.Reason)
}

func newAPIError(apiErr *APIError) error {
	if apiErr.Reason != ReasonRateLimited {
		return apiErr
	}
	return &sandboxcost.RateLimitedError{RetryAfter: apiErr.RetryAfter, Cause: apiErr}
}

func invalidResponse(cause error) error {
	return fmt.Errorf("%w: %w", ErrInvalidResponse, cause)
}
