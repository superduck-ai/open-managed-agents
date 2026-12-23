package codesessions

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessStepRejectsMissingToolList(t *testing.T) {
	request := previewTestRequest()
	call := harness.ToolCall{ID: "a", Name: "Read", Arguments: `{}`}
	final := HarnessModelFinal{Next: HarnessModelTool, AssistantBlocks: []harness.AssistantBlock{harness.ToolCallAssistantBlock(call)}}
	phase, events, commit, err := captureAssistantStep(t, request, final)
	if !errors.Is(err, ErrProtocol) || phase != db.HarnessModelError || len(events) != 1 || commit != nil {
		t.Fatalf("missing tool list: phase=%v events=%d commit=%v err=%v", phase, len(events), commit != nil, err)
	}
}

func TestHarnessStepRejectsConflictingCalls(t *testing.T) {
	first := harness.ToolCall{ID: "a", Name: "Read", Arguments: `{"file_path":"a"}`}
	second := harness.ToolCall{ID: "b", Name: "Read", Arguments: `{"file_path":"b"}`}
	for _, calls := range [][]harness.ToolCall{
		{second, first}, {first}, {first, first},
		{first, {ID: "b", Name: "Glob", Arguments: second.Arguments}},
		{first, {ID: "b", Name: "Read", Arguments: first.Arguments}},
	} {
		request := previewTestRequest()
		final := HarnessModelFinal{Next: HarnessModelTool, Calls: []harness.ToolCall{first, second}}
		for _, call := range calls {
			final.AssistantBlocks = append(final.AssistantBlocks, harness.ToolCallAssistantBlock(call))
		}
		step, err := deriveHarnessStep(request, final.requestResult(request))
		if err != nil || !errors.Is(step.rejection, ErrProtocol) || step.result.ErrorType != "invalid_response" || step.transition != nil || len(step.result.ToolUses) != 0 || len(step.result.ToolUseIDs) != 0 {
			t.Fatalf("conflicting calls accepted: %+v err=%v", calls, err)
		}
	}
}

func TestHarnessToolCompletionRejectsUnrelatedExecution(t *testing.T) {
	tool := db.HarnessTool{UUID: "tool", SandboxCallUUID: new("execution")}
	event := db.HarnessToolEvent{ToolUUID: "tool", CodeSessionUUID: "code", CallUUID: "execution", Attempt: 2}
	call := db.SandboxToolCall{UUID: "execution", ExternalID: "tool", CodeSessionUUID: "code", Attempt: 2}
	for _, change := range []func(*db.SandboxToolCall){
		func(c *db.SandboxToolCall) { c.Attempt-- },
		func(c *db.SandboxToolCall) { c.ExternalID = "sibling" },
		func(c *db.SandboxToolCall) { c.CodeSessionUUID = "other" },
		func(c *db.SandboxToolCall) { c.UUID = "previous" },
	} {
		other := call
		change(&other)
		if matchesSandboxCompletion(event, tool, other) {
			t.Fatal("accepted unrelated execution")
		}
	}
	if !matchesSandboxCompletion(event, tool, call) {
		t.Fatal("rejected current sandbox execution")
	}
	event.CallUUID = tool.UUID
	inspection := db.HarnessToolEventInspection{Tool: tool, Turn: db.HarnessTurnRef{UUID: "turn", SessionUUID: "session", ThreadUUID: "child"}}
	mcp := db.HarnessMCPToolCall{ToolUUID: "tool", CodeSessionUUID: "code", SessionUUID: "session", ThreadUUID: "child", ExecutionTurnUUID: "old"}
	if matchesMCPCompletion(event, inspection, mcp) {
		t.Fatal("accepted stale MCP turn")
	}
	mcp.ExecutionTurnUUID = "turn"
	if !matchesMCPCompletion(event, inspection, mcp) {
		t.Fatal("rejected current MCP execution")
	}
	mcp.ThreadUUID = "session"
	if matchesMCPCompletion(event, inspection, mcp) {
		t.Fatal("accepted sibling MCP result")
	}
}

func TestHarnessToolOutcomeProjectsOneSnapshot(t *testing.T) {
	if _, _, err := (HarnessToolOutcome{}).Project("code"); !errors.Is(err, ErrProtocol) {
		t.Fatal("accepted missing tool identity")
	}
	for _, tc := range []struct{ name, thread, kind string }{
		{"Read", "root", "agent.tool_result"},
		{"mcp__github__list_issues", "child", "agent.mcp_tool_result"},
		{sessioncontract.HarnessSkillTool, "root", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := sessioncontract.HarnessToolResult{Text: "output\n", Failed: true, Media: []sessioncontract.HarnessToolMedia{{Data: "original", MediaType: "image/png"}}}
			outcome := newHarnessToolOutcome(tc.thread, db.HarnessTool{UUID: "tool", CallID: "provider", Name: tc.name}, input)
			input.Media[0].Data = "changed"
			result, raw, err := outcome.Project("code")
			if err != nil || outcome.ToolUUID() != "tool" || result.Media[0].Data != "original" || result.Text != "output\n" || !result.Failed {
				t.Fatalf("result = %+v, %v", result, err)
			}
			if tc.kind == "" {
				if len(raw) != 0 {
					t.Fatal("skill result exposed")
				}
				return
			}
			var event maevents.ToolResultEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			owner := tc.thread
			if owner == "root" {
				owner = ""
			}
			wantID := maevents.ToolUseEventID("code", "provider", owner)
			if event.ID != maevents.StablePublicEventID("code", "tool:result") || event.Type != tc.kind || event.OwnerThreadID != owner || event.IsError != result.Failed || len(event.Content) != 2 || *event.Content[0].Text != result.Text || event.Content[1].Source.Data != result.Media[0].Data {
				t.Fatalf("event = %s", raw)
			}
			if tc.kind == "agent.mcp_tool_result" {
				if event.ToolUseID != "" || event.MCPToolUseID != wantID {
					t.Fatal("incorrect MCP identity")
				}
			} else if event.MCPToolUseID != "" || event.ToolUseID != wantID {
				t.Fatal("incorrect tool identity")
			}
			result.Media[0].Data = "replaced"
			_, second, err := outcome.Project("code")
			if err != nil || !bytes.Equal(raw, second) {
				t.Fatal("repeated projection drifted")
			}
		})
	}
}

func TestHarnessStepAcceptsMatchingToolBlocks(t *testing.T) {
	first := harness.ToolCall{ID: "a", Name: "Read", Arguments: `{"file_path":"a"}`}
	second := harness.ToolCall{ID: "b", Name: "Read", Arguments: `{"file_path":"b"}`}
	request := previewTestRequest()
	final := HarnessModelFinal{Next: HarnessModelTool, Calls: []harness.ToolCall{first, second}, Blocks: []HarnessModelBlock{{Text: "reading"}}, AssistantBlocks: []harness.AssistantBlock{harness.TextAssistantBlock("reading"), harness.ToolCallAssistantBlock(first), harness.ToolCallAssistantBlock(second)}}
	step, err := deriveHarnessStep(request, final.requestResult(request))
	if err != nil || step.transition == nil || !slices.Equal(step.result.ToolUseIDs, []string{"a", "b"}) {
		t.Fatalf("step failed: %+v %v", step, err)
	}
	pending, ok := step.transition.Pending.(harness.ToolWork)
	if !ok || !slices.Equal(pending.Calls, final.Calls) {
		t.Fatal("tool order changed")
	}
}
