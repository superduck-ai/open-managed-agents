package fantasyadapter

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestCollectFantasyStreamRejectsTruncatedToolTurn(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "toolu_test", ToolCallName: "add"},
		{Type: fantasy.StreamPartTypeToolInputDelta, ID: "toolu_test", Delta: `{"number":`},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength},
	}}
	message, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Add two numbers."}})
	if err == nil || err.Error() != `unexpected model stream finish reason "length"` || len(message.Message.Calls) != 0 {
		t.Fatalf("got calls %#v and error %v for truncated turn", message.Message.Calls, err)
	}
}

func TestFantasyStreamRejectsDuplicateToolCallIDs(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolCall, ID: "dup", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "dup", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err == nil || err.Error() != "duplicate tool call ID in model stream" || len(result.Message.Calls) != 0 {
		t.Fatalf("duplicate tool calls = %+v, %v", result.Message.Calls, err)
	}
}

func TestFantasyStreamRejectsUnconfirmedToolInMultiCallTurn(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "one", ToolCallName: "add"},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: "one"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "one", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "two", ToolCallName: "add"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err == nil || err.Error() != "incomplete tool call in model stream" || len(result.Message.Calls) != 0 {
		t.Fatalf("unconfirmed multi-tool calls = %+v, %v", result.Message.Calls, err)
	}
}

func TestFantasyStreamPropagatesCallbackError(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "text", Delta: "first"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "text", Delta: "second"},
	}}
	callbackError := errors.New("could not publish text")
	callbacks := StreamCallbacks{OnTextDelta: func(_ string, delta string) error {
		if delta != "first" {
			t.Errorf("unexpected delta after callback error: %q", delta)
		}
		return callbackError
	}}
	_, err := NewModel(model, nil).WithStreamCallbacks(callbacks).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Reply."}})
	if !errors.Is(err, callbackError) {
		t.Fatalf("completion error = %v", err)
	}
}

type stepTestModel struct {
	fantasy.LanguageModel
	parts []fantasy.StreamPart
	calls []fantasy.Call
}

func (m *stepTestModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls = append(m.calls, call)
	return slices.Values(m.parts), nil
}

func TestFantasyStreamYieldsMultipleToolsInOrder(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "Reading both files."},
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "toolu_1", ToolCallName: "Read"},
		{Type: fantasy.StreamPartTypeToolInputDelta, ID: "toolu_1", Delta: `{"file_path":"/tmp/a"}`},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: "toolu_1"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "toolu_1", ToolCallName: "Read", ToolCallInput: `{ "file_path": "/tmp/a" }`},
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "toolu_2", ToolCallName: "Read"},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: "toolu_2"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "toolu_2", ToolCallName: "Read", ToolCallInput: `{"file_path":"/tmp/b"}`},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls},
	}}
	definition := fantasy.FunctionTool{Name: "Read"}
	completion, err := NewModel(model, []fantasy.Tool{definition}).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Read both."}})
	want := []harness.ToolCall{
		{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: "toolu_2", Name: "Read", Arguments: `{"file_path":"/tmp/b"}`},
	}
	if err != nil || len(model.calls) != 1 || completion.Message.Text != "Reading both files." || !slices.Equal(completion.Message.Calls, want) {
		t.Fatalf("multi-tool completion = %+v, %v", completion, err)
	}
}

func TestFantasyPromptSerializesMultipleToolCallsAndResults(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "done"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
	}}
	calls := []harness.ToolCall{
		{ID: "one", Name: "Read", Arguments: `{"file_path":"a"}`},
		{ID: "two", Name: "Read", Arguments: `{"file_path":"b"}`},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "Read both."},
		harness.AssistantMessage{Text: "Sure.", Calls: calls},
		harness.ToolResult{CallID: "one", Text: "alpha"},
		harness.ToolResult{CallID: "two", Text: "beta"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	prompt := model.calls[0].Prompt
	wantAssistant := fantasy.Message{
		Role: fantasy.MessageRoleAssistant,
		Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "Sure."},
			fantasy.ToolCallPart{ToolCallID: "one", ToolName: "Read", Input: `{"file_path":"a"}`},
			fantasy.ToolCallPart{ToolCallID: "two", ToolName: "Read", Input: `{"file_path":"b"}`},
		},
	}
	if len(prompt) != 4 || !reflect.DeepEqual(prompt[1], wantAssistant) ||
		prompt[2].Role != fantasy.MessageRoleTool || prompt[3].Role != fantasy.MessageRoleTool {
		t.Fatalf("serialized prompt = %#v", prompt)
	}
}

func TestFantasyStreamUsesFinalToolArgumentsWithoutDeltas(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeToolInputStart, ID: "toolu_test", ToolCallName: "add"},
		{Type: fantasy.StreamPartTypeToolInputEnd, ID: "toolu_test"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "toolu_test", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err != nil || len(result.Message.Calls) != 1 || result.Message.Calls[0].Arguments != "{}" {
		t.Fatalf("tool call with no input deltas = %+v, %v", result.Message.Calls, err)
	}
}

func TestFantasyStreamPreservesTextAndReasoningCallbacks(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "reasoning", Delta: "start"},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "reasoning", Delta: " end"},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "reasoning"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "text", Delta: "one\n\n"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "text", Delta: "two"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{OutputTokens: 5}},
	}}
	var events []string
	callbacks := StreamCallbacks{
		OnReasoningStart: func(id string, content fantasy.ReasoningContent) error {
			events = append(events, id+" started with "+content.Text)
			return nil
		},
		OnReasoningEnd: func(id string, content fantasy.ReasoningContent) error {
			events = append(events, id+" ended with "+content.Text)
			return nil
		},
		OnTextDelta: func(id, delta string) error {
			events = append(events, id+" delta "+delta)
			return nil
		},
	}
	result, err := NewModel(model, nil).WithStreamCallbacks(callbacks).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Reply."}})
	if err != nil || len(model.calls) != 1 || result.Message.Text != "one\n\ntwo" || result.Usage == nil || result.Usage.OutputTokens != 5 {
		t.Fatalf("completion = %+v, %v", result, err)
	}
	want := []string{"reasoning started with start", "reasoning ended with start end", "text delta one\n\n", "text delta two"}
	if !slices.Equal(events, want) {
		t.Fatalf("callback events = %q, want %q", events, want)
	}
}

func TestFantasyStreamMapsCacheCreationAndAllowsMaxTokensWhenConfigured(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "partial summary"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength, Usage: fantasy.Usage{
			InputTokens: 100, OutputTokens: 50, CacheReadTokens: 200, CacheCreationTokens: 300,
		}},
	}}
	if _, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Summarize."}}); err == nil {
		t.Fatal("expected FinishReasonLength to fail without AllowMaxTokens")
	}
	if model.calls[0].ToolChoice != nil {
		t.Fatalf("tool choice without tools = %#v, want nil", model.calls[0].ToolChoice)
	}
	result, err := NewModel(model, nil).WithAllowMaxTokens(true).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Summarize."}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Message.Text != "partial summary" || result.Usage == nil || result.Usage.CacheCreationTokens != 300 || result.Usage.CachedInputTokens != 200 {
		t.Fatalf("unexpected max-tokens completion = %+v", result)
	}
}
