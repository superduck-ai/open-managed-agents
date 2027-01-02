package codesessions

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestRuntimeCustomToolsAndSessionContext(t *testing.T) {
	emptyRecord := db.CodeSession{Metadata: json.RawMessage(`{"config":{"tools":[]}}`)}
	emptyCtx, err := sessionContextFromCodeSession(emptyRecord, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	emptyCustom, ok := emptyCtx["custom_tools"].([]runtimeCustomTool)
	if !ok || emptyCustom == nil || len(emptyCustom) != 0 {
		t.Fatalf("empty custom_tools = %#v, want non-nil empty slice", emptyCtx["custom_tools"])
	}

	schema := `{"type":"object","properties":{"subjectFrom":{"type":["string","null"]},"fixtures":{"type":"array","minItems":1,"maxItems":10,"items":{"type":"object","properties":{"body":{}}}}},"required":["fixtures"]}`
	record := db.CodeSession{Metadata: json.RawMessage(`{"config":{"tools":[
		{"type":"agent_toolset_20260401","default_config":{"enabled":true}},
		{"type":"custom","name":"webhook_propose","description":"Propose webhook","input_schema":` + schema + `},
		{"type":"custom","name":"ant__forbidden","description":"Legacy invalid","input_schema":{"type":"object"}},
		{"type":"custom","name":"RequestOAuth","description":"Legacy oauth","input_schema":{"type":"object"}},
		{"type":"custom","name":"run_code","description":"Legacy dsh","input_schema":{"type":"object"}}
	]}}`)}
	ctx, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	customTools := ctx["custom_tools"].([]runtimeCustomTool)
	if len(customTools) != 1 || customTools[0].Name != "webhook_propose" || customTools[0].Description != "Propose webhook" {
		t.Fatalf("custom_tools = %#v", customTools)
	}
	if string(customTools[0].InputSchema) != schema {
		t.Fatalf("input_schema = %s, want %s", customTools[0].InputSchema, schema)
	}

	refreshed, err := codeSessionWithToolSnapshot(record, json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List webhooks","input_schema":{"type":"object"}}],"mcp_servers":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	refreshedCtx, err := sessionContextFromCodeSession(refreshed, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	refreshedTools := refreshedCtx["custom_tools"].([]runtimeCustomTool)
	if len(refreshedTools) != 1 || refreshedTools[0].Name != "webhook_list" {
		t.Fatalf("refreshed custom_tools = %#v", refreshedTools)
	}
}

func TestCustomToolPermissionResolutionAndPublicPayload(t *testing.T) {
	snapshot := json.RawMessage(`{"tools":[
		{"type":"agent_toolset_20260401","configs":[{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}}]},
		{"type":"custom","name":"webhook_propose","description":"Propose webhook","input_schema":{"type":"object"}},
		{"type":"custom","name":"ant__forbidden","description":"Legacy invalid","input_schema":{"type":"object"}},
		{"type":"custom","name":"RequestOAuth","description":"Legacy oauth","input_schema":{"type":"object"}},
		{"type":"custom","name":"run_code","description":"Legacy dsh","input_schema":{"type":"object"}}
	]}`)

	perm, identity := resolveToolPermissionFromAgentSnapshot(snapshot, "webhook_propose")
	if perm != resolvedToolPermissionAllow || identity.Kind != "custom" || identity.ToolName != "webhook_propose" {
		t.Fatalf("custom tool permission = (%s, %+v)", perm, identity)
	}
	eventType, publicName := toolPermissionPublicIdentity("webhook_propose", identity)
	if eventType != "agent.custom_tool_use" || publicName != "webhook_propose" {
		t.Fatalf("public identity = (%s, %s)", eventType, publicName)
	}
	req, raw, err := toolCallPublicPayload("cse_1", toolPermissionRequest{
		ToolName:  "webhook_propose",
		ToolUseID: "toolu_1",
		RequestID: "req_1",
		Input:     map[string]any{"name": "demo"},
	}, identity, perm, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if req.EventType != "agent.custom_tool_use" {
		t.Fatalf("req.EventType = %q", req.EventType)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["type"] != "agent.custom_tool_use" || payload["name"] != "webhook_propose" {
		t.Fatalf("payload = %#v", payload)
	}
	if _, hasEvalPerm := payload["evaluated_permission"]; hasEvalPerm {
		t.Fatalf("agent.custom_tool_use leaked evaluated_permission: %#v", payload)
	}
	if _, hasEval := payload["evaluation"]; hasEval {
		t.Fatalf("agent.custom_tool_use leaked evaluation: %#v", payload)
	}

	for _, deniedName := range []string{"unlisted_tool", "ant__forbidden", "RequestOAuth", "run_code"} {
		gotPerm, _ := resolveToolPermissionFromAgentSnapshot(snapshot, deniedName)
		if gotPerm != resolvedToolPermissionDeny {
			t.Fatalf("tool %q permission = %s, want deny", deniedName, gotPerm)
		}
	}

	for _, malformed := range []string{
		`{"tools":[{"type":"custom","name":"webhook_list"}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":null}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"type":"array"}}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"Type":"object"}}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"type":"object","Properties":{"mode":{"type":"string"}}}}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"type":"object","PROPERTIES":{"mode":{"type":"string"}}}}]}`,
	} {
		tools, err := runtimeRootToolsets(json.RawMessage(malformed))
		if err != nil {
			t.Fatal(err)
		}
		if got := runtimeCustomTools(tools); len(got) != 0 {
			t.Fatalf("malformed snapshot %s exposed runtime custom tools: %#v", malformed, got)
		}
		if gotPerm, _ := resolveToolPermissionFromAgentSnapshot(json.RawMessage(malformed), "webhook_list"); gotPerm != resolvedToolPermissionDeny {
			t.Fatalf("malformed snapshot %s permission = %s, want deny", malformed, gotPerm)
		}
	}

	for _, validSchema := range []string{
		`{"type":"object","TYPE":42,"properties":{"body":{}}}`,
		`{"type":"object","properties":{"Properties":{"type":"string"}}}`,
	} {
		mixedCaseRecord := db.CodeSession{Metadata: json.RawMessage(`{"config":{"tools":[{"type":"custom","name":"webhook_case","description":"Case sensitive schema","input_schema":` + validSchema + `}]}}`)}
		mixedCaseCtx, err := sessionContextFromCodeSession(mixedCaseRecord, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
		if err != nil {
			t.Fatal(err)
		}
		mixedCaseTools := mixedCaseCtx["custom_tools"].([]runtimeCustomTool)
		if len(mixedCaseTools) != 1 || mixedCaseTools[0].Name != "webhook_case" || string(mixedCaseTools[0].InputSchema) != validSchema {
			t.Fatalf("case-sensitive valid custom tool dropped for %s: %#v", validSchema, mixedCaseTools)
		}
	}

	bashPerm, bashIdentity := resolveToolPermissionFromAgentSnapshot(snapshot, "Bash")
	if bashPerm != resolvedToolPermissionAsk || bashIdentity.Kind != "agent_toolset" {
		t.Fatalf("built-in bash policy affected: (%s, %+v)", bashPerm, bashIdentity)
	}

	for _, ch := range []string{"中", "😀"} {
		for _, count := range []int{400, 513, 1024} {
			desc := strings.Repeat(ch, count)
			snap := json.RawMessage(`{"tools":[{"type":"custom","name":"unicode_tool","description":"` + desc + `","input_schema":{"type":"object"}}]}`)
			tools, err := runtimeRootToolsets(snap)
			if err != nil {
				t.Fatal(err)
			}
			if got := runtimeCustomTools(tools); len(got) != 1 || got[0].Name != "unicode_tool" {
				t.Fatalf("%d-rune (%q) description dropped from runtimeCustomTools: %#v", count, ch, got)
			}
			if p, _ := resolveToolPermissionFromAgentSnapshot(snap, "unicode_tool"); p != resolvedToolPermissionAllow {
				t.Fatalf("%d-rune (%q) description permission = %s, want allow", count, ch, p)
			}
		}
		overSnap := json.RawMessage(`{"tools":[{"type":"custom","name":"unicode_tool","description":"` + strings.Repeat(ch, 1025) + `","input_schema":{"type":"object"}}]}`)
		overTools, err := runtimeRootToolsets(overSnap)
		if err != nil {
			t.Fatal(err)
		}
		if got := runtimeCustomTools(overTools); len(got) != 0 {
			t.Fatalf("1025-rune (%q) description exposed: %#v", ch, got)
		}
		if p, _ := resolveToolPermissionFromAgentSnapshot(overSnap, "unicode_tool"); p != resolvedToolPermissionDeny {
			t.Fatalf("1025-rune (%q) description permission = %s, want deny", ch, p)
		}
	}
	dupSnap := json.RawMessage(`{"tools":[{"type":"custom","name":"get_weather","description":"a","input_schema":{"type":"object"}},{"type":"custom","name":"Get_Weather","description":"b","input_schema":{"type":"object"}}]}`)
	dupTools, err := runtimeRootToolsets(dupSnap)
	if err != nil {
		t.Fatal(err)
	}
	if got := runtimeCustomTools(dupTools); len(got) != 1 || got[0].Name != "get_weather" {
		t.Fatalf("case-insensitive duplicate custom tools not deduplicated: %#v", got)
	}
	if p, _ := resolveToolPermissionFromAgentSnapshot(dupSnap, "get_weather"); p != resolvedToolPermissionAllow {
		t.Fatalf("first case-duplicate spelling permission = %s, want allow", p)
	}
	if p, _ := resolveToolPermissionFromAgentSnapshot(dupSnap, "Get_Weather"); p != resolvedToolPermissionDeny {
		t.Fatalf("shadowed case-duplicate spelling permission = %s, want deny", p)
	}
}

func TestModelToolUsePayloadSkipsCustomTools(t *testing.T) {
	request := &ModelRequest{CodeSessionID: "cse_test"}
	tool := ModelRequestToolUse{ID: "toolu_custom", Name: "webhook_list", Input: json.RawMessage(`{}`)}
	identity := toolIdentity{Kind: "custom", ToolName: "webhook_list"}
	for _, external := range []bool{false, true} {
		event, err := modelToolUsePayload(request, tool, identity, resolvedToolPermissionAllow, external, time.Now())
		if err != nil || len(event) != 0 {
			t.Fatalf("custom tool model preview emitted early (external=%t): %s %v", external, event, err)
		}
	}
}

func TestNormalizeCustomToolResultContent(t *testing.T) {
	explicit := []selfHostedToolContent{{Type: "text", Text: `{"ok":true}`}}
	cases := []struct {
		toolName string
		content  []selfHostedToolContent
		isError  bool
		want     []selfHostedToolContent
	}{
		{"AskUserQuestion", nil, true, []selfHostedToolContent{{Type: "text", Text: "User declined to answer."}}},
		{"webhook_list", nil, true, []selfHostedToolContent{{Type: "text", Text: "Custom tool execution failed."}}},
		{"webhook_list", nil, false, []selfHostedToolContent{}},
		{"webhook_list", explicit, true, explicit},
	}
	for _, tc := range cases {
		got := normalizeCustomToolResultContent(tc.toolName, tc.content, tc.isError)
		if got == nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("normalizeCustomToolResultContent(%q, %#v, %t) = %#v, want %#v", tc.toolName, tc.content, tc.isError, got, tc.want)
		}
	}
}

type fakeToolPermissionDB struct {
	codeSession db.CodeSession
	thread      db.SessionThread
}

func (f fakeToolPermissionDB) GetCodeSession(context.Context, string) (db.CodeSession, bool, error) {
	return f.codeSession, true, nil
}

func (f fakeToolPermissionDB) GetSessionThread(context.Context, string, string, string) (db.SessionThread, error) {
	return f.thread, nil
}

func (f fakeToolPermissionDB) GetSessionCore(context.Context, string, string) (db.Session, bool, error) {
	return db.Session{}, false, nil
}

func TestDeniedChildCustomToolPublishesNoPublicCustomToolUse(t *testing.T) {
	parentID := "sthr_primary"
	childSnapshot := json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`)
	store := fakeToolPermissionDB{
		codeSession: db.CodeSession{ExternalID: "cse_1", WorkspaceUUID: "ws_1", SessionExternalID: "sesn_1", Status: "active"},
		thread:      db.SessionThread{ExternalID: "sthr_child", ParentThreadExternalID: &parentID, Status: "running", AgentSnapshot: childSnapshot},
	}

	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprintf("tool_available_%t", available), func(t *testing.T) {
			service := newTestService(t, nil)
			service.permissionDB = store
			sink := &brainModelEventSink{}
			service.SetPublicEventSink(sink)

			var decisions [][]byte
			service.controlResponseWriter = func(_ context.Context, _ string, _ int64, payload []byte, _, _, _ string, _ bool, _ *toolPermissionRequest, _ string) error {
				decisions = append(decisions, append([]byte(nil), payload...))
				return nil
			}

			avail := available
			payload := &workerControlRequestPayload{
				RequestID:       "req_child_1",
				SessionThreadID: "sthr_child",
				Request: workerPermissionRequest{
					Subtype: "can_use_tool", ToolName: "webhook_list", ToolUseID: "toolu_child_1",
					ToolAvailable: &avail, Input: map[string]any{},
				},
			}
			if err := service.handleToolPermissionRequest(t.Context(), "cse_1", 1, payload, EventMetadata{}); err != nil {
				t.Fatalf("handleToolPermissionRequest error = %v", err)
			}
			if len(sink.events) != 0 || sink.batches != 0 {
				t.Fatalf("denied child custom tool published public events: %d (%s)", len(sink.events), sink.events)
			}
			if len(decisions) != 1 {
				t.Fatalf("worker control responses = %d, want 1", len(decisions))
			}
			var decoded struct {
				Response struct {
					RequestID string `json:"request_id"`
					Response  struct {
						Behavior string `json:"behavior"`
					} `json:"response"`
				} `json:"response"`
			}
			if err := json.Unmarshal(decisions[0], &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.Response.RequestID != "req_child_1" || decoded.Response.Response.Behavior != "deny" {
				t.Fatalf("unexpected worker decision: %s", decisions[0])
			}
		})
	}

	builtinPayload := &workerControlRequestPayload{
		RequestID: "req_bash",
		Request: workerPermissionRequest{
			Subtype:   "can_use_tool",
			ToolName:  "Bash",
			ToolUseID: "toolu_bash",
			Input:     map[string]any{"command": "ls"},
		},
	}
	_, builtinEvents, err := toolPermissionPublicPayloads("cse_1", builtinPayload, EventMetadata{}, toolIdentity{Kind: "agent_toolset", ToolName: "bash"}, resolvedToolPermissionDeny)
	if err != nil || len(builtinEvents) != 1 {
		t.Fatalf("denied built-in public payloads = %d err=%v, want 1", len(builtinEvents), err)
	}
}
