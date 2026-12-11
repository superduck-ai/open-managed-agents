package tools

import (
	"errors"
	"fmt"
)

type ErrorCode string

const (
	ErrCodeUnknownTool        ErrorCode = "UNKNOWN_TOOL"
	ErrCodeInvalidComposition ErrorCode = "INVALID_COMPOSITION"
	ErrCodeInvalidArguments   ErrorCode = "INVALID_ARGUMENTS"
	ErrCodeNoRunner           ErrorCode = "NO_RUNNER"
	ErrCodePolicyDenied       ErrorCode = "POLICY_DENIED"
	ErrCodeAborted            ErrorCode = "ABORTED"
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

func CodeOf(err error) ErrorCode {
	var target *Error
	if errors.As(err, &target) && target != nil {
		return target.Code
	}
	return ""
}
