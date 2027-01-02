package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestCustomToolResultValidationAllowsEmptyContentAndRejectsNonTextBlocks(t *testing.T) {
	validPayloads := []map[string]any{
		{"custom_tool_use_id": "sevt_1"},
		{"custom_tool_use_id": "sevt_1", "content": []any{}},
		{"custom_tool_use_id": "sevt_1", "is_error": true},
		{"custom_tool_use_id": "sevt_1", "is_error": true, "content": []any{}},
		{"custom_tool_use_id": "sevt_1", "content": []any{map[string]any{"type": "text", "text": "ok"}}},
		{"custom_tool_use_id": "sevt_1", "content": []any{
			map[string]any{"type": "text", "text": "first"},
			map[string]any{"type": "text", "text": "second"},
		}},
	}
	for _, payload := range validPayloads {
		if err := validatePublicInputEvent("user.custom_tool_result", payload); err != nil {
			t.Fatalf("valid user.custom_tool_result %#v failed: %v", payload, err)
		}
	}

	invalidPayloads := []map[string]any{
		{"custom_tool_use_id": "sevt_1", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
		}},
		{"custom_tool_use_id": "sevt_1", "content": []any{
			map[string]any{"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": "hello"}},
		}},
		{"custom_tool_use_id": "sevt_1", "content": []any{
			map[string]any{"type": "search_result"},
		}},
		{"custom_tool_use_id": "sevt_1", "content": []any{
			map[string]any{"type": "text", "text": "ok"},
			map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://example.com/a.png"}},
		}},
	}
	for _, payload := range invalidPayloads {
		if err := validatePublicInputEvent("user.custom_tool_result", payload); err == nil {
			t.Fatalf("invalid user.custom_tool_result %#v was unexpectedly accepted", payload)
		}
	}
}

func TestCreateSessionRejectsLegacySnapshotWithForbiddenCustomToolName(t *testing.T) {
	handler := &Handler{
		loadAgent: func(context.Context, string, string, int) (db.Agent, error) {
			return db.Agent{
				UUID:           "agent-uuid",
				ExternalID:     "agent_legacy",
				CurrentVersion: 1,
				Model:          json.RawMessage(`{"id":"claude-opus-4-6"}`),
				MCPServers:     json.RawMessage(`[]`),
				Skills:         json.RawMessage(`[]`),
				Tools:          json.RawMessage(`[{"type":"custom","name":"ant__forbidden","description":"legacy","input_schema":{"type":"object"}}]`),
			}, nil
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions", nil)
	principal := auth.Principal{WorkspaceUUID: "ws-1", OrganizationUUID: "org-1"}
	_, err := handler.createFromBody(req, principal, sessionCreateRequest{
		Agent:         json.RawMessage(`"agent_legacy"`),
		EnvironmentID: json.RawMessage(`"env_1"`),
	})
	if err == nil {
		t.Fatal("expected legacy forbidden custom tool snapshot to fail session creation")
	}
	appErr, ok := errors.AsType[*apperr.Error](err)
	if !ok || appErr.Kind != apperr.InvalidArgument {
		t.Fatalf("expected invalid argument *apperr.Error, got %v", err)
	}
}
