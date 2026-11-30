package fantasyadapter

import (
	"encoding/json"
	"errors"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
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

func (t *toolInputs) start(id, name string) error {
	if id == "" || name == "" {
		return errors.New("tool input started without an ID or name")
	}
	callID := harness.ToolCallID(id)
	if t.byID[callID] != nil {
		return errors.New("duplicate tool call ID in model stream")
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
		return errors.New("tool input delta has no open block")
	}
	block.arguments.WriteString(delta)
	return nil
}

func (t *toolInputs) end(id string) error {
	block := t.byID[harness.ToolCallID(id)]
	if id == "" || block == nil || block.ended {
		return errors.New("tool input end has no open block")
	}
	block.ended = true
	return nil
}

func (t *toolInputs) confirm(call harness.ToolCall) error {
	if call.ID == "" || call.Name == "" || !json.Valid([]byte(call.Arguments)) {
		return errors.New("incomplete tool call in model stream")
	}
	block := t.byID[call.ID]
	if block == nil {
		if t.byID == nil {
			t.byID = make(map[harness.ToolCallID]*toolInputBlock)
		}
		block = &toolInputBlock{call: call, ended: true, confirmed: true}
		t.blocks = append(t.blocks, block)
		t.byID[call.ID] = block
		return nil
	}
	if block.confirmed {
		return errors.New("duplicate tool call ID in model stream")
	}
	if !block.ended || block.call.Name != call.Name {
		return errors.New("completed tool call does not match its input block")
	}
	if block.arguments.Len() > 0 {
		call.Arguments = block.arguments.String()
		if !json.Valid([]byte(call.Arguments)) {
			return errors.New("invalid tool input arguments")
		}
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
