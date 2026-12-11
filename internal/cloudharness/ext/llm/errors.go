package llm

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Code string

const (
	CodeAborted               Code = "ABORTED"
	CodeAuth                  Code = "AUTH"
	CodeContentRefused        Code = "CONTENT_REFUSED"
	CodeContextWindowExceeded Code = "CONTEXT_WINDOW_EXCEEDED"
	CodeEmptyResponse         Code = "EMPTY_RESPONSE"
	CodeImageOffloadRequired  Code = "IMAGE_OFFLOAD_REQUIRED"
	CodeInvalidConfig         Code = "INVALID_CONFIG"
	CodeInvalidCredential     Code = "INVALID_CREDENTIAL"
	CodeInvalidRequest        Code = "INVALID_REQUEST"
	CodeInvalidResponse       Code = "INVALID_RESPONSE"
	CodeInvalidToolArguments  Code = "INVALID_TOOL_ARGUMENTS"
	CodeMalformedResponse     Code = "MALFORMED_RESPONSE"
	CodeMissingCredential     Code = "MISSING_CREDENTIAL"
	CodeQuota                 Code = "QUOTA"
	CodeRateLimit             Code = "RATE_LIMIT"
	CodeServer                Code = "SERVER"
	CodeStreamClosed          Code = "STREAM_CLOSED"
	CodeTimeout               Code = "TIMEOUT"
	CodeTransport             Code = "TRANSPORT"
	CodeUnknown               Code = "UNKNOWN"
)

func HTTPStatusCode(status int) Code {
	if status >= 100 && status <= 599 {
		return Code(fmt.Sprintf("HTTP_%d", status))
	}
	return CodeUnknown
}

type Failure struct {
	Code          Code
	Message       string
	Status        int
	RetryAfter    time.Duration
	RequestID     string
	OffloadImages int
}

type Error struct {
	Failure Failure
	Cause   error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Failure.Message != "" {
		return e.Failure.Message
	}
	if e.Failure.Code != "" {
		return string(e.Failure.Code)
	}
	return "llm error"
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *Error) ErrorCode() string {
	if e == nil {
		return ""
	}
	return string(e.Failure.Code)
}

func NewError(code Code, message string, cause error) *Error {
	if code == "" {
		code = CodeUnknown
	}
	if message == "" && cause != nil {
		message = cause.Error()
	}
	return &Error{
		Failure: Failure{
			Code:    code,
			Message: message,
		},
		Cause: cause,
	}
}

func FromFailure(failure Failure, cause error) *Error {
	if failure.Code == "" {
		failure.Code = CodeUnknown
	}
	if failure.Message == "" && cause != nil {
		failure.Message = cause.Error()
	}
	return &Error{
		Failure: failure,
		Cause:   cause,
	}
}

func FailureOf(err error) (Failure, bool) {
	var llmErr *Error
	if errors.As(err, &llmErr) && llmErr != nil {
		return llmErr.Failure, true
	}
	return Failure{}, false
}

func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	if failure, ok := FailureOf(err); ok {
		return failure.Code
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) && coded != nil {
		return Code(coded.ErrorCode())
	}
	return ""
}

