package codesessions

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessSandboxToolsFollowBrainCatalog(t *testing.T) {
	tools, err := HarnessSandboxTools(db.Session{AgentSnapshot: json.RawMessage(`{"tools":[]}`)})
	if err != nil || len(tools) != 0 {
		t.Fatalf("unconfigured sandbox tools were offered: %+v, %v", tools, err)
	}

	tools, err = HarnessSandboxTools(db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{
		"type":"agent_toolset_20260401",
		"default_config":{"enabled":false},
		"configs":[
			{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}},
			{"name":"read","enabled":true,"permission_policy":{"type":"always_allow"}}
		]
	}]}`)})
	if err != nil || len(tools) != 1 || tools[0].Name != "Read" || tools[0].RemoteName != "read" || !json.Valid(tools[0].InputSchema) {
		t.Fatalf("sandbox tools did not follow the configured policies: %+v, %v", tools, err)
	}
}

func TestHarnessBashApproval(t *testing.T) {
	for _, tc := range []struct {
		policy   resolvedToolPermission
		decision string
		want     bool
	}{
		{resolvedToolPermissionAsk, "", false}, {resolvedToolPermissionAllow, "deny", false}, {resolvedToolPermissionDeny, "allow", false},
		{resolvedToolPermissionAsk, "allow", true}, {resolvedToolPermissionAuto, "allow", true}, {resolvedToolPermissionAllow, "", true},
	} {
		if got := harnessPermissionAllowsExecution(tc.policy, tc.decision); got != tc.want {
			t.Errorf("policy %s, decision %q: got %t", tc.policy, tc.decision, got)
		}
	}
	session := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)}
	tools, err := HarnessModelTools(session)
	if err != nil || len(tools) != 1 || tools[0].Name != "Bash" {
		t.Fatalf("model tools: %+v, %v", tools, err)
	}
}

func TestHarnessSandboxOutcome(t *testing.T) {
	lost := harnessSandboxResult(db.SandboxToolCall{State: "lost"})
	if !lost.Failed || lost.Text == "" {
		t.Fatalf("lost call has no error: %+v", lost)
	}
	const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	invalidImage := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"image"}]}`)})
	if !invalidImage.Failed {
		t.Fatalf("invalid image result passed as text: %+v", invalidImage)
	}
	validImage := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"image","data":"` + tinyPNG + `","mimeType":"image/png"}]}`)})
	if validImage.Failed || len(validImage.Media) != 1 || validImage.Media[0].MediaType != "image/png" || validImage.Media[0].Data != tinyPNG {
		t.Fatalf("valid image result = %+v", validImage)
	}
	payload, err := marshalHarnessToolResultPayload("cs_1", "root", db.HarnessTool{UUID: "tool-1", CallID: "call-1", Name: "Read"}, validImage)
	if err != nil || !strings.Contains(string(payload), `"type":"image"`) || !strings.Contains(string(payload), `"media_type":"image/png"`) {
		t.Fatalf("marshalHarnessToolResultPayload(image) = (%s, %v)", payload, err)
	}
	success := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"text","text":"hello"}]}`)})
	if success.Failed || success.Text != "hello" {
		t.Fatalf("unexpected tool result: %+v", success)
	}
}

func TestHarnessBashKeepsSandboxDiagnostics(t *testing.T) {
	stdout := "hello\n"
	success := `{"stdout":"hello\n","stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false}`
	for _, test := range []struct {
		name, tool, state, metadata, summary string
	}{
		{"failed call", "bash", "failed", success, success},
		{"nonzero exit", "bash", "failed", strings.Replace(success, `"exit_code":0`, `"exit_code":1`, 1), ""},
		{"truncated stdout", "bash", "succeeded", strings.Replace(success, `"stdout_truncated":false`, `"stdout_truncated":true`, 1), ""},
		{"stderr", "bash", "succeeded", strings.Replace(success, `"stderr":""`, `"stderr":"warning"`, 1), ""},
		{"mismatched summary", "bash", "succeeded", success, `{"stdout":"different"}`},
		{"missing status", "bash", "succeeded", `{"stdout":"hello\n"}`, ""},
		{"other tool", "read", "succeeded", success, success},
	} {
		t.Run(test.name, func(t *testing.T) {
			summary := test.summary
			if summary == "" {
				summary = test.metadata
			}
			call := sandboxBashTestCall(t, test.tool, test.state, stdout, test.metadata, summary)
			got := harnessSandboxResult(call)
			if got.Text != stdout+"\n"+summary || got.Failed != (test.state == "failed") {
				t.Fatalf("diagnostic was changed: %+v", got)
			}
		})
	}
}

