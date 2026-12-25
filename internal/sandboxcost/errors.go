package sandboxcost

import (
	"errors"
	"fmt"
	"time"
)

var (
	errTooManyPages = errors.New("e2b-router billing returned too many pages")
	errMissingAsOf  = errors.New("e2b-router billing response has no as_of")
)

type RouterError struct {
	Status     int
	Reason     string
	RequestID  string
	RetryAfter time.Duration
}

func (e *RouterError) Error() string {
	return fmt.Sprintf("e2b-router billing failed: status %d reason %q request %q", e.Status, e.Reason, e.RequestID)
}
