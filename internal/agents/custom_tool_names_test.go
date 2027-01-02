package agents

import (
	"encoding/json"
	"strings"
	"testing"
)

func customToolJSON(name, description string) json.RawMessage {
	raw, _ := json.Marshal([]map[string]any{{"type": "custom", "name": name, "description": description, "input_schema": map[string]any{"type": "object"}}})
	return raw
}

func TestCustomToolsRejectReservedMCPPrefix(t *testing.T) {
	for _, name := range []string{"mcp__", "mcp__reserved", "mcp__peer__read", "MCP__upper", "Mcp__mixed"} {
		if _, err := normalizeTools(customToolJSON(name, "owned validation test"), json.RawMessage(`[]`)); err == nil || !strings.Contains(err.Error(), "mcp__") {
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
		tools := customToolJSON(name, "collision test")
		if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err == nil {
			t.Fatalf("reserved custom tool %q was unexpectedly accepted", name)
		}
		if err := ValidateSnapshotCustomTools(json.RawMessage(`{"tools":` + string(tools) + `}`)); err == nil {
			t.Fatalf("legacy snapshot with reserved custom tool %q was unexpectedly accepted", name)
		}
	}
}

func TestCustomToolsPermitOrdinaryNamesContainingMCPLetters(t *testing.T) {
	for _, name := range []string{"mcp_weather", "weather_mcp__", "ant_helper", "get_weather"} {
		if _, err := normalizeTools(customToolJSON(name, "owned validation test"), json.RawMessage(`[]`)); err != nil {
			t.Fatalf("ordinary custom tool %q error = %v", name, err)
		}
	}
}

func TestCustomToolsAcceptDuckBotWebhookSchemas(t *testing.T) {
	tools := json.RawMessage(`[
		{"type":"custom","name":"webhook_list","description":"List webhook automations configured for the current workspace.","input_schema":{"type":"object","properties":{},"additionalProperties":false}},
		{"type":"custom","name":"webhook_propose","description":"Create or update a draft webhook automation proposal.","input_schema":{"type":"object","properties":{"name":{"type":"string"},"subjectFrom":{"type":["string","null"]},"filter":{"type":["string","null"]},"template":{"type":"string"}},"required":["name","template"],"additionalProperties":false}},
		{"type":"custom","name":"webhook_simulate","description":"Simulate a draft webhook automation against sample payloads.","input_schema":{"type":"object","properties":{"proposalId":{"type":"string"},"fixtures":{"type":"array","minItems":1,"maxItems":10,"items":{"type":"object","properties":{"headers":{"type":"object"},"body":{}},"required":["body"]}}},"required":["proposalId","fixtures"]}},
		{"type":"custom","name":"webhook_request_activation","description":"Request user approval to activate a verified webhook automation.","input_schema":{"type":"object","properties":{"proposalId":{"type":"string"},"summary":{"type":"string"}},"required":["proposalId"]}},
		{"type":"custom","name":"webhook_status","description":"Check activation and recent delivery status of a webhook automation.","input_schema":{"type":"object","properties":{"webhookId":{"type":"string"}},"required":["webhookId"]}}
	]`)
	normalized, err := normalizeTools(tools, json.RawMessage(`[]`))
	if err != nil {
		t.Fatalf("duck-bot custom tools rejected: %v", err)
	}
	if err := ValidateSnapshotCustomTools(json.RawMessage(`{"tools":` + string(normalized) + `}`)); err != nil {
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
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"type":"object","Properties":{"mode":{"type":"string"}}}}]}`,
		`{"tools":[{"type":"custom","name":"webhook_list","description":"d","input_schema":{"type":"object","PROPERTIES":{"mode":{"type":"string"}}}}]}`,
		`{"tools":[{"type":"custom","name":"lookup","description":"a","input_schema":{"type":"object"}},{"type":"custom","name":"lookup","description":"b","input_schema":{"type":"object"}}]}`,
		`{"tools":[{"type":"custom","name":"get_weather","description":"a","input_schema":{"type":"object"}},{"type":"custom","name":"Get_Weather","description":"b","input_schema":{"type":"object"}}]}`,
	}
	for _, raw := range malformed {
		if err := ValidateSnapshotCustomTools(json.RawMessage(raw)); err == nil {
			t.Fatalf("malformed snapshot %s was unexpectedly accepted", raw)
		}
	}
	for _, badDecl := range []string{
		`[{"type":"custom","name":"get_weather","description":"a","input_schema":{"type":"object"}},{"type":"custom","name":"Get_Weather","description":"b","input_schema":{"type":"object"}}]`,
		`[{"type":"custom","name":"case_probe","description":"d","input_schema":{"type":"object","Properties":{"mode":{"type":"string"}}}}]`,
		`[{"type":"custom","name":"case_probe","description":"d","input_schema":{"type":"object","PROPERTIES":{"mode":{"type":"string"}}}}]`,
		`[{"type":"custom","name":"broken_ref","description":"d","input_schema":{"type":"object","properties":{"x":{"$ref":"#/$defs/missing"}}}}]`,
		`[{"type":"custom","name":"bad_minimum","description":"d","input_schema":{"type":"object","properties":{"x":{"type":"number","minimum":"five"}}}}]`,
		`[{"type":"custom","name":"bad_dialect","description":"d","input_schema":{"$schema":"https://example.com/unknown-dialect","type":"object"}}]`,
		`[{"type":"custom","name":"bad_regex","description":"d","input_schema":{"type":"object","patternProperties":{"[unclosed":{"type":"string"}}}}]`,
	} {
		if _, err := normalizeTools(json.RawMessage(badDecl), json.RawMessage(`[]`)); err == nil {
			t.Fatalf("invalid custom tool declaration %s was unexpectedly accepted", badDecl)
		}
	}
	for _, validDecl := range []string{
		`[{"type":"custom","name":"user_prop_case","description":"d","input_schema":{"type":"object","properties":{"Properties":{"type":"string"}}}}]`,
		`[{"type":"custom","name":"extra_type_key","description":"d","input_schema":{"type":"object","TYPE":42,"properties":{"body":{}}}}]`,
		`[{"type":"custom","name":"rich_2020","description":"d","input_schema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","$defs":{"item":{"type":"object","properties":{"id":{"type":"string","minLength":2}},"required":["id"]}},"properties":{"count":{"type":"number","minimum":5},"item":{"$ref":"#/$defs/item"}},"additionalProperties":{"type":"boolean"}}}]`,
		`[{"type":"custom","name":"draft7_tool","description":"d","input_schema":{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","definitions":{"tag":{"type":"string","minLength":1}},"properties":{"tag":{"$ref":"#/definitions/tag"}}}}]`,
	} {
		if _, err := normalizeTools(json.RawMessage(validDecl), json.RawMessage(`[]`)); err != nil {
			t.Fatalf("valid custom tool declaration %s rejected: %v", validDecl, err)
		}
		if err := ValidateSnapshotCustomTools(json.RawMessage(`{"tools":` + validDecl + `}`)); err != nil {
			t.Fatalf("valid custom tool snapshot %s rejected: %v", validDecl, err)
		}
	}
}

func TestCustomToolsCountDescriptionLengthInUnicodeRunes(t *testing.T) {
	for _, ch := range []string{"中", "😀"} {
		for _, count := range []int{400, 513, 1024} {
			tools := customToolJSON("unicode_tool", strings.Repeat(ch, count))
			if _, err := normalizeTools(tools, json.RawMessage(`[]`)); err != nil {
				t.Fatalf("%d-rune (%q) description rejected by normalizeTools: %v", count, ch, err)
			}
			if err := ValidateSnapshotCustomTools(json.RawMessage(`{"tools":` + string(tools) + `}`)); err != nil {
				t.Fatalf("%d-rune (%q) description rejected by ValidateSnapshotCustomTools: %v", count, ch, err)
			}
		}
		tooLong := customToolJSON("unicode_tool", strings.Repeat(ch, 1025))
		if _, err := normalizeTools(tooLong, json.RawMessage(`[]`)); err == nil {
			t.Fatalf("1025-rune (%q) description was unexpectedly accepted by normalizeTools", ch)
		}
		if err := ValidateSnapshotCustomTools(json.RawMessage(`{"tools":` + string(tooLong) + `}`)); err == nil {
			t.Fatalf("1025-rune (%q) description was unexpectedly accepted by ValidateSnapshotCustomTools", ch)
		}
	}
}
