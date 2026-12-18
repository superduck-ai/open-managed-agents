package agents

import (
	"encoding/json"
	"testing"
)

func TestCustomToolsRejectReservedPrefixesAndBuiltins(t *testing.T) {
	for _, name := range []string{
		"mcp__", "mcp__reserved", "mcp__peer__read",
		"ant__", "ant__probe",
		"Bash", "Read", "Write", "Edit", "Glob", "Grep", "WebFetch", "WebSearch", "AskUserQuestion", "GetPortURL",
		"bash", "read", "write", "edit", "glob", "grep", "web_fetch", "web_search", "ask_user_question", "get_port_url",
	} {
		tools, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": "owned validation test", "input_schema": map[string]any{"type": "object"}}})
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err == nil {
			t.Fatalf("reserved custom tool %q accepted", name)
		}
	}
}

func TestAgentToolsetConfigsPreserveDeclaredLength(t *testing.T) {
	tools, _ := json.Marshal([]map[string]any{{"type": "agent_toolset_20260401", "configs": []map[string]any{{"name": "read", "enabled": true}}}})
	normalized, err := normalizeTools(tools, json.RawMessage(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	var parsed []struct {
		Configs []map[string]any `json:"configs"`
	}
	if err := json.Unmarshal(normalized, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 1 || len(parsed[0].Configs) != 1 || parsed[0].Configs[0]["name"] != "read" {
		t.Fatalf("normalized configs = %s, want single declared read entry", normalized)
	}
}

func TestCustomToolsPermitOrdinaryNamesContainingMCPLetters(t *testing.T) {
	for _, name := range []string{"mcp_weather", "weather_mcp__", "get_weather"} {
		tools, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": "owned validation test", "input_schema": map[string]any{"type": "object"}}})
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err != nil {
			t.Fatalf("ordinary custom tool %q error = %v", name, err)
		}
	}
}
