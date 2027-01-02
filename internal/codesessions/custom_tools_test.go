package codesessions

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func testCustomToolEntry(name, description, schema string) string {
	return `{"type":"custom","name":` + string(mustMarshalJSON(name)) + `,"description":` + string(mustMarshalJSON(description)) + `,"input_schema":` + schema + `}`
}

func mustMarshalJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func testToolsSnapshot(entries ...string) json.RawMessage {
	return json.RawMessage(`{"tools":[` + strings.Join(entries, ",") + `]}`)
}

func testRuntimeCustomToolsFromRecord(t *testing.T, record db.CodeSession) []runtimeCustomTool {
	t.Helper()
	ctx, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{}, config.Config{}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	tools, ok := ctx["custom_tools"].([]runtimeCustomTool)
	if !ok || tools == nil {
		t.Fatalf("custom_tools = %#v, want non-nil []runtimeCustomTool", ctx["custom_tools"])
	}
	return tools
}

func TestRuntimeCustomToolsAndSessionContext(t *testing.T) {
	emptyRecord := db.CodeSession{Metadata: json.RawMessage(`{"config":{"tools":[]}}`)}
	if got := testRuntimeCustomToolsFromRecord(t, emptyRecord); len(got) != 0 {
		t.Fatalf("empty custom_tools = %#v, want empty", got)
	}

	schema := `{"type":"object","properties":{"subjectFrom":{"type":["string","null"]},"fixtures":{"type":"array","minItems":1,"maxItems":10,"items":{"type":"object","properties":{"body":{}}}}},"required":["fixtures"]}`
	record := db.CodeSession{Metadata: json.RawMessage(`{"config":` + string(testToolsSnapshot(
		`{"type":"agent_toolset_20260401","default_config":{"enabled":true}}`,
		testCustomToolEntry("webhook_propose", "Propose webhook", schema),
		testCustomToolEntry("ant__forbidden", "Legacy invalid", `{"type":"object"}`),
		testCustomToolEntry("RequestOAuth", "Legacy oauth", `{"type":"object"}`),
		testCustomToolEntry("run_code", "Legacy dsh", `{"type":"object"}`),
	)) + `}`)}
	customTools := testRuntimeCustomToolsFromRecord(t, record)
	if len(customTools) != 1 || customTools[0].Name != "webhook_propose" || string(customTools[0].InputSchema) != schema {
		t.Fatalf("custom_tools = %#v", customTools)
	}

	refreshed, err := codeSessionWithToolSnapshot(record, json.RawMessage(`{"tools":[`+testCustomToolEntry("webhook_list", "List webhooks", `{"type":"object"}`)+`],"mcp_servers":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if refreshedTools := testRuntimeCustomToolsFromRecord(t, refreshed); len(refreshedTools) != 1 || refreshedTools[0].Name != "webhook_list" {
		t.Fatalf("refreshed custom_tools = %#v", refreshedTools)
	}
}

func TestCustomToolPermissionResolutionAndPublicPayload(t *testing.T) {
	snapshot := testToolsSnapshot(
		`{"type":"agent_toolset_20260401","configs":[{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}}]}`,
		testCustomToolEntry("webhook_propose", "Propose webhook", `{"type":"object"}`),
		testCustomToolEntry("ant__forbidden", "Legacy invalid", `{"type":"object"}`),
		testCustomToolEntry("RequestOAuth", "Legacy oauth", `{"type":"object"}`),
		testCustomToolEntry("run_code", "Legacy dsh", `{"type":"object"}`),
	)

	perm, identity := resolveToolPermissionFromAgentSnapshot(snapshot, "webhook_propose")
	if perm != resolvedToolPermissionAllow || identity.Kind != "custom" || identity.ToolName != "webhook_propose" {
		t.Fatalf("custom tool permission = (%s, %+v)", perm, identity)
	}
	if eventType, publicName := toolPermissionPublicIdentity("webhook_propose", identity); eventType != "agent.custom_tool_use" || publicName != "webhook_propose" {
		t.Fatalf("public identity = (%s, %s)", eventType, publicName)
	}
	req, raw, err := toolCallPublicPayload("cse_1", toolPermissionRequest{
		ToolName: "webhook_propose", ToolUseID: "toolu_1", RequestID: "req_1", Input: map[string]any{"name": "demo"},
	}, identity, perm, time.Now().UTC())
	if err != nil || req.EventType != "agent.custom_tool_use" {
		t.Fatalf("toolCallPublicPayload = (%+v, %v)", req, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["type"] != "agent.custom_tool_use" || payload["name"] != "webhook_propose" {
		t.Fatalf("payload = %#v", payload)
	}
	for _, forbidden := range []string{"evaluated_permission", "evaluation"} {
		if _, leaked := payload[forbidden]; leaked {
			t.Fatalf("agent.custom_tool_use leaked %s: %#v", forbidden, payload)
		}
	}

	for _, deniedName := range []string{"unlisted_tool", "ant__forbidden", "RequestOAuth", "run_code"} {
		if gotPerm, _ := resolveToolPermissionFromAgentSnapshot(snapshot, deniedName); gotPerm != resolvedToolPermissionDeny {
			t.Fatalf("tool %q permission = %s, want deny", deniedName, gotPerm)
		}
	}

	for _, malformed := range []json.RawMessage{
		json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list"}]}`),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `null`)),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `{"type":"array"}`)),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `{"Type":"object"}`)),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `{"type":"object","Properties":{"mode":{"type":"string"}}}`)),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `{"type":"object","PROPERTIES":{"mode":{"type":"string"}}}`)),
		testToolsSnapshot(testCustomToolEntry("webhook_list", "d", `{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}`)),
	} {
		tools, err := runtimeRootToolsets(malformed)
		if err != nil {
			t.Fatal(err)
		}
		if got := runtimeCustomTools(tools); len(got) != 0 {
			t.Fatalf("malformed snapshot %s exposed runtime custom tools: %#v", malformed, got)
		}
		if gotPerm, _ := resolveToolPermissionFromAgentSnapshot(malformed, "webhook_list"); gotPerm != resolvedToolPermissionDeny {
			t.Fatalf("malformed snapshot %s permission = %s, want deny", malformed, gotPerm)
		}
	}

	for _, validSchema := range []string{
		`{"type":"object","TYPE":42,"properties":{"body":{}}}`,
		`{"type":"object","properties":{"Properties":{"type":"string"}}}`,
	} {
		rec := db.CodeSession{Metadata: json.RawMessage(`{"config":` + string(testToolsSnapshot(testCustomToolEntry("webhook_case", "Case sensitive", validSchema))) + `}`)}
		got := testRuntimeCustomToolsFromRecord(t, rec)
		if len(got) != 1 || got[0].Name != "webhook_case" || string(got[0].InputSchema) != validSchema {
			t.Fatalf("case-sensitive valid custom tool dropped for %s: %#v", validSchema, got)
		}
	}

	if bashPerm, bashIdentity := resolveToolPermissionFromAgentSnapshot(snapshot, "Bash"); bashPerm != resolvedToolPermissionAsk || bashIdentity.Kind != "agent_toolset" {
		t.Fatalf("built-in bash policy affected: (%s, %+v)", bashPerm, bashIdentity)
	}

	for _, ch := range []string{"中", "😀"} {
		for _, tc := range []struct {
			count     int
			wantCount int
			wantPerm  resolvedToolPermission
		}{
			{400, 1, resolvedToolPermissionAllow},
			{513, 1, resolvedToolPermissionAllow},
			{1024, 1, resolvedToolPermissionAllow},
			{1025, 0, resolvedToolPermissionDeny},
		} {
			snap := testToolsSnapshot(testCustomToolEntry("unicode_tool", strings.Repeat(ch, tc.count), `{"type":"object"}`))
			tools, err := runtimeRootToolsets(snap)
			if err != nil {
				t.Fatal(err)
			}
			if got := runtimeCustomTools(tools); len(got) != tc.wantCount {
				t.Fatalf("%d-rune (%q) runtimeCustomTools len = %d, want %d", tc.count, ch, len(got), tc.wantCount)
			}
			if p, _ := resolveToolPermissionFromAgentSnapshot(snap, "unicode_tool"); p != tc.wantPerm {
				t.Fatalf("%d-rune (%q) permission = %s, want %s", tc.count, ch, p, tc.wantPerm)
			}
		}
	}

	dupSnap := testToolsSnapshot(
		testCustomToolEntry("get_weather", "a", `{"type":"object"}`),
		testCustomToolEntry("Get_Weather", "b", `{"type":"object"}`),
	)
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

