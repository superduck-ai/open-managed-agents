package sandboxcost

import (
	"errors"
	"fmt"
	"time"
)

var errMixedCurrencies = errors.New("session sandboxes use more than one currency")

var errSessionCostUnavailable = errors.New("session sandbox cost unavailable")

type RateLimitedError struct {
	RetryAfter time.Duration
	Cause      error
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("sandbox cost source rate limited: %v", e.Cause)
}

func (e *RateLimitedError) Unwrap() error {
	return e.Cause
}

func retryAfter(err error) (time.Duration, bool) {
	var limited *RateLimitedError
	if !errors.As(err, &limited) {
		return 0, false
	}
	return limited.RetryAfter, true
}