var (
	structuredContextOverflowPattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])context[\s_-](?:length|window)[\s_-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[\s_-]exceeded)(?:$|[^a-z0-9])`)
	maxContextLengthPattern          = regexp.MustCompile(`(?i)\b(?:maximum|max)(?:\s+(?:allowed|supported))?\s+context\s+(?:length|window)\b`)
	tooLargeForContextPattern        = regexp.MustCompile(`(?i)\b(?:request|prompt|input|messages?)\s+(?:is\s+|are\s+)?too\s+(?:large|long)\s+for\s+(?:(?:this|the)\s+)?(?:model(?:'s)?\s+)?context(?:\s+window)?\b`)
	tooLargeForModelPattern          = regexp.MustCompile(`(?i)\b(?:input|prompt|request)\s+(?:is\s+)?too\s+(?:long|large)\s+for\s+(?:this|the)\s+model\b`)
	exceedsModelContextPattern       = regexp.MustCompile(`(?i)\b(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is\s+larger\s+than)\b.{0,40}\b(?:the\s+)?(?:model(?:'s)?\s+)?context(?:\s+(?:length|window))?\b`)
	inputRangeOverflowPattern        = regexp.MustCompile(`InternalError\.Algo\.InvalidParameter:\s*Range of input length should be \[1,\s*[1-9]\d*\]`)

	quotaInsufficientPattern = regexp.MustCompile(`(?i)\binsufficient[\s_-]+(?:quota|balance|credits?)\b`)
	quotaLimitPattern        = regexp.MustCompile(`(?i)\b(?:quota|usage[\s_-]+limit)[\s_-]+(?:exceeded|exhausted|reached)\b`)
	quotaExceededPattern     = regexp.MustCompile(`(?i)\bexceed(?:ed|s)?[\s_-]+(?:(?:your|the)[\s_-]+)?(?:current[\s_-]+)?quota\b`)
	quotaDepletedPattern     = regexp.MustCompile(`(?i)\b(?:balance|credits?)[\s_-]+(?:exhausted|depleted)\b`)
	quotaOutOfPattern        = regexp.MustCompile(`(?i)\bout[\s_-]+of[\s_-]+(?:credits?|budget)\b`)
)

func IsContextWindowExceededText(detail string) bool {
	if detail == "" {
		return false
	}
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "context window exceeded") ||
		strings.Contains(lower, "maximum context length") {
		return true
	}
	return structuredContextOverflowPattern.MatchString(detail) ||
		maxContextLengthPattern.MatchString(detail) ||
		tooLargeForContextPattern.MatchString(detail) ||
		tooLargeForModelPattern.MatchString(detail) ||
		exceedsModelContextPattern.MatchString(detail) ||
		inputRangeOverflowPattern.MatchString(detail)
}

func IsContextWindowExceededError(err error, errorType string) bool {
	if errorType == string(CodeContextWindowExceeded) || strings.EqualFold(errorType, "context_window_exceeded") {
		return true
	}
	if CodeOf(err) == CodeContextWindowExceeded {
		return true
	}
	if err == nil {
		return false
	}
	return IsContextWindowExceededText(err.Error())
}

func IsQuotaExceededText(detail string) bool {
	if detail == "" {
		return false
	}
	return quotaInsufficientPattern.MatchString(detail) ||
		quotaLimitPattern.MatchString(detail) ||
		quotaExceededPattern.MatchString(detail) ||
		quotaDepletedPattern.MatchString(detail) ||
		quotaOutOfPattern.MatchString(detail)
}

func ParseRetryAfter(headers map[string]string, now time.Time) (time.Duration, bool) {
	if len(headers) == 0 {
		return 0, false
	}
	if rawMs, ok := headerValueFold(headers, "retry-after-ms"); ok {
		if ms, err := strconv.ParseFloat(strings.TrimSpace(rawMs), 64); err == nil && !math.IsNaN(ms) && !math.IsInf(ms, 0) && ms > 0 {
			d := durationFromMillis(ms)
			if d > 0 {
				return d, true
			}
		}
	}
	raw, ok := headerValueFold(headers, "retry-after")
	if !ok {
		return 0, false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs > 0 {
		d := durationFromMillis(secs * 1000)
		if d > 0 {
			return d, true
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	for _, layout := range []string{http.TimeFormat, time.RFC1123, time.RFC1123Z} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			d := parsed.Sub(now)
			if d > 0 {
				return d, true
			}
			return 0, false
		}
	}
	return 0, false
}

func headerValueFold(headers map[string]string, key string) (string, bool) {
	if val, ok := headers[key]; ok {
		return val, true
	}
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func durationFromMillis(ms float64) time.Duration {
	if ms <= 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return 0
	}
	ns := ms * float64(time.Millisecond)
	if ns >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}
