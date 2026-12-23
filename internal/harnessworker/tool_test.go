package harnessworker

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/systemprompt"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessContinuationRequiresDurableToolResults(t *testing.T) {
	tools := []db.HarnessTool{
		{UUID: "tool-1", MessageID: "msg-1", CallIndex: 0, CallID: "call-1", Name: "Read", Result: new("ok")},
		{UUID: "tool-2", MessageID: "msg-1", CallIndex: 1, CallID: "call-2", Name: "Read"},
	}
	if _, err := continuationFromTools("tool-2", tools); err == nil {
		t.Fatal("continued before every tool result in the batch was persisted")
	}
	if _, err := continuationFromTools("tool-1", tools); err == nil {
		t.Fatal("continued with an incomplete sibling tool in the same batch")
	}
}

func TestHarnessContinuationPassesOrderedBatchResultsToNextStep(t *testing.T) {
	tools := []db.HarnessTool{
		{UUID: "tool-0", MessageID: "msg-0", CallIndex: 0, CallID: "call-0", Name: "Glob", Result: new("prior")},
		{UUID: "tool-2", MessageID: "msg-1", CallIndex: 1, CallID: "call-2", Name: "Read", Result: new("second file missing"), Failed: true},
		{UUID: "tool-1", MessageID: "msg-1", CallIndex: 0, CallID: "call-1", Name: "Read", Result: new("first file")},
	}
	continuation, err := continuationFromTools("tool-2", tools)
	if err != nil || continuation.ToolCount != 3 {
		t.Fatalf("continuation = %+v, %v", continuation, err)
	}
	got := continuation.stepInputs("session")
	want := []cloudharness.StepInput{
		{
			Message: cloudharness.InputMessage{GroupID: "session", Content: cloudharness.ToolResult{CallID: "call-1", Text: "first file"}},
			DedupID: "tool-1:result",
		},
		{
			Message: cloudharness.InputMessage{GroupID: "session", Content: cloudharness.ToolResult{CallID: "call-2", Text: "second file missing", Failed: true}},
			DedupID: "tool-2:result",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("step inputs = %+v, want %+v", got, want)
	}
}

func TestHarnessContinuationPreservesToolMediaAttachmentMetadata(t *testing.T) {
	tools := []db.HarnessTool{
		{
			UUID:      "tool-img",
			MessageID: "msg-img",
			CallIndex: 0,
			CallID:    "call-img",
			Name:      "Read",
			Result:    new("Read image"),
			Media: []sessioncontract.HarnessToolMedia{{
				MediaType:        "image/png",
				AttachmentSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SizeBytes:        18000,
				Width:            2000,
				Height:           1692,
			}},
		},
	}
	continuation, err := continuationFromTools("tool-img", tools)
	if err != nil {
		t.Fatal(err)
	}
	got := continuation.stepInputs("session")[0].Message.Content.(cloudharness.ToolResult)
	if len(got.Media) != 1 || got.Media[0].AttachmentSHA256 != tools[0].Media[0].AttachmentSHA256 || got.Media[0].SizeBytes != 18000 || got.Media[0].Width != 2000 || got.Media[0].Height != 1692 {
		t.Fatalf("continuation media lost attachment metadata: %+v", got.Media)
	}
}

func TestComposeToolStepPreservesOrderAndSkipsMCPFetchWhenUnconfigured(t *testing.T) {
	pipeline, err := cloudharness.NewExtensionBuilder().
		Use(systemprompt.New(systemprompt.Config{
			ToolOrder: systemprompt.DefaultSandboxToolOrder(),
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	session := db.Session{
		AgentSnapshot: json.RawMessage(`{
			"tools": [{"type": "agent_toolset_20260401", "configs": [{"name": "ask_user_question", "enabled": true}]}],
			"skills": [{"skill_id": "skill_1", "type": "custom"}]
		}`),
	}
	mcpFetched := false
	step, instructions, err := composeToolStep(t.Context(), pipeline.Tools(), session, db.HarnessTurnClaim{}, func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		mcpFetched = true
		return sessioncontract.HarnessMCPToolsResponse{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if mcpFetched {
		t.Fatal("expected MCP fetch to be skipped when snapshot has no MCP servers")
	}
	if len(instructions) != 0 {
		t.Fatalf("unexpected MCP instructions: %+v", instructions)
	}
	var names []string
	for _, s := range step.Schemas() {
		names = append(names, s.Name)
	}
	wantPrefix := []string{"Bash", "Read", "Write", "Edit", "Grep", "Glob", "AskUserQuestion", "web_fetch", "web_search", "skill"}
	if !slices.Equal(names, wantPrefix) {
		t.Fatalf("tool order = %v, want %v", names, wantPrefix)
	}

	sessionWithMCP := db.Session{
		AgentSnapshot: json.RawMessage(`{
			"tools": [{"type": "agent_toolset_20260401", "configs": [{"name": "ask_user_question", "enabled": true}]}],
			"mcp_servers": [{"name": "docs", "type": "url", "url": "https://example.com/mcp"}]
		}`),
	}
	stepWithMCP, instructionsWithMCP, err := composeToolStep(t.Context(), pipeline.Tools(), sessionWithMCP, db.HarnessTurnClaim{}, func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return sessioncontract.HarnessMCPToolsResponse{
			Tools: []sessioncontract.HarnessMCPToolDefinition{{
				Name:        "mcp__docs__search",
				Description: "Search docs",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
			ServerInstructions: []sessioncontract.HarnessMCPServerInstruction{{
				ServerName:   "docs",
				Instructions: "Use docs search.",
			}},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(instructionsWithMCP) != 1 || instructionsWithMCP[0].ServerName != "docs" {
		t.Fatalf("unexpected MCP instructions = %+v", instructionsWithMCP)
	}
	var mcpNames []string
	for _, s := range stepWithMCP.Schemas() {
		mcpNames = append(mcpNames, s.Name)
	}
	wantWithMCP := []string{"Bash", "Read", "Write", "Edit", "Grep", "Glob", "AskUserQuestion", "web_fetch", "web_search", "mcp__docs__search"}
	if !slices.Equal(mcpNames, wantWithMCP) {
		t.Fatalf("tool order with MCP = %v, want %v", mcpNames, wantWithMCP)
	}
}

func TestHarnessContinuationRejectsAmbiguousBatch(t *testing.T) {
	first := db.HarnessTool{UUID: "first", CallID: "a", MessageID: "assistant", Result: new("ok")}
	for _, second := range []db.HarnessTool{
		{UUID: "second", CallID: "b", MessageID: "assistant", CallIndex: 0, Result: new("also ok")},
		{UUID: "second", CallID: "b", MessageID: "assistant", CallIndex: 2, Result: new("gap")},
		{UUID: "first", CallID: "b", MessageID: "assistant", CallIndex: 1, Result: new("duplicate tool")},
		{UUID: "second", CallID: "a", MessageID: "assistant", CallIndex: 1, Result: new("duplicate call")},
	} {
		if _, err := continuationFromTools(first.UUID, []db.HarnessTool{first, second}); err == nil {
			t.Errorf("accepted ambiguous sibling: %+v", second)
		}
	}
}
