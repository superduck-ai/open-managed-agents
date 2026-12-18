package sessions

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

func TestMapSessionLoadError(t *testing.T) {
	tests := []struct {
		name    string
		cause   error
		kind    apperr.Kind
		message string
	}{
		{name: "terminated interrupt target", cause: db.ErrSessionInterruptTargetInvalid, kind: apperr.InvalidArgument, message: "interrupt target is terminated or invalid"},
		{name: "non-ask confirmation", cause: db.ErrSessionToolConfirmationInvalid, kind: apperr.InvalidArgument, message: "tool confirmation requires a pending ask event"},
		{name: "input state conflict", cause: db.ErrSessionInputConflict, kind: apperr.Conflict, message: "Session cannot accept this input now"},
		{name: "请求标识冲突", cause: db.ErrSessionInputRequestConflict, kind: apperr.Conflict, message: "Idempotency-Key was already used with different events"},
		{name: "not found", cause: db.ErrNotFound, kind: apperr.NotFound, message: "Session not found: session_test"},
		{name: "invalid state", cause: db.ErrInvalidState, kind: apperr.InvalidArgument, message: "session state does not allow this operation"},
		{name: "file path conflict", cause: db.ErrFilestorePathExists, kind: apperr.Conflict, message: "File resource mount_path conflicts with the session filesystem"},
		{name: "memory store limit", cause: &db.SessionMemoryStoreLimitError{Limit: sessionresource.MaxMemoryStores}, kind: apperr.InvalidArgument, message: "at most 8 memory stores are allowed"},
		{name: "memory store duplicate", cause: &db.SessionMemoryStoreDuplicateError{}, kind: apperr.InvalidArgument, message: "memory_store_id must be unique"},
		{name: "turn queue full", cause: db.ErrHarnessTurnQueueFull, kind: apperr.RateLimited, message: "Session already has 64 queued turns; wait for pending turns to complete or interrupt the session before sending more messages"},
		{name: "unexpected failure", cause: errors.New("database failed"), kind: apperr.Internal, message: "Session operation failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapped := mapSessionLoadError(test.cause, "session_test")
			appErr, ok := errors.AsType[*apperr.Error](mapped)
			if !ok {
				t.Fatalf("error type = %T, want *apperr.Error", mapped)
			}
			if appErr.Kind != test.kind || appErr.PublicMessage != test.message {
				t.Fatalf("error = (%v, %q), want (%v, %q)", appErr.Kind, appErr.PublicMessage, test.kind, test.message)
			}
			if !errors.Is(mapped, test.cause) {
				t.Fatalf("errors.Is(%v, cause) = false", mapped)
			}
		})
	}
}

func TestMapMemoryAttachError(t *testing.T) {
	tests := []struct {
		name    string
		cause   error
		message string
	}{
		{name: "client identity", cause: sessionresource.ErrMemoryStoreClientIdentity, message: sessionresource.ErrMemoryStoreClientIdentity.Error()},
		{name: "access", cause: sessionresource.ErrMemoryStoreAccess, message: sessionresource.ErrMemoryStoreAccess.Error()},
		{name: "instructions", cause: sessionresource.ErrMemoryStoreInstructionsTooLong, message: sessionresource.ErrMemoryStoreInstructionsTooLong.Error()},
		{name: "limit", cause: sessionresource.ErrMemoryStoreLimit, message: sessionresource.ErrMemoryStoreLimit.Error()},
		{name: "duplicate", cause: sessionresource.ErrMemoryStoreDuplicate, message: sessionresource.ErrMemoryStoreDuplicate.Error()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapped := mapResourceBuildError(test.cause)
			appErr, ok := errors.AsType[*apperr.Error](mapped)
			if !ok {
				t.Fatalf("error type = %T, want *apperr.Error", mapped)
			}
			if appErr.Kind != apperr.InvalidArgument || appErr.PublicMessage != test.message {
				t.Fatalf("error = (%v, %q), want (%v, %q)", appErr.Kind, appErr.PublicMessage, apperr.InvalidArgument, test.message)
			}
		})
	}
}

func TestMapSessionCreateErrorKeepsIdentityRaceOutOfInternal(t *testing.T) {
	disabled, ok := mapSessionCreateError(db.ErrConsoleIdentityDisabled)
	if !ok {
		t.Fatal("disabled identity was not mapped")
	}
	appErr, ok := errors.AsType[*apperr.Error](disabled)
	if !ok || appErr.Kind != apperr.Conflict {
		t.Fatalf("disabled identity error = %v", disabled)
	}
	missing, ok := mapSessionCreateError(db.ErrConsoleIdentityNotFound)
	if !ok {
		t.Fatal("missing identity was not mapped")
	}
	appErr, ok = errors.AsType[*apperr.Error](missing)
	if !ok || appErr.Kind != apperr.NotFound {
		t.Fatalf("missing identity error = %v", missing)
	}
	if _, ok := mapSessionCreateError(db.ErrPreconditionFailed); ok {
		t.Fatal("unrelated precondition was mapped as an identity error")
	}
	queued, ok := mapSessionCreateError(db.ErrHarnessTurnQueueFull)
	if !ok {
		t.Fatal("queued turn limit error was not mapped")
	}
	appErr, ok = errors.AsType[*apperr.Error](queued)
	if !ok || appErr.Kind != apperr.RateLimited {
		t.Fatalf("queued turn limit error = %v", queued)
	}
}

func TestBudgetValidationErrorEmitsModelNotBudgetableCode(t *testing.T) {
	mapped := budgetValidationError(&billing.UnpricedModelsError{Models: []string{"default/deepseek/deepseek-flash"}})
	appErr, ok := errors.AsType[*apperr.Error](mapped)
	if !ok || appErr.Kind != apperr.InvalidArgument || appErr.Code != "model_not_budgetable" {
		t.Fatalf("budgetValidationError = %+v, want InvalidArgument/model_not_budgetable", mapped)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions", nil)
	httpapi.NewErrorAdapter(nil).Write(recorder, request, mapped)
	body := recorder.Body.String()
	if recorder.Code != http.StatusBadRequest || !strings.Contains(body, `"code":"model_not_budgetable"`) || !strings.Contains(body, `"type":"invalid_request_error"`) || !strings.Contains(body, "budget requires models with a list price; no list price configured for: default/deepseek/deepseek-flash") {
		t.Fatalf("status=%d body=%s", recorder.Code, body)
	}
}