func TestChildCustomToolPermissionIsDeniedWithoutPublicEvent(t *testing.T) {
	childSnapshot := testToolsSnapshot(testCustomToolEntry("webhook_list", "List", `{"type":"object"}`))
	perm, identity := resolveChildThreadToolPermission(childSnapshot, "webhook_list")
	if perm != resolvedToolPermissionDeny || identity.Kind != "custom" || !isDeniedCustomTool(identity, perm) {
		t.Fatalf("child custom tool = (%s, %+v), want denied custom", perm, identity)
	}
	if emptyPerm, _ := resolveChildThreadToolPermission(nil, "webhook_list"); emptyPerm != resolvedToolPermissionDeny {
		t.Fatalf("empty child snapshot permission = %s, want deny", emptyPerm)
	}

	builtinPayload := &workerControlRequestPayload{
		RequestID: "req_bash",
		Request: workerPermissionRequest{
			Subtype: "can_use_tool", ToolName: "Bash", ToolUseID: "toolu_bash", Input: map[string]any{"command": "ls"},
		},
	}
	_, builtinEvents, err := toolPermissionPublicPayloads("cse_1", builtinPayload, EventMetadata{}, toolIdentity{Kind: "agent_toolset", ToolName: "bash"}, resolvedToolPermissionDeny)
	if err != nil || len(builtinEvents) != 1 {
		t.Fatalf("denied built-in public payloads = %d err=%v, want 1", len(builtinEvents), err)
	}
}
