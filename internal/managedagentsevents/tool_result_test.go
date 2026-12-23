package managedagentsevents

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestToolResultEvent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
		want   string
	}{
		{"mcp__server__read", true, `{"id":"event","type":"agent.mcp_tool_result","mcp_tool_use_id":"use","content":[{"type":"text","text":""}],"is_error":true,"processed_at":"1970-01-01T00:00:00Z"}`},
		{"Read", false, `{"id":"event","type":"agent.tool_result","tool_use_id":"use","content":[{"type":"text","text":""}],"is_error":false,"_owner_session_thread_id":"child"}`},
	} {
		event := NewToolResultEvent("event", "use", tc.name, sessioncontract.HarnessToolResult{Failed: tc.failed})
		if tc.failed {
			event.ProcessedAt = time.Unix(0, 0).UTC()
		} else {
			event.OwnerThreadID = "child"
		}
		raw, err := json.Marshal(event)
		if err != nil || string(raw) != tc.want {
			t.Fatalf("%s: %s %v", tc.name, raw, err)
		}
	}
}
