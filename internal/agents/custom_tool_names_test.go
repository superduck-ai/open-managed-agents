package agents

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCustomToolsRejectReservedMCPPrefix(t *testing.T) {
	for _, name := range []string{"mcp__", "mcp__reserved", "mcp__peer__read", "MCP__upper", "Mcp__mixed"} {
		tools, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": "owned validation test", "input_schema": map[string]any{"type": "object"}}})
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err == nil || !strings.Contains(err.Error(), "mcp__") {
			t.Fatalf("reserved custom tool %q error = %v", name, err)
		}
	}
}

func TestCustomToolsRejectReservedAntPrefixAndCollidingNames(t *testing.T) {
	for _, name := range []string{"ant__", "ant__internal", "ANT__UPPER", "Ant__Mixed"} {
		if err := ValidateCustomToolName(name); err == nil || !strings.Contains(err.Error(), "ant__") {
			t.Fatalf("reserved ant prefix %q error = %v", name, err)
		}
	}
	reserved := []string{
		"bash", "Bash", "READ", "read", "write", "Write", "edit", "Edit", "multiedit", "MultiEdit",
		"glob", "Glob", "grep", "Grep", "web_search", "WebSearch", "web_fetch", "WebFetch",
		"ask_user_question", "AskUserQuestion", "get_port_url", "GET_PORT_URL",
		"RequestOAuth", "requestoauth", "request_oauth", "Request_OAuth",
		"run_code", "RUN_CODE", "skill", "Skill", "subagent", "list_agents",
		"send_message", "interrupt_agent", "list_subagent_models", "todo_write",
	}
	for _, name := range reserved {
		tools, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": "collision test", "input_schema": map[string]any{"type": "object"}}})
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err == nil {
			t.Fatalf("reserved custom tool %q was unexpectedly accepted", name)
		}
		snapshot, _ := json.Marshal(map[string]any{"tools": []map[string]any{{"type": "custom", "name": name, "description": "collision test", "input_schema": map[string]any{"type": "object"}}}})
		if err := ValidateSnapshotCustomTools(snapshot); err == nil {
			t.Fatalf("legacy snapshot with reserved custom tool %q was unexpectedly accepted", name)
		}
	}
}

func TestCustomToolsPermitOrdinaryNamesContainingMCPLetters(t *testing.T) {
	for _, name := range []string{"mcp_weather", "weather_mcp__", "ant_helper", "get_weather"} {
		tools, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": "owned validation test", "input_schema": map[string]any{"type": "object"}}})
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err != nil {
			t.Fatalf("ordinary custom tool %q error = %v", name, err)
		}
	}
}

func TestCustomToolsAcceptDuckBotWebhookSchemas(t *testing.T) {
	tools := json.RawMessage(`[
		{
			"type": "custom",
			"name": "webhook_list",
			"description": "List webhook automations configured for the current workspace.",
			"input_schema": {
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}
		},
		{
			"type": "custom",
			"name": "webhook_propose",
			"description": "Create or update a draft webhook automation proposal.",
			"input_schema": {
				"type": "object",
				"properties": {
					"name": {"type": "string"},
					"subjectFrom": {"type": ["string", "null"]},
					"filter": {"type": ["string", "null"]},
					"template": {"type": "string"}
				},
				"required": ["name", "template"],
				"additionalProperties": false
			}
		},
		{
			"type": "custom",
			"name": "webhook_simulate",
			"description": "Simulate a draft webhook automation against sample payloads.",
			"input_schema": {
				"type": "object",
				"properties": {
					"proposalId": {"type": "string"},
					"fixtures": {
						"type": "array",
						"minItems": 1,
						"maxItems": 10,
						"items": {
							"type": "object",
							"properties": {
								"headers": {"type": "object"},
								"body": {}
							},
							"required": ["body"]
						}
					}
				},
				"required": ["proposalId", "fixtures"]
			}
		},
		{
			"type": "custom",
			"name": "webhook_request_activation",
			"description": "Request user approval to activate a verified webhook automation.",
			"input_schema": {
				"type": "object",
				"properties": {
					"proposalId": {"type": "string"},
					"summary": {"type": "string"}
				},
				"required": ["proposalId"]
			}
		},
		{
			"type": "custom",
			"name": "webhook_status",
			"description": "Check activation and recent delivery status of a webhook automation.",
			"input_schema": {
				"type": "object",
				"properties": {
					"webhookId": {"type": "string"}
				},
				"required": ["webhookId"]
			}
		}
	]`)
	normalized, err := normalizeTools(tools, json.RawMessage(`[]`))
	if err != nil {
		t.Fatalf("duck-bot custom tools rejected: %v", err)
	}
	snapshot := json.RawMessage(`{"tools":` + string(normalized) + `}`)
	if err := ValidateSnapshotCustomTools(snapshot); err != nil {
		t.Fatalf("ValidateSnapshotCustomTools rejected valid duck-bot tools: %v", err)
	}
}

func TestValidateSnapshotCustomToolsRejectsMalformedDuplicatesAndIgnoresEmpty(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`{}`), json.RawMessage(`{"tools":[]}`)} {
		if err := ValidateSnapshotCustomTools(raw); err != nil {
			t.Fatalf("ValidateSnapshotCustomTools(%s) = %v", string(raw), err)
		}
	}
	malformed := []string{
		`{`,
		`{"tools":{}}`,
		`{"tools":[null]}`,
		`{"tools":[{"type":"custom","name":42},{"type":"custom","name":"Bash"}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list"}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":null}]}`,
		`{"tools":[{"type":"custom","name":"lookup","description":"a","input_schema":{"type":"object"}},{"type":"custom","name":"lookup","description":"b","input_schema":{"type":"object"}}]}`,
	}
	for _, raw := range malformed {
		if err := ValidateSnapshotCustomTools(json.RawMessage(raw)); err == nil {
			t.Fatalf("malformed snapshot %s was unexpectedly accepted", raw)
		}
	}
}
