package persistence

import (
	"errors"
	"fmt"
)

var (
	ErrNotFound          = errors.New("persistence: session log not found")
	ErrAlreadyExists     = errors.New("persistence: session log already exists")
	ErrAlreadyOwned      = errors.New("persistence: write ownership is already held")
	ErrReadOnly          = errors.New("persistence: write operation on read-only handle")
	ErrHandleClosed      = errors.New("persistence: handle is closed")
	ErrFormatUnsupported = errors.New("persistence: unsupported log format version")
	ErrCorruption        = errors.New("persistence: stored log is corrupt")
	ErrEncodingMismatch  = errors.New("persistence: log encoding mismatch")
	ErrIncompleteHistory = errors.New("persistence: stored history range is incomplete or inconsistent with watermark")
)

type FormatUnsupportedError struct {
	ThreadID         string
	Version          int
	SupportedVersion int
	Path             string
}

func (e *FormatUnsupportedError) Error() string {
	if e == nil {
		return ErrFormatUnsupported.Error()
	}
	direction := "older than supported"
	if e.Version > e.SupportedVersion {
		direction = "newer than supported"
	}
	if e.Path != "" {
		return fmt.Sprintf("persistence: thread %q uses log format v%d (%s v%d, raw log: %s)", e.ThreadID, e.Version, direction, e.SupportedVersion, e.Path)
	}
	return fmt.Sprintf("persistence: thread %q uses log format v%d (%s v%d)", e.ThreadID, e.Version, direction, e.SupportedVersion)
}

func (e *FormatUnsupportedError) Unwrap() error {
	return ErrFormatUnsupported
}

type CorruptionError struct {
	ThreadID string
	Path     string
	Reason   string
	Cause    error
}

func (e *CorruptionError) Error() string {
	if e == nil {
		return ErrCorruption.Error()
	}
	base := fmt.Sprintf("persistence: thread %q log corrupt: %s", e.ThreadID, e.Reason)
	if e.Path != "" {
		base = fmt.Sprintf("%s (%s)", base, e.Path)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", base, e.Cause)
	}
	return base
}

func (e *CorruptionError) Unwrap() []error {
	if e.Cause != nil {
		return []error{ErrCorruption, e.Cause}
	}
	return []error{ErrCorruption}
}
