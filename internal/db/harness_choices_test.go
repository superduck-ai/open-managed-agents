package db

import (
	"errors"
	"testing"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestMatchBlockingToolsRequiresExactEventID(t *testing.T) {
	codeSessionID := "cse_exact"
	readID := maevents.ToolUseEventID(codeSessionID, "toolu_read", "")
	bashID := maevents.ToolUseEventID(codeSessionID, "toolu_bash", "")
	askID := maevents.ToolUseEventID(codeSessionID, "toolu_ask", "")
	tools := []HarnessTool{
		{CallID: "toolu_read", Name: "Read"},
		{CallID: "toolu_bash", Name: "Bash", ApprovalRequired: true},
		{CallID: "toolu_ask", Name: sessioncontract.HarnessAskUserQuestion},
	}

	matched, err := matchBlockingTools(codeSessionID, "", tools, []SessionEvent{
		{ExternalID: readID, EventType: "agent.tool_use"},
		{ExternalID: bashID, EventType: "agent.tool_use"},
		{ExternalID: askID, EventType: "agent.custom_tool_use"},
	})
	if err != nil {
		t.Fatalf("matchBlockingTools failed: %v", err)
	}
	if len(matched) != 2 || matched[0].tool.CallID != "toolu_bash" || matched[0].event.ExternalID != bashID ||
		matched[1].tool.CallID != "toolu_ask" || matched[1].event.ExternalID != askID {
		t.Fatalf("matched blocking tools = %+v", matched)
	}

	childThreadID := "sthr_child_approval"
	childBashID := maevents.ToolUseEventID(codeSessionID, "toolu_bash", childThreadID)
	crossPostedBashID := maevents.DerivedPrimarySessionEventID(codeSessionID, childBashID, "agent.tool_use")
	childMatched, err := matchBlockingTools(codeSessionID, childThreadID, tools[1:2], []SessionEvent{
		{ExternalID: childBashID, EventType: "agent.tool_use"},
		{ExternalID: crossPostedBashID, EventType: "agent.tool_use"},
	})
	if err != nil || len(childMatched) != 1 || childMatched[0].event.ExternalID != crossPostedBashID {
		t.Fatalf("child cross-posted match = %+v, %v", childMatched, err)
	}

	_, err = matchBlockingTools(codeSessionID, "", tools[:2], []SessionEvent{
		{ExternalID: readID, EventType: "agent.tool_use"},
	})
	if !errors.Is(err, ErrInvalidState) {
		t.Fatalf("missing approval event error = %v, want ErrInvalidState", err)
	}

	_, err = matchBlockingTools(codeSessionID, "", tools[2:], []SessionEvent{
		{ExternalID: askID, EventType: "agent.tool_use"},
	})
	if !errors.Is(err, ErrInvalidState) {
		t.Fatalf("wrong event type error = %v, want ErrInvalidState", err)
	}
}
