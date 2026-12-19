package harnesstranscript

import "errors"

var (
	ErrInvalidSegment  = errors.New("invalid harness transcript segment")
	ErrIntegrity       = errors.New("harness transcript integrity check failed")
	ErrSegmentTooLarge = errors.New("harness transcript segment exceeds codec limit")
	errStorage         = errors.New("harness transcript object storage unavailable")
)
