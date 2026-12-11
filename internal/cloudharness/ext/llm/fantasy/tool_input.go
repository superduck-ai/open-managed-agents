package fantasy

import (
	"encoding/json"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

type toolInputBlock struct {
	call      harness.ToolCall
	arguments strings.Builder
	ended     bool
	confirmed bool
}

type toolInputs struct {
	blocks []*toolInputBlock
	byID   map[harness.ToolCallID]*toolInputBlock
}

func isValidJSONObject(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed))
}

func (t *toolInputs) start(id, name string) error {
	if id == "" || name == "" {
		return llm.NewError(llm.CodeMalformedResponse, "tool input started without an ID or name", nil)
	}
	callID := harness.ToolCallID(id)
	if t.byID[callID] != nil {
		return llm.NewError(llm.CodeMalformedResponse, "duplicate tool call ID in model stream", nil)
	}
	if t.byID == nil {
		t.byID = make(map[harness.ToolCallID]*toolInputBlock)
	}
	block := &toolInputBlock{call: harness.ToolCall{ID: callID, Name: name}}
	t.blocks = append(t.blocks, block)
	t.byID[callID] = block
	return nil
}

func (t *toolInputs) delta(id, delta string) error {
	block := t.byID[harness.ToolCallID(id)]
	if id == "" || block == nil || block.ended {
		return llm.NewError(llm.CodeMalformedResponse, "tool input delta has no open block", nil)
	}
	block.arguments.WriteString(delta)
	return nil
}

func (t *toolInputs) end(id string) error {
	block := t.byID[harness.ToolCallID(id)]
	if id == "" || block == nil || block.ended {
		return llm.NewError(llm.CodeMalformedResponse, "tool input end has no open block", nil)
	}
	block.ended = true
	return nil
}

func (t *toolInputs) confirm(call harness.ToolCall) error {
	if call.ID == "" || call.Name == "" {
		return llm.NewError(llm.CodeMalformedResponse, "incomplete tool call in model stream", nil)
	}
	block := t.byID[call.ID]
	if block == nil {
		if !isValidJSONObject(call.Arguments) {
			return llm.NewError(llm.CodeInvalidToolArguments, "invalid tool input arguments", nil)
		}
		if t.byID == nil {
			t.byID = make(map[harness.ToolCallID]*toolInputBlock)
		}
		block = &toolInputBlock{call: call, ended: true, confirmed: true}
		t.blocks = append(t.blocks, block)
		t.byID[call.ID] = block
		return nil
	}
	if block.confirmed {
		return llm.NewError(llm.CodeMalformedResponse, "duplicate tool call ID in model stream", nil)
	}
	if !block.ended || block.call.Name != call.Name {
		return llm.NewError(llm.CodeMalformedResponse, "completed tool call does not match its input block", nil)
	}
	if block.arguments.Len() > 0 {
		call.Arguments = block.arguments.String()
	}
	if !isValidJSONObject(call.Arguments) {
		return llm.NewError(llm.CodeInvalidToolArguments, "invalid tool input arguments", nil)
	}
	block.call = call
	block.ended, block.confirmed = true, true
	return nil
}

func (t *toolInputs) anyStarted() bool {
	return len(t.blocks) > 0
}

func (t *toolInputs) allConfirmed() bool {
	if len(t.blocks) == 0 {
		return false
	}
	for _, block := range t.blocks {
		if !block.confirmed {
			return false
		}
	}
	return true
}

func (t *toolInputs) calls() []harness.ToolCall {
	if len(t.blocks) == 0 {
		return nil
	}
	calls := make([]harness.ToolCall, 0, len(t.blocks))
	for _, block := range t.blocks {
		calls = append(calls, block.call)
	}
	return calls
}
