package codesessions

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"

	"github.com/go-chi/chi/v5"
)

func TestCodeSessionHTTPPollRouteIsRemoved(t *testing.T) {
	handler := NewHandler(config.Config{}, newTestService(t, nil), nil, nil)
	router := chi.NewRouter()
	handler.RegisterV1Routes(router)

	request := httptest.NewRequest(http.MethodGet, "/code/sessions/cse_test/", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusMethodNotAllowed, response.Body.String())
	}
}

func TestSessionContextFromCodeSessionUsesStoredConfig(t *testing.T) {
	record := db.CodeSession{
		WorkDir: "/workspace/repo",
		Model:   "claude-opus-4-8",
		Metadata: json.RawMessage(`{
			"config":{
				"outcomes":[{"type":"complete"}],
				"custom_system_prompt":"You are Codex.",
				"append_system_prompt":"Use MCP when useful.",
				"mcp_config":{"mcpServers":{"notion":{"type":"http","url":"https://mcp.notion.com/mcp"}}}
			}
		}`),
	}

	context, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if context["cwd"] != "/workspace/repo" || context["model"] != "claude-opus-4-8" || context["model_effort"] != nil {
		t.Fatalf("unexpected base context: %#v", context)
	}
	if context["custom_system_prompt"] != "You are Codex." || context["append_system_prompt"] != "Use MCP when useful." {
		t.Fatalf("unexpected prompts: %#v", context)
	}
	if len(context["outcomes"].([]any)) != 1 {
		t.Fatalf("unexpected outcomes: %#v", context["outcomes"])
	}
	var mcpConfig map[string]any
	if err := json.Unmarshal(context["mcp_config"].(json.RawMessage), &mcpConfig); err != nil {
		t.Fatal(err)
	}
	servers := mcpConfig["mcpServers"].(map[string]any)
	notion := servers["notion"].(map[string]any)
	if notion["type"] != "http" || notion["url"] != "https://mcp.notion.com/mcp" {
		t.Fatalf("unexpected mcp config: %#v", mcpConfig)
	}
}

func TestSessionContextPublishesModelEffort(t *testing.T) {
	record := db.CodeSession{
		Model:    "claude-sonnet-4-6",
		Metadata: json.RawMessage(`{"config":{"model":"claude-sonnet-4-6","model_effort":"low"}}`),
	}
	context, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil || context["model_effort"] != "low" {
		t.Fatalf("model effort = %#v %v", context["model_effort"], err)
	}
}

