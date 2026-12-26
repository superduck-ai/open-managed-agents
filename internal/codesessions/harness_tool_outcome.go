package codesessions

import (
	"encoding/json"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type HarnessToolOutcome struct {
	threadID string
	tool     db.HarnessTool
	result   sessioncontract.HarnessToolResult
}

func newHarnessToolOutcome(threadID string, tool db.HarnessTool, result sessioncontract.HarnessToolResult) HarnessToolOutcome {
	result.Text = sandboxResultText(result.Text)
	result.Media = slices.Clone(result.Media)
	return HarnessToolOutcome{threadID: threadID, tool: db.HarnessTool{UUID: tool.UUID, CallID: tool.CallID, Name: tool.Name}, result: result}
}

func (o HarnessToolOutcome) ToolUUID() string { return o.tool.UUID }

func (o HarnessToolOutcome) Project(codeSessionID string) (sessioncontract.HarnessToolResult, json.RawMessage, error) {
	if codeSessionID == "" || o.tool.UUID == "" || o.tool.CallID == "" || o.tool.Name == "" {
		return sessioncontract.HarnessToolResult{}, nil, ErrProtocol
	}
	result := o.result
	result.Media = slices.Clone(result.Media)
	if o.tool.Name == sessioncontract.HarnessSkillTool {
		return result, nil, nil
	}
	payload, err := marshalHarnessToolResultPayload(codeSessionID, o.threadID, o.tool, result)
	return result, payload, err
}

func matchesSandboxCompletion(event db.HarnessToolEvent, tool db.HarnessTool, call db.SandboxToolCall) bool {
	return tool.UUID == event.ToolUUID && tool.UUID == call.ExternalID && event.CallUUID == call.UUID &&
		(tool.SandboxCallUUID == nil || *tool.SandboxCallUUID == call.UUID) &&
		event.CodeSessionUUID == call.CodeSessionUUID && event.Attempt == call.Attempt
}

func matchesMCPCompletion(event db.HarnessToolEvent, inspection db.HarnessToolEventInspection, call db.HarnessMCPToolCall) bool {
	return inspection.Tool.UUID == call.ToolUUID && event.ToolUUID == call.ToolUUID && event.CallUUID == call.ToolUUID &&
		event.CodeSessionUUID == call.CodeSessionUUID && inspection.Turn.UUID == call.ExecutionTurnUUID &&
		inspection.Turn.SessionUUID == call.SessionUUID && inspection.Turn.EffectiveThreadUUID() == call.ThreadUUID
}
