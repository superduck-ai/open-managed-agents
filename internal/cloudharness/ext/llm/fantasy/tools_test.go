package fantasy

import (
	"encoding/json"
	"testing"

	fantasysdk "charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestProjectToolsRejectsInvalidSchemaAndProjectsToolStep(t *testing.T) {
	if _, err := ProjectTools([]harness.ToolSchema{{Name: "broken", InputSchema: json.RawMessage(`{invalid`)}}); err == nil {
		t.Fatal("expected error for invalid JSON input schema")
	}
	if tools, err := ProjectToolStep(nil); err != nil || len(tools) != 0 {
		t.Fatalf("ProjectToolStep(nil) = (%+v, %v), want empty", tools, err)
	}

	registry := harness.NewToolRegistry()
	if err := registry.Register(harness.ToolDefinition{
		Name:        "Bash",
		Description: "Run shell command",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`),
		Pool:        harness.ToolPoolSandbox,
		Guidance: &harness.ToolGuidance{
			Order: 100,
			Text:  "Host only guidance",
		},
	}); err != nil {
		t.Fatal(err)
	}
	projected, err := ProjectToolStep(registry.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 {
		t.Fatalf("projected len = %d, want 1", len(projected))
	}
	fn, ok := projected[0].(fantasysdk.FunctionTool)
	if !ok || fn.Name != "Bash" || fn.Description != "Run shell command" || fn.InputSchema["type"] != "object" {
		t.Fatalf("unexpected projected tool: %#v", projected[0])
	}
}
