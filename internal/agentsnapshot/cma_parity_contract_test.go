package agentsnapshot

import (
	"encoding/json"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestFromAgentEmitsExecutionIdentity(t *testing.T) {
	raw, err := FromAgent(db.Agent{
		ExternalID:     "agent_snap_1",
		CurrentVersion: 1,
		Name:           "snap-agent",
		Model:          json.RawMessage(`{"id":"default/claude-sonnet-4-6","speed":"standard"}`),
		MCPServers:     json.RawMessage(`[]`),
		Metadata:       json.RawMessage(`{}`),
		Skills:         json.RawMessage(`[]`),
		Tools:          json.RawMessage(`[]`),
	})
	if err != nil {
		t.Fatalf("FromAgent: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	identity, ok := decoded["execution_identity"].(map[string]any)
	if !ok || identity["type"] != "service_account" {
		t.Fatalf("snapshot execution_identity = %#v, want {\"type\":\"service_account\"}", decoded["execution_identity"])
	}
}