func TestHarnessBashPreservesExactStdout(t *testing.T) {
	for _, test := range []struct {
		name, stdout, preview string
	}{
		{"whitespace", " hello\n\n", " hello\n\n"},
		{"empty", "", "(no output)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, err := json.Marshal(test.stdout)
			if err != nil {
				t.Fatal(err)
			}
			execution := `"stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false`
			metadata := `{"stdout":` + string(stdout) + "," + execution + "}"
			reordered := "{" + execution + `,"stdout":` + string(stdout) + "}"
			call := sandboxBashTestCall(t, "bash", "succeeded", test.preview, metadata, reordered)
			if got := harnessSandboxResult(call); got.Failed || got.Text != test.stdout {
				t.Fatalf("tool result = %+v, want stdout %q", got, test.stdout)
			}
		})
	}
}

func sandboxBashTestCall(t *testing.T, tool, state, preview, metadata, summary string) db.SandboxToolCall {
	t.Helper()
	result, err := json.Marshal(struct {
		Content           []ModelRequestContent `json:"content"`
		StructuredContent json.RawMessage       `json:"structuredContent"`
	}{
		Content:           []ModelRequestContent{{Type: "text", Text: &preview}, {Type: "text", Text: &summary}},
		StructuredContent: json.RawMessage(metadata),
	})
	if err != nil {
		t.Fatal(err)
	}
	return db.SandboxToolCall{ToolName: tool, State: state, Result: result}
}

func TestHarnessChoiceToolUsesExistingQuestionEvent(t *testing.T) {
	isQuestion := func(tool sandboxtools.Definition) bool { return tool.Name == sessioncontract.HarnessAskUserQuestion }
	tools, err := HarnessModelTools(db.Session{})
	if err != nil || slices.ContainsFunc(tools, isQuestion) {
		t.Fatalf("question tool was offered without explicit permission: %v", err)
	}
	snapshot := json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"ask_user_question","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)
	tools, err = HarnessModelTools(db.Session{AgentSnapshot: snapshot})
	if err != nil || !slices.ContainsFunc(tools, isQuestion) {
		t.Fatalf("enabled question tool is missing: %v", err)
	}
	for _, tool := range tools {
		if !json.Valid(tool.InputSchema) {
			t.Fatalf("invalid schema for %s", tool.Name)
		}
	}
	tool := ModelRequestToolUse{ID: "pick", Name: sessioncontract.HarnessAskUserQuestion,
		Input: json.RawMessage(`{"questions":[{"id":"color","question":"Pick a color","options":[{"label":"Blue"},{"label":"Green"}]},{"id":"tags","question":"Pick tags","multi_select":true,"options":[{"label":"Fast"},{"label":"Safe"}]},{"id":"notes","question":"Any notes?"}]}`)}
	if !validHarnessTools(ModelRequestResult{ToolUses: []ModelRequestToolUse{tool}, ToolUseIDs: []string{tool.ID}}) {
		t.Fatal("valid multi-question input was rejected")
	}
	duplicateIDTool := ModelRequestToolUse{ID: "dup", Name: sessioncontract.HarnessAskUserQuestion,
		Input: json.RawMessage(`{"questions":[{"id":"q1","question":"First?"},{"id":"q1","question":"Second?"}]}`)}
	if validHarnessTools(ModelRequestResult{ToolUses: []ModelRequestToolUse{duplicateIDTool}, ToolUseIDs: []string{duplicateIDTool.ID}}) {
		t.Fatal("duplicate question ids should be rejected")
	}
	request := &ModelRequest{CodeSessionID: "cse_test", harnessLease: &db.HarnessTurnLease{}}
	identity := toolIdentity{Kind: "agent_toolset", ToolName: "ask_user_question"}
	raw, err := modelToolUsePayload(request, tool, identity, resolvedToolPermissionAsk, false, time.Now().UTC())
	var event struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err != nil || json.Unmarshal(raw, &event) != nil || event.Type != "agent.custom_tool_use" || event.Name != sessioncontract.HarnessAskUserQuestion {
		t.Fatalf("question event was not published: %s, %v", raw, err)
	}
}

func TestHarnessToolOutcomeDenied(t *testing.T) {
	handler := &Handler{}
	withoutMessage, err := handler.harnessToolOutcome(t.Context(), db.CodeSession{}, db.SandboxToolCallScope{}, db.HarnessTool{
		Decision: "deny",
	})
	if err != nil || !withoutMessage.Failed || withoutMessage.Text != "The user denied this tool call." {
		t.Fatalf("denied tool without message = %+v, %v", withoutMessage, err)
	}
	withMessage, err := handler.harnessToolOutcome(t.Context(), db.CodeSession{}, db.SandboxToolCallScope{}, db.HarnessTool{
		Decision:    "deny",
		DenyMessage: "GATING_DONE",
	})
	if err != nil || !withMessage.Failed || withMessage.Text != "The user denied this tool call: GATING_DONE" {
		t.Fatalf("denied tool with message = %+v, %v", withMessage, err)
	}
}
