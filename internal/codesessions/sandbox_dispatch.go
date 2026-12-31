package codesessions

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func sandboxDispatchInput(call db.SandboxToolCall) json.RawMessage {
	if call.ToolName != "bash" || call.ThreadID != "root" || call.ExternalID == "" || call.UUID == "" {
		return call.Input
	}
	var input map[string]json.RawMessage
	if jsonv2.Unmarshal(call.Input, &input) != nil || input == nil {
		return call.Input
	}
	var env map[string]string
	if raw, ok := input["env"]; ok && jsonv2.Unmarshal(raw, &env) != nil {
		return call.Input
	}
	if env == nil {
		env = make(map[string]string)
	}
	env["OMA_TOOL_CALL_ID"] = call.ExternalID
	env["OMA_TOOL_CALL_UUID"] = call.UUID
	data, err := jsonv2.Marshal(env)
	if err != nil {
		return call.Input
	}
	input["env"] = data
	encoded, err := jsonv2.Marshal(input)
	if err != nil {
		return call.Input
	}
	return encoded
}
