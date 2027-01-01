package codesessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func TestToolCallErrorsPreserveTransportClassification(t *testing.T) {
	unavailable := fmt.Errorf("%w: %w", errRuntimeCredentialUnavailable, errors.New("connection refused"))
	for _, tc := range []struct {
		err  error
		kind apperr.Kind
	}{
		{toolCallOperationError(db.ErrToolCallConflict), apperr.Conflict},
		{toolCallInputError(&http.MaxBytesError{Limit: 8 << 20}), apperr.RequestTooLarge},
		{toolCallOperationError(db.ErrNotFound), apperr.NotFound},
		{toolCallOperationError(db.ErrToolCallSandboxRetired), apperr.Gone},
		{toolCallAuthenticationError(unavailable), apperr.Unavailable},
		{toolCallAuthenticationError(errors.New("invalid signature")), apperr.Unauthenticated},
		{toolCallAuthenticationError(db.ErrNotFound), apperr.Unauthenticated},
		{workerIngressAuthorizationFailure(unavailable), apperr.Unavailable},
	} {
		var app *apperr.Error
		if !errors.As(tc.err, &app) || app.Kind != tc.kind {
			t.Fatalf("wrong application error: %v", tc.err)
		}
	}
}

func TestToolCallClaimsHTTPStatusForAuthAndRetiredErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authErr    error
		claimErr   error
		wantStatus int
	}{
		{"storage unavailable returns 503", fmt.Errorf("%w: %w", errRuntimeCredentialUnavailable, errors.New("database unreachable")), nil, http.StatusServiceUnavailable},
		{"invalid signature returns 401", errors.New("invalid token signature"), nil, http.StatusUnauthorized},
		{"retired sandbox returns 410", nil, db.ErrToolCallSandboxRetired, http.StatusGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &Handler{
				logger:       slog.New(slog.DiscardHandler),
				errorAdapter: httpapi.NewErrorAdapter(slog.New(slog.DiscardHandler)),
				service:      &Service{},
				authSandboxClaim: func(context.Context, string) (SessionCredentialClaims, db.SandboxClaimAuthResult, error) {
					if tc.authErr != nil {
						return SessionCredentialClaims{}, db.SandboxClaimAuthResult{}, tc.authErr
					}
					return SessionCredentialClaims{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionID: "cse_1", SandboxUUID: "sbx-1"},
						db.SandboxClaimAuthResult{CodeSessionUUID: "cs-1", SandboxState: "running"}, nil
				},
				claimToolCalls: func(context.Context, db.SandboxToolCallScope, int) ([]db.SandboxToolCall, error) {
					return nil, tc.claimErr
				},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/code/sandbox/tool-calls/claims?block_ms=0&max=1", nil)
			req.Header.Set("X-Api-Key", "sandbox-token")
			recorder := httptest.NewRecorder()
			handler.handleToolCallClaims(recorder, req)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
		})
	}
}

func TestToolCallResultStatusRequiresMatchingReason(t *testing.T) {
	for _, tc := range []struct {
		status, reason string
		valid          bool
	}{
		{"stopped", "", false},
		{"interrupted", "", false},
		{"interrupted", "crash", false},
		{"succeeded", "deadline", false},
		{"interrupted", "stop_requested", true},
		{"interrupted", "deadline", true},
		{"interrupted", "executor_shutdown", true},
		{"failed", "", true},
		{"succeeded", "", true},
	} {
		if got := toolCallResultStatusValid(tc.status, tc.reason); got != tc.valid {
			t.Fatalf("status=%s reason=%s valid=%v", tc.status, tc.reason, got)
		}
	}
}

func TestToolCallResultPreflightRejectsStateBeforeBody(t *testing.T) {
	digest := "same"
	size := int64(42)
	for _, tc := range []struct {
		state, digest string
		size          int64
		accepted      bool
	}{
		{"succeeded", "different", size, false},
		{"succeeded", digest, size + 1, false},
		{"finalizing", "different", size, false},
		{"running", digest, size, true},
		{"dispatched", digest, size, true},
		{"cancel_requested", digest, size, true},
		{"finalizing", digest, size, true},
		{"succeeded", digest, size, true},
		{"lost", digest, size, true},
	} {
		call := db.SandboxToolCall{State: tc.state, ResultSHA256: &digest, ResultBytes: &size}
		if got := toolCallResultStateAccepts(call, tc.digest, tc.size); got != tc.accepted {
			t.Fatalf("state=%s accepted=%v", tc.state, got)
		}
	}
}
