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
	response := responseFromAgent(db.Agent{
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
	})
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal agent response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal agent response: %v", err)
	}
	identity, ok := decoded["execution_identity"].(map[string]any)
	if !ok || identity["type"] != "service_account" {
		t.Fatalf("agent response execution_identity = %#v, want {\"type\":\"service_account\"}", decoded["execution_identity"])
	}

	handler := NewHandler(nil, nil, nil)
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "unsupported aws_role rejected on create",
			body: `{"name":"default-agent","model":{"id":"default/claude-sonnet-4-6"},"execution_identity":{"type":"aws_role","role_arn":"arn:aws:iam::123456789012:role/test"}}`,
		},
		{
			name: "non-object execution_identity rejected on create",
			body: `{"name":"default-agent","model":{"id":"default/claude-sonnet-4-6"},"execution_identity":"service_account"}`,
		},
		{
			name: "extra field on service_account rejected on create",
			body: `{"name":"default-agent","model":{"id":"default/claude-sonnet-4-6"},"execution_identity":{"type":"service_account","extra":"nope"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{CredentialType: auth.CredentialTypeAPIKey}))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_request_error"`) || !strings.Contains(rec.Body.String(), "execution_identity") {
				t.Fatalf("status = %d body = %s, want 400 invalid_request_error mentioning execution_identity", rec.Code, rec.Body.String())
			}
		})
	}

	current := db.Agent{
		ExternalID:     "agent_contract_1",
		CurrentVersion: 1,
		Name:           "default-agent",
		Model:          json.RawMessage(`{"id":"default/claude-sonnet-4-6","speed":"standard"}`),
		MCPServers:     json.RawMessage(`[]`),
		Metadata:       json.RawMessage(`{}`),
		Skills:         json.RawMessage(`[]`),
		Tools:          json.RawMessage(`[]`),
	}
	for _, tc := range []struct {
		name    string
		payload string
		wantErr bool
	}{
		{name: "update omitted preserves default", payload: `{"name":"renamed"}`, wantErr: false},
		{name: "update null resets to default", payload: `{"execution_identity":null}`, wantErr: false},
		{name: "update service_account succeeds", payload: `{"execution_identity":{"type":"service_account"}}`, wantErr: false},
		{name: "update unsupported identity fails", payload: `{"execution_identity":{"type":"aws_role","role_arn":"arn:aws:iam::123456789012:role/test"}}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body agentMutationRequest
			if err := json.Unmarshal([]byte(tc.payload), &body); err != nil {
				t.Fatalf("unmarshal update payload: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/agent_contract_1", nil)
			_, err := handler.stateFromUpdate(req, auth.Principal{CredentialType: auth.CredentialTypeAPIKey}, current, &body)
			if (err != nil) != tc.wantErr {
				t.Fatalf("stateFromUpdate() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestAgentMetadataUnicodeCodePointContract(t *testing.T) {
	cjk22 := "一二三四五六七八九十一二三四五六七八九十一二"
	for _, tc := range []struct {
		name  string
		key   string
		value string
		valid bool
	}{
		{name: "22 cjk key (66 utf8 bytes)", key: cjk22, value: "x", valid: true},
		{name: "64 cjk key", key: strings.Repeat("中", 64), value: "x", valid: true},
		{name: "65 cjk key", key: strings.Repeat("中", 65), value: "x", valid: false},
		{name: "64 emoji key", key: strings.Repeat("😀", 64), value: "x", valid: true},
		{name: "65 emoji key", key: strings.Repeat("😀", 65), value: "x", valid: false},
		{name: "512 cjk value", key: "k", value: strings.Repeat("中", 512), valid: true},
		{name: "513 cjk value", key: "k", value: strings.Repeat("中", 513), valid: false},
		{name: "512 emoji value", key: "k", value: strings.Repeat("😀", 512), valid: true},
		{name: "513 emoji value", key: "k", value: strings.Repeat("😀", 513), valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMetadata(map[string]string{tc.key: tc.value})
			if (err == nil) != tc.valid {
				t.Fatalf("validateMetadata(%s) err = %v, want valid=%v", tc.name, err, tc.valid)
			}
		})
	}
}
