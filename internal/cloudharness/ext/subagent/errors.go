package subagent

import (
	"errors"
	"fmt"
)

type ErrorCode string

const (
	ErrCodeNoProvider              ErrorCode = "NO_PROVIDER"
	ErrCodeDuplicateProvider       ErrorCode = "DUPLICATE_PROVIDER"
	ErrCodeUnsupportedCapability   ErrorCode = "UNSUPPORTED_CAPABILITY"
	ErrCodeDepthExceeded           ErrorCode = "DEPTH_EXCEEDED"
	ErrCodeInvalidDepth            ErrorCode = "INVALID_DEPTH"
	ErrCodePresetSelectionDisabled ErrorCode = "PRESET_SELECTION_DISABLED"
	ErrCodePresetNotAllowed        ErrorCode = "PRESET_NOT_ALLOWED"
	ErrCodeInlineDisabled          ErrorCode = "INLINE_DISABLED"
	ErrCodeInvalidArguments        ErrorCode = "INVALID_ARGUMENTS"
	ErrCodeInvalidAgentName        ErrorCode = "INVALID_AGENT_NAME"
	ErrCodeUnknownAgent            ErrorCode = "UNKNOWN_AGENT"
	ErrCodeAgentUnavailable        ErrorCode = "AGENT_UNAVAILABLE"
	ErrCodeCapacityReached         ErrorCode = "CAPACITY_REACHED"
	ErrCodeDisabledForThread       ErrorCode = "DISABLED_FOR_THREAD"
)

type Error struct {
	Code    ErrorCode
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Code)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message}
}

func WrapError(code ErrorCode, message string, cause error) *Error {
	return &Error{Code: code, Message: message, Cause: cause}
}

func Errorf(code ErrorCode, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func ErrorCodeOf(err error) (ErrorCode, bool) {
	var target *Error
	if errors.As(err, &target) && target != nil {
		return target.Code, true
	}
	return "", false
}
