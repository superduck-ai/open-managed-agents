package codesessions

import (
	"encoding/json"
	"reflect"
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
	snapshot := json.RawMessage(`{
		"tools": [
			{
				"type": "agent_toolset_20260401",
				"configs": [{"name": "bash", "enabled": true, "permission_policy": {"type": "always_ask"}}]
			},
			{
				"type": "custom",
				"name": "webhook_propose",
				"description": "Propose webhook",
				"input_schema": {"type": "object"}
			},
			{
				"type": "custom",
				"name": "ant__forbidden",
				"description": "Legacy invalid",
				"input_schema": {"type": "object"}
			},
			{
				"type": "custom",
				"name": "RequestOAuth",
				"description": "Legacy oauth",
				"input_schema": {"type": "object"}
			},
			{
				"type": "custom",
				"name": "run_code",
				"description": "Legacy dsh",
				"input_schema": {"type": "object"}
			}
		]
	}`)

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

	bashPerm, bashIdentity := resolveToolPermissionFromAgentSnapshot(snapshot, "Bash")
	if bashPerm != resolvedToolPermissionAsk || bashIdentity.Kind != "agent_toolset" {
		t.Fatalf("built-in bash policy affected: (%s, %+v)", bashPerm, bashIdentity)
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
	askErr := normalizeCustomToolResultContent("AskUserQuestion", nil, true)
	if !reflect.DeepEqual(askErr, []selfHostedToolContent{{Type: "text", Text: "User declined to answer."}}) {
		t.Fatalf("askErr = %#v", askErr)
	}
	customErr := normalizeCustomToolResultContent("webhook_list", nil, true)
	if !reflect.DeepEqual(customErr, []selfHostedToolContent{{Type: "text", Text: "Custom tool execution failed."}}) {
		t.Fatalf("customErr = %#v", customErr)
	}
	emptyOK := normalizeCustomToolResultContent("webhook_list", nil, false)
	if emptyOK == nil || len(emptyOK) != 0 {
		t.Fatalf("emptyOK = %#v, want non-nil empty slice", emptyOK)
	}
	explicit := []selfHostedToolContent{{Type: "text", Text: `{"ok":true}`}}
	if got := normalizeCustomToolResultContent("webhook_list", explicit, true); !reflect.DeepEqual(got, explicit) {
		t.Fatalf("explicit error content mutated: %#v", got)
	}
}
