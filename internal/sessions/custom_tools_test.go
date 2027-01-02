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
		{"custom_tool_use_id": "sevt_1", "is_error": nil},
		{"custom_tool_use_id": "sevt_1", "is_error": false},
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
	for _, validToolResult := range []map[string]any{
		{"tool_use_id": "sevt_1"},
		{"tool_use_id": "sevt_1", "is_error": nil},
		{"tool_use_id": "sevt_1", "is_error": false},
		{"tool_use_id": "sevt_1", "is_error": true},
	} {
		if err := validatePublicInputEvent("user.tool_result", validToolResult); err != nil {
			t.Fatalf("valid user.tool_result %#v failed: %v", validToolResult, err)
		}
	}

	invalidPayloads := []map[string]any{
		{"custom_tool_use_id": "sevt_1", "is_error": "false"},
		{"custom_tool_use_id": "sevt_1", "is_error": "true"},
		{"custom_tool_use_id": "sevt_1", "is_error": 1},
		{"custom_tool_use_id": "sevt_1", "is_error": []any{}},
		{"custom_tool_use_id": "sevt_1", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}}},
		{"custom_tool_use_id": "sevt_1", "content": []any{map[string]any{"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": "hello"}}}},
		{"custom_tool_use_id": "sevt_1", "content": []any{map[string]any{"type": "search_result"}}},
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
	for _, bad := range []any{"false", "true", 1, []any{}} {
		if err := validatePublicInputEvent("user.tool_result", map[string]any{"tool_use_id": "sevt_1", "is_error": bad}); err == nil {
			t.Fatalf("user.tool_result accepted invalid is_error %#v", bad)
		}
	}
}

func TestCreateSessionRejectsLegacySnapshotWithForbiddenOrMalformedCustomTools(t *testing.T) {
	cases := []string{
		`[{"type":"custom","name":"ant__forbidden","description":"legacy","input_schema":{"type":"object"}}]`,
		`[{"type":"custom","name":42},{"type":"custom","name":"Bash"}]`,
		`[{"type":"custom","name":"webhook_list","description":"d","input_schema":null}]`,
	}
	for _, tools := range cases {
		handler := &Handler{
			loadAgent: func(context.Context, string, string, int) (db.Agent, error) {
				return db.Agent{
					UUID:           "agent-uuid",
					ExternalID:     "agent_legacy",
					CurrentVersion: 1,
					Model:          json.RawMessage(`{"id":"claude-opus-4-6"}`),
					MCPServers:     json.RawMessage(`[]`),
					Skills:         json.RawMessage(`[]`),
					Tools:          json.RawMessage(tools),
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
			t.Fatalf("expected legacy custom tool snapshot %s to fail session creation", tools)
		}
		appErr, ok := errors.AsType[*apperr.Error](err)
		if !ok || appErr.Kind != apperr.InvalidArgument {
			t.Fatalf("expected invalid argument *apperr.Error for %s, got %v", tools, err)
		}
	}

	patched, err := patchSessionAgent(
		json.RawMessage(`{"tools":[{"type":"custom","name":"ant__forbidden","description":"legacy","input_schema":{"type":"object"}}],"mcp_servers":[],"skills":[]}`),
		json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
	)
	if err != nil {
		t.Fatalf("replacing invalid stored custom tools failed: %v", err)
	}
	if len(patched) == 0 {
		t.Fatal("patched snapshot was empty")
	}
}
