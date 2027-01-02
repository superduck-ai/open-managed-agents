package agents

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestAgentExecutionIdentityResponseAndMutationContract(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	agent := db.Agent{
		ExternalID:     "agent_contract_1",
		CurrentVersion: 1,
		Name:           "default-agent",
		Model:          json.RawMessage(`{"id":"default/claude-sonnet-4-6","speed":"standard"}`),
		MCPServers:     json.RawMessage(`[]`),
		Metadata:       json.RawMessage(`{}`),
		Skills:         json.RawMessage(`[]`),
		Tools:          json.RawMessage(`[]`),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	raw, err := json.Marshal(responseFromAgent(agent))
	if err != nil {
		t.Fatalf("marshal agent response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal agent response: %v", err)
	}
	if identity, ok := decoded["execution_identity"].(map[string]any); !ok || identity["type"] != "service_account" {
		t.Fatalf("agent response execution_identity = %#v, want {\"type\":\"service_account\"}", decoded["execution_identity"])
	}

	handler := NewHandler(nil, nil, nil)
	principal := auth.Principal{CredentialType: auth.CredentialTypeAPIKey}
	invalidIdentities := []string{
		`{}`,
		`{"type":""}`,
		`{"type":null}`,
		`{"type":"aws_role","role_arn":"arn:aws:iam::123456789012:role/test"}`,
		`{"type":"service_account","extra":1}`,
		`"service_account"`,
		`[]`,
		`123`,
	}
	for _, rawIdentity := range invalidIdentities {
		t.Run("create_reject_"+rawIdentity, func(t *testing.T) {
			body := `{"name":"default-agent","model":{"id":"default/claude-sonnet-4-6"},"execution_identity":` + rawIdentity + `}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_request_error"`) || !strings.Contains(rec.Body.String(), "execution_identity") {
				t.Fatalf("create %s: status = %d body = %s, want 400 invalid_request_error", rawIdentity, rec.Code, rec.Body.String())
			}
		})
		t.Run("update_reject_"+rawIdentity, func(t *testing.T) {
			var body agentMutationRequest
			if err := json.Unmarshal([]byte(`{"execution_identity":`+rawIdentity+`}`), &body); err != nil {
				t.Fatalf("unmarshal update payload: %v", err)
			}
			if _, err := handler.stateFromUpdate(httptest.NewRequest(http.MethodPost, "/agent_contract_1", nil), principal, agent, &body); err == nil {
				t.Fatalf("stateFromUpdate(%s) err = nil, want error", rawIdentity)
			}
		})
	}

	for _, payload := range []string{`{"name":"renamed"}`, `{"execution_identity":null}`, `{"execution_identity":{"type":"service_account"}}`} {
		t.Run("update_accept_"+payload, func(t *testing.T) {
			var body agentMutationRequest
			if err := json.Unmarshal([]byte(payload), &body); err != nil {
				t.Fatalf("unmarshal update payload: %v", err)
			}
			if _, err := handler.stateFromUpdate(httptest.NewRequest(http.MethodPost, "/agent_contract_1", nil), principal, agent, &body); err != nil {
				t.Fatalf("stateFromUpdate(%s) err = %v, want nil", payload, err)
			}
		})
	}
}

func TestAgentMetadataUnicodeCodePointContract(t *testing.T) {
	if err := validateMetadata(map[string]string{strings.Repeat("中", 64): strings.Repeat("😀", 512)}); err != nil {
		t.Fatalf("validateMetadata(64 cjk key, 512 emoji val) err = %v", err)
	}
	if err := validateMetadata(map[string]string{strings.Repeat("中", 65): "x"}); err == nil {
		t.Fatal("validateMetadata(65 cjk key) accepted >64 runes")
	}
	if err := validateMetadata(map[string]string{"k": strings.Repeat("😀", 513)}); err == nil {
		t.Fatal("validateMetadata(513 emoji val) accepted >512 runes")
	}
}
