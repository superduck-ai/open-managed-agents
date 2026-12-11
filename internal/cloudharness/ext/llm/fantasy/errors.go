package fantasy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	fantasysdk "charm.land/fantasy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

func NormalizeError(err error, now time.Time) *llm.Error {
	if err == nil {
		return nil
	}
	var existing *llm.Error
	if errors.As(err, &existing) && existing != nil {
		return existing
	}
	if errors.Is(err, context.Canceled) {
		return llm.NewError(llm.CodeAborted, "", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return llm.NewError(llm.CodeTimeout, "", err)
	}
	var providerErr *fantasysdk.ProviderError
	if errors.As(err, &providerErr) && providerErr != nil {
		return normalizeProviderError(providerErr, err, now)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return llm.NewError(llm.CodeStreamClosed, "", err)
	}
	if errors.Is(err, io.EOF) {
		return llm.NewError(llm.CodeTransport, "", err)
	}
	if fantasysdk.IsTransportError(err) {
		return llm.NewError(llm.CodeTransport, "", err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil {
		if netErr.Timeout() {
			return llm.NewError(llm.CodeTimeout, "", err)
		}
		return llm.NewError(llm.CodeTransport, "", err)
	}
	msg := err.Error()
	switch {
	case llm.IsContextWindowExceededText(msg):
		return llm.NewError(llm.CodeContextWindowExceeded, msg, err)
	case llm.IsQuotaExceededText(msg):
		return llm.NewError(llm.CodeQuota, msg, err)
	default:
		return llm.NewError(llm.CodeUnknown, msg, err)
	}
}

func normalizeProviderError(providerErr *fantasysdk.ProviderError, original error, now time.Time) *llm.Error {
	retryAfter, _ := llm.ParseRetryAfter(providerErr.ResponseHeaders, now)
	requestID := extractRequestID(providerErr.ResponseHeaders)
	code := classifyProviderErrorCode(providerErr)
	return llm.FromFailure(llm.Failure{
		Code:       code,
		Message:    providerErr.Error(),
		Status:     providerErr.StatusCode,
		RetryAfter: retryAfter,
		RequestID:  requestID,
	}, original)
}

func classifyProviderErrorCode(providerErr *fantasysdk.ProviderError) llm.Code {
	status := providerErr.StatusCode
	detail := strings.Join([]string{
		providerErr.ErrorType,
		providerErr.Message,
		string(providerErr.ResponseBody),
	}, " ")
	switch {
	case providerErr.IsContextTooLarge() || llm.IsContextWindowExceededText(detail):
		return llm.CodeContextWindowExceeded
	case providerErr.AuthError || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return llm.CodeAuth
	case llm.IsQuotaExceededText(detail):
		return llm.CodeQuota
	case isRateLimitProviderError(status, providerErr.ErrorType):
		return llm.CodeRateLimit
	case status == http.StatusRequestTimeout:
		return llm.CodeTimeout
	case isServerProviderError(status, providerErr):
		return llm.CodeServer
	case errors.Is(providerErr.Cause, io.ErrUnexpectedEOF):
		return llm.CodeStreamClosed
	case errors.Is(providerErr.Cause, io.EOF):
		return llm.CodeTransport
	case fantasysdk.IsTransportError(providerErr.Cause):
		return llm.CodeTransport
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return llm.CodeInvalidRequest
	case status >= 100 && status <= 599:
		return llm.HTTPStatusCode(status)
	default:
		return llm.CodeUnknown
	}
}

func isRateLimitProviderError(status int, errorType string) bool {
	return status == http.StatusTooManyRequests ||
		errorType == "rate_limit_error" ||
		errorType == "rate_limit_exceeded" ||
		errorType == "RESOURCE_EXHAUSTED"
}

func isServerProviderError(status int, providerErr *fantasysdk.ProviderError) bool {
	if status >= http.StatusInternalServerError || providerErr.TransientError {
		return true
	}
	switch providerErr.ErrorType {
	case "overloaded_error", "server_error", "internal_error", "api_error":
		return true
	default:
		return false
	}
}

func extractRequestID(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	for _, key := range []string{"request-id", "x-request-id", "anthropic-request-id"} {
		if val, ok := headers[key]; ok && val != "" {
			return val
		}
		for k, v := range headers {
			if strings.EqualFold(k, key) && v != "" {
				return v
			}
		}
	}
	return ""
}
