package codesessions

import (
	"slices"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type harnessStepOutcome struct {
	result     ModelRequestResult
	transition *harness.Transition
	rejection  error
}

func deriveHarnessStep(request *ModelRequest, raw ModelRequestResult) (harnessStepOutcome, error) {
	result := harnessTextResult(request, raw)
	if result.ErrorType != "" {
		if raw.ErrorType == "" && (raw.harnessNext == HarnessModelTool || raw.harnessNext == HarnessModelUserChoice) {
			return harnessStepOutcome{result: result, rejection: ErrProtocol}, nil
		}
		return harnessStepOutcome{result: result}, nil
	}
	if !matchesAssistantBlocks(result) {
		result.ErrorType = "invalid_response"
		return harnessStepOutcome{result: failedHarnessResult(&request.harnessPreview, result), rejection: ErrProtocol}, nil
	}
	transition, err := harnessModelTransition(request, result)
	if err != nil {
		return harnessStepOutcome{}, err
	}
	return harnessStepOutcome{result: result, transition: &transition}, nil
}

func failedHarnessResult(preview *harnessModelPreview, result ModelRequestResult) ModelRequestResult {
	result.Messages, result.ToolUses, result.ToolUseIDs = nil, nil, nil
	result.EventIDs = slices.Clone(preview.eventIDs)
	return result
}

func harnessReplyText(messages []ModelRequestMessage, separator string) string {
	var parts []string
	for _, message := range messages {
		if message.Type != "agent.message" {
			continue
		}
		for _, block := range message.Content {
			if block.Type == "text" && block.Text != nil {
				parts = append(parts, *block.Text)
			}
		}
	}
	return strings.Join(parts, separator)
}

func matchesAssistantBlocks(result ModelRequestResult) bool {
	if len(result.harnessAssistantBlocks) == 0 {
		return true
	}
	message := harness.AssistantMessage{Blocks: result.harnessAssistantBlocks}
	calls := message.ToolCalls()
	if len(calls) != len(result.ToolUses) {
		return false
	}
	for i, call := range calls {
		tool := result.ToolUses[i]
		if string(call.ID) != tool.ID || call.Name != tool.Name || call.Arguments != string(tool.Input) {
			return false
		}
	}
	if len(calls) > 0 {
		return message.TextContent("") == harnessReplyText(result.Messages, "")
	}
	return message.TextContent("\n") == harnessReplyText(result.Messages, "\n")
}