func TestSessionContextProjectsUncatalogedModelEffortsForBrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","efforts":{"messages":["low","high"]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	models, err := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "zai", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "glm-5.3"}}},
		{Slug: "pro", APIBackend: llmproviders.Responses, Models: db.LLMModels{{ID: "gpt-6.3-astra-ptu"}}},
	}).RuntimeModels(store)
	if err != nil {
		t.Fatal(err)
	}
	record := db.CodeSession{
		Model:    "pro/gpt-6.3-astra-ptu",
		Metadata: json.RawMessage(`{"config":{"model":"pro/gpt-6.3-astra-ptu","model_effort":"high"}}`),
	}
	sessionContext, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	sessionContext["models"] = models
	encoded, err := json.Marshal(sessionContext)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ModelEffort string `json:"model_effort"`
		Models      map[string]struct {
			APIBackend string   `json:"api_backend"`
			Efforts    []string `json:"efforts"`
		} `json:"models"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ModelEffort != "high" {
		t.Fatalf("model_effort = %q", decoded.ModelEffort)
	}
	if !slices.Equal(decoded.Models["zai/glm-5.3"].Efforts, []string{"low", "high"}) {
		t.Fatalf("cataloged efforts = %v", decoded.Models["zai/glm-5.3"].Efforts)
	}
	if !slices.Equal(decoded.Models["pro/gpt-6.3-astra-ptu"].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("uncataloged efforts = %v", decoded.Models["pro/gpt-6.3-astra-ptu"].Efforts)
	}
}

func TestCodeSessionWorkerEventsBodyRetainsPayloadAndDecodesControlSchema(t *testing.T) {
	var request codeSessionWorkerEventsBody
	err := json.Unmarshal([]byte(`{
		"worker_epoch":"42",
		"events":[{
			"ephemeral":false,
			"payload":{
				"type":"control_request",
				"uuid":"event-uuid",
				"request_id":"request-id",
				"request":{
					"subtype":"can_use_tool",
					"tool_name":"Bash",
					"tool_use_id":"tool-use-id",
					"session_thread_id":"thread-id",
					"input":{"command":"go test ./..."}
				}
			}
		},{
			"payload":{"type":"keep_alive"}
		},{
			"payload":{
				"type":"assistant",
				"uuid":"assistant-uuid",
				"session_id":"session-uuid",
				"parent_tool_use_id":null,
				"message":{"role":"assistant","content":[]}
			}
		},{
			"payload":{
				"type":"system",
				"subtype":"task_started",
				"uuid":"system-uuid",
				"session_id":"session-uuid",
				"task_id":"task-id",
				"description":"inspect repository"
			}
		},{
			"ephemeral":true,
			"payload":{
				"type":"stream_event",
				"uuid":"stream-uuid",
				"session_id":"session-uuid",
				"parent_tool_use_id":null,
				"event":{"type":"content_block_delta"}
			}
		}]
	}`), &request)
	if err != nil {
		t.Fatalf("decode worker events: %v", err)
	}
	if request.WorkerEpoch != 42 {
		t.Fatalf("worker epoch = %d, want 42", request.WorkerEpoch)
	}
	if len(request.Events) != 5 {
		t.Fatalf("event count = %d, want 5", len(request.Events))
	}
	header, err := decodeWorkerPayloadHeader(request.Events[0].Payload)
	if err != nil {
		t.Fatalf("decode control request header: %v", err)
	}
	if header.Type != "control_request" || header.UUID != "event-uuid" {
		t.Fatalf("unexpected payload header: %#v", header)
	}
	payload, err := decodeWorkerControlRequestPayload(request.Events[0].Payload)
	if err != nil {
		t.Fatalf("decode control request payload: %v", err)
	}
	if payload.RequestID != "request-id" {
		t.Fatalf("unexpected payload schema: %#v", payload)
	}
	if payload.Request.Subtype != "can_use_tool" || payload.Request.ToolName != "Bash" || payload.Request.ToolUseID != "tool-use-id" {
		t.Fatalf("unexpected control request schema: %#v", payload.Request)
	}
	if payload.Request.Input["command"] != "go test ./..." {
		t.Fatalf("request input = %#v", payload.Request.Input)
	}
	if threadID := workerOutputSessionThreadID(&payload); threadID != "thread-id" {
		t.Fatalf("session thread id = %q, want thread-id", threadID)
	}
	for i, wantType := range []string{"control_request", "keep_alive", "assistant", "system", "stream_event"} {
		header, err := decodeWorkerPayloadHeader(request.Events[i].Payload)
		if err != nil || header.Type != wantType {
			t.Fatalf("events[%d] header = %#v, error = %v", i, header, err)
		}
	}
	if !request.Events[4].Ephemeral {
		t.Fatal("stream event must retain ephemeral flag")
	}
	encoded, err := json.Marshal(request.Events[0])
	if err != nil {
		t.Fatalf("encode worker event: %v", err)
	}
	var roundTrip struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("decode encoded worker event: %v", err)
	}
	if roundTrip.Payload["type"] != "control_request" || roundTrip.Payload["uuid"] != "event-uuid" {
		t.Fatalf("encoded payload = %#v", roundTrip.Payload)
	}

	if err := json.Unmarshal([]byte(`{"worker_epoch":42,"events":[{"payload":{"type":"assistant"}}]}`), &request); err != nil {
		t.Fatalf("envelope must retain incomplete payload: %v", err)
	}
	_, err = decodeWorkerPayloadHeader(request.Events[0].Payload)
	if err == nil || err.Error() != "payload.uuid is required" {
		t.Fatalf("missing uuid error = %v", err)
	}
}

func TestDecodeWorkerPayloadHeader(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantType string
		wantErr  string
	}{
		{name: "known", body: `{"type":"assistant","uuid":"event-uuid","message":{"future":true}}`, wantType: "assistant"},
		{name: "unknown", body: `{"type":"future_sdk_event","uuid":"event-uuid","future_field":true}`, wantType: "future_sdk_event"},
		{name: "keep alive without uuid", body: `{"type":"keep_alive"}`, wantType: "keep_alive"},
		{name: "missing payload", body: `null`, wantErr: "payload is required"},
		{name: "non object", body: `[]`, wantErr: "payload must be a json object"},
		{name: "missing type", body: `{"uuid":"event-uuid"}`, wantErr: "payload.type is required"},
		{name: "missing uuid", body: `{"type":"assistant"}`, wantErr: "payload.uuid is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header, err := decodeWorkerPayloadHeader(json.RawMessage(tc.body))
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || header.Type != tc.wantType {
				t.Fatalf("header = %#v, error = %v", header, err)
			}
		})
	}
}

func TestWorkerEpochDBErrorMapsInactiveSessionToConflict(t *testing.T) {
	handler := NewHandler(config.Config{}, newTestService(t, nil), nil, nil)
	request := httptest.NewRequest(http.MethodPut, "/v1/code/sessions/cse_test/worker", nil)
	response := httptest.NewRecorder()

	handler.writeWorkerEpochDBError(response, request, "cse_test", db.ErrInvalidState, "Could not update code session worker")

	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if response.Code != http.StatusConflict || body.Error.Type != "conflict_error" || body.Error.Message != "Code session is not active" {
		t.Fatalf("response = %d %s", response.Code, response.Body.String())
	}
}
