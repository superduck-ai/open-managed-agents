package fantasy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	fantasysdk "charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	"golang.org/x/net/http2"
)

func TestCollectFantasyStreamRejectsTruncatedToolTurn(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_test", ToolCallName: "add"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "toolu_test", Delta: `{"number":`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonLength},
	}}
	message, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Add two numbers."}})
	if err == nil || err.Error() != `unexpected model stream finish reason "length"` || len(message.Message.ToolCalls()) != 0 {
		t.Fatalf("got calls %#v and error %v for truncated turn", message.Message.ToolCalls(), err)
	}
}

func TestFantasyStreamRejectsDuplicateToolCallIDs(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "dup", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "dup", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err == nil || err.Error() != "duplicate tool call ID in model stream" || len(result.Message.ToolCalls()) != 0 {
		t.Fatalf("duplicate tool calls = %+v, %v", result.Message.ToolCalls(), err)
	}
}

func TestFantasyStreamRejectsUnconfirmedToolInMultiCallTurn(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "one", ToolCallName: "add"},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "one"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "one", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "two", ToolCallName: "add"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err == nil || err.Error() != "incomplete tool call in model stream" || len(result.Message.ToolCalls()) != 0 {
		t.Fatalf("unconfirmed multi-tool calls = %+v, %v", result.Message.ToolCalls(), err)
	}
}

func TestFantasyStreamPropagatesCallbackError(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "text", Delta: "first"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "text", Delta: "second"},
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
	fantasysdk.LanguageModel
	parts []fantasysdk.StreamPart
	calls []fantasysdk.Call
}

func (m *stepTestModel) Stream(_ context.Context, call fantasysdk.Call) (fantasysdk.StreamResponse, error) {
	m.calls = append(m.calls, call)
	return slices.Values(m.parts), nil
}

func TestFantasyStreamYieldsMultipleToolsInOrder(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "Reading both files."},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_1", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "toolu_1", Delta: `{"file_path":"/tmp/a"}`},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "toolu_1"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "toolu_1", ToolCallName: "Read", ToolCallInput: `{ "file_path": "/tmp/a" }`},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_2", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "toolu_2"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "toolu_2", ToolCallName: "Read", ToolCallInput: `{"file_path":"/tmp/b"}`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	definition := fantasysdk.FunctionTool{Name: "Read"}
	completion, err := NewModel(model, []fantasysdk.Tool{definition}).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Read both."}})
	want := []harness.ToolCall{
		{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: "toolu_2", Name: "Read", Arguments: `{"file_path":"/tmp/b"}`},
	}
	if err != nil || len(model.calls) != 1 || completion.FinishReason != harness.FinishReasonToolCalls || completion.Message.TextContent("") != "Reading both files." || !slices.Equal(completion.Message.ToolCalls(), want) {
		t.Fatalf("multi-tool completion = %+v, %v", completion, err)
	}
}

func TestFantasyPromptSerializesMultipleToolCallsAndResults(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "done"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}}
	calls := []harness.ToolCall{
		{ID: "one", Name: "Read", Arguments: `{"file_path":"a"}`},
		{ID: "two", Name: "Read", Arguments: `{"file_path":"b"}`},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "Read both."},
		harness.NewAssistantMessage([]harness.AssistantBlock{
			harness.TextAssistantBlock("Sure."),
			harness.ToolCallAssistantBlock(calls[0]),
			harness.ToolCallAssistantBlock(calls[1]),
		}),
		harness.ToolResult{CallID: "one", Text: "alpha"},
		harness.ToolResult{CallID: "two", Text: "beta"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	prompt := model.calls[0].Prompt
	wantAssistant := fantasysdk.Message{
		Role: fantasysdk.MessageRoleAssistant,
		Content: []fantasysdk.MessagePart{
			fantasysdk.TextPart{Text: "Sure."},
			fantasysdk.ToolCallPart{ToolCallID: "one", ToolName: "Read", Input: `{"file_path":"a"}`},
			fantasysdk.ToolCallPart{ToolCallID: "two", ToolName: "Read", Input: `{"file_path":"b"}`},
		},
	}
	if len(prompt) != 4 || !reflect.DeepEqual(prompt[1], wantAssistant) ||
		prompt[2].Role != fantasysdk.MessageRoleTool || prompt[3].Role != fantasysdk.MessageRoleTool {
		t.Fatalf("serialized prompt = %#v", prompt)
	}
}

func TestFantasyStreamUsesFinalToolArgumentsWithoutDeltas(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_test", ToolCallName: "add"},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "toolu_test"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "toolu_test", ToolCallName: "add", ToolCallInput: "{}"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	result, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Call add."}})
	if err != nil || len(result.Message.ToolCalls()) != 1 || result.Message.ToolCalls()[0].Arguments != "{}" {
		t.Fatalf("tool call with no input deltas = %+v, %v", result.Message.ToolCalls(), err)
	}
}

func TestFantasyStreamPreservesTextAndReasoningCallbacks(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "reasoning", Delta: "start"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "reasoning", Delta: " end"},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "reasoning"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "text", Delta: "one\n\n"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "text", Delta: "two"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop, Usage: fantasysdk.Usage{OutputTokens: 5}},
	}}
	var events []string
	callbacks := StreamCallbacks{
		OnReasoningStart: func(id string, content fantasysdk.ReasoningContent) error {
			events = append(events, id+" started with "+content.Text)
			return nil
		},
		OnReasoningEnd: func(id string, content fantasysdk.ReasoningContent) error {
			events = append(events, id+" ended with "+content.Text)
			return nil
		},
		OnTextDelta: func(id, delta string) error {
			events = append(events, id+" delta "+delta)
			return nil
		},
	}
	result, err := NewModel(model, nil).WithStreamCallbacks(callbacks).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Reply."}})
	if err != nil || len(model.calls) != 1 || result.FinishReason != harness.FinishReasonStop || result.Message.TextContent("") != "one\n\ntwo" || result.Usage == nil || result.Usage.OutputTokens != 5 {
		t.Fatalf("completion = %+v, %v", result, err)
	}
	want := []string{"reasoning started with start", "reasoning ended with start end", "text delta one\n\n", "text delta two"}
	if !slices.Equal(events, want) {
		t.Fatalf("callback events = %q, want %q", events, want)
	}
}

func TestFantasyStreamMapsCacheCreationAndAllowsMaxTokensWhenConfigured(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "partial summary"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonLength, Usage: fantasysdk.Usage{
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
	if result.FinishReason != harness.FinishReasonMaxTokens || result.Message.TextContent("") != "partial summary" || result.Usage == nil || result.Usage.CacheCreationTokens != 300 || result.Usage.CachedInputTokens != 200 {
		t.Fatalf("unexpected max-tokens completion = %+v", result)
	}
}

func TestFantasyStreamMaxTokensWithTruncatedToolPreservesTextAndDropsCalls(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "already streamed text"},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_1", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "toolu_1", Delta: `{"file_path":"/tmp/`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonLength},
	}}
	result, err := NewModel(model, nil).WithAllowMaxTokens(true).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Inspect."}})
	if err != nil {
		t.Fatal(err)
	}
	if result.FinishReason != harness.FinishReasonMaxTokens || result.Message.TextContent("") != "already streamed text" || len(result.Message.ToolCalls()) != 0 {
		t.Fatalf("unexpected truncated-tool max-tokens completion = %+v", result)
	}

	toolOnly := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_1", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "toolu_1", Delta: `{"file_path":`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonLength, Usage: fantasysdk.Usage{InputTokens: 10, OutputTokens: 5}},
	}}
	toolOnlyResult, err := NewModel(toolOnly, nil).WithAllowMaxTokens(true).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Inspect."}})
	if err != nil {
		t.Fatal(err)
	}
	if toolOnlyResult.FinishReason != harness.FinishReasonMaxTokens || toolOnlyResult.Message.TextContent("") != "" || len(toolOnlyResult.Message.ToolCalls()) != 0 || toolOnlyResult.Usage == nil || toolOnlyResult.Usage.OutputTokens != 5 {
		t.Fatalf("unexpected tool-only max-tokens completion = %+v", toolOnlyResult)
	}

	completeTool := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "toolu_2", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "toolu_2", Delta: `{"file_path":"/tmp/a"}`},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "toolu_2"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "toolu_2", ToolCallName: "Read", ToolCallInput: `{"file_path":"/tmp/a"}`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonLength, Usage: fantasysdk.Usage{InputTokens: 12, OutputTokens: 8}},
	}}
	completeToolResult, err := NewModel(completeTool, nil).WithAllowMaxTokens(true).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Inspect."}})
	if err != nil {
		t.Fatal(err)
	}
	if completeToolResult.FinishReason != harness.FinishReasonMaxTokens || len(completeToolResult.Message.ToolCalls()) != 0 || completeToolResult.Usage == nil || completeToolResult.Usage.OutputTokens != 8 {
		t.Fatalf("complete tool call on max_tokens must be dropped: %+v", completeToolResult)
	}
}

func TestFantasyStreamPreservesReasoningAndReplaysMetadata(t *testing.T) {
	encrypted := "enc_reasoning_payload"
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "0"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", Delta: "step "},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", Delta: "one"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_"}}},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "part"}}},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "0"},
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "1", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}}},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "1", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}}},
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "2"},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "2", ProviderMetadata: fantasysdk.ProviderMetadata{openai.Name: &openai.ResponsesReasoningMetadata{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}}},
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "3"},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "3"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "4", Delta: "calling tool"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "toolu_1", ToolCallName: "Read", ToolCallInput: `{"file_path":"/tmp/a"}`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	first, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Inspect."}})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Stream) != 6 || first.Stream[3].Type != "reasoning-chunks" || first.Stream[3].Index != 3 || !slices.Equal(first.Stream[3].Texts, []string{""}) || len(first.Stream[3].DT) != 0 {
		t.Fatal("missing empty reasoning block in replay stream")
	}
	if !slices.Equal(first.Stream[0].Texts, []string{"", "step ", "one"}) || len(first.Stream[0].DT) != 2 {
		t.Fatal("reasoning stream lost delta boundaries")
	}
	wantReasoning := []harness.ReasoningBlock{
		{Text: "step one", Signature: "sig_part"},
		{RedactedData: "opaque_1"},
		{ResponsesData: &harness.ReasoningResponsesData{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}},
		{},
	}
	if !reflect.DeepEqual(first.Message.ReasoningBlocks(), wantReasoning) {
		t.Fatalf("collected reasoning = %#v, want %#v", first.Message.ReasoningBlocks(), wantReasoning)
	}
	model.parts = []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "done"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "Inspect."},
		first.Message,
		harness.ToolResult{CallID: "toolu_1", Text: "ok"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	wantAssistant := fantasysdk.Message{
		Role: fantasysdk.MessageRoleAssistant,
		Content: []fantasysdk.MessagePart{
			fantasysdk.ReasoningPart{
				Text:            "step one",
				ProviderOptions: fantasysdk.ProviderOptions{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_part"}},
			},
			fantasysdk.ReasoningPart{
				ProviderOptions: fantasysdk.ProviderOptions{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}},
			},
			fantasysdk.ReasoningPart{
				ProviderOptions: fantasysdk.ProviderOptions{openai.Name: &openai.ResponsesReasoningMetadata{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}},
			},
			fantasysdk.ReasoningPart{},
			fantasysdk.TextPart{Text: "calling tool"},
			fantasysdk.ToolCallPart{ToolCallID: "toolu_1", ToolName: "Read", Input: `{"file_path":"/tmp/a"}`},
		},
	}
	if !reflect.DeepEqual(model.calls[1].Prompt[1], wantAssistant) {
		t.Fatalf("replayed assistant prompt = %#v, want %#v", model.calls[1].Prompt[1], wantAssistant)
	}
}

func TestFantasyModelPassesSamplingOptionsAndHeaders(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}}
	temp, topP, presence, frequency := 0.2, 0.9, 0.1, 0.3
	topK := int64(40)
	providerOpts := anthropic.NewProviderOptions(&anthropic.ProviderOptions{
		Thinking: &anthropic.ThinkingProviderOption{BudgetTokens: 2048},
	})
	_, err := NewModel(model, nil).
		WithTemperature(&temp).
		WithTopP(&topP).
		WithTopK(&topK).
		WithPresencePenalty(&presence).
		WithFrequencyPenalty(&frequency).
		WithHeaders(map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14"}).
		WithProviderOptions(providerOpts).
		Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Hi"}})
	if err != nil {
		t.Fatal(err)
	}
	got := model.calls[0]
	if got.Temperature == nil || *got.Temperature != temp ||
		got.TopP == nil || *got.TopP != topP ||
		got.TopK == nil || *got.TopK != topK ||
		got.PresencePenalty == nil || *got.PresencePenalty != presence ||
		got.FrequencyPenalty == nil || *got.FrequencyPenalty != frequency ||
		got.Headers["anthropic-beta"] != "interleaved-thinking-2025-05-14" ||
		!reflect.DeepEqual(got.ProviderOptions, providerOpts) {
		t.Fatalf("call options = %#v", got)
	}
}

func TestFantasyModelMapsMultimodalUserAndToolMedia(t *testing.T) {
	const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}}
	history := []harness.Message{
		harness.UserMessage{
			Text: "Read this",
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: tinyPNG},
				{Type: "text", Text: "Read this"},
			},
		}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "call_1", Name: "Read", Arguments: `{"file_path":"/tmp/a.png"}`})}),

		harness.ToolResult{
			CallID: "call_1",
			Text:   "badge",
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: tinyPNG}},
		},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	prompt := model.calls[0].Prompt
	if len(prompt) != 3 {
		t.Fatalf("prompt len = %d, want 3", len(prompt))
	}
	if len(prompt[0].Content) != 2 {
		t.Fatalf("user content len = %d, want 2", len(prompt[0].Content))
	}
	filePart, ok := prompt[0].Content[0].(fantasysdk.FilePart)
	if !ok || filePart.MediaType != "image/png" || len(filePart.Data) == 0 {
		t.Fatalf("user part[0] = %#v, want FilePart(image/png)", prompt[0].Content[0])
	}
	textPart, ok := prompt[0].Content[1].(fantasysdk.TextPart)
	if !ok || textPart.Text != "Read this" {
		t.Fatalf("user part[1] = %#v, want TextPart", prompt[0].Content[1])
	}
	toolPart, ok := prompt[2].Content[0].(fantasysdk.ToolResultPart)
	if !ok {
		t.Fatalf("tool part = %#v, want ToolResultPart", prompt[2].Content[0])
	}
	mediaOut, ok := toolPart.Output.(fantasysdk.ToolResultOutputContentMedia)
	if !ok || mediaOut.MediaType != "image/png" || mediaOut.Data != tinyPNG || mediaOut.Text != "badge" {
		t.Fatalf("tool output = %#v, want ToolResultOutputContentMedia", toolPart.Output)
	}
}

func TestFantasyModelCompletePromptAppliesAssembledPrompt(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}}
	var promptModel harness.PromptModel = NewModel(model, nil)
	_, err := promptModel.CompletePrompt(t.Context(), harness.ModelRequest{
		Prompt: harness.AssembledPrompt{
			System:          "assembled system",
			RuntimeReminder: "assembled reminder",
		},
		History: []harness.Message{harness.UserMessage{Text: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(model.calls) != 1 || len(model.calls[0].Prompt) != 3 {
		t.Fatalf("unexpected calls: %+v", model.calls)
	}
	if part, ok := model.calls[0].Prompt[0].Content[0].(fantasysdk.TextPart); !ok || part.Text != "assembled system" {
		t.Fatalf("system part = %#v", model.calls[0].Prompt[0])
	}
	if part, ok := model.calls[0].Prompt[2].Content[0].(fantasysdk.TextPart); !ok || part.Text != "assembled reminder" {
		t.Fatalf("reminder part = %#v", model.calls[0].Prompt[2])
	}
}

func TestFantasyModelProjectsOffloadedImagesAsPlaceholders(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}}
	history := []harness.Message{
		harness.UserMessage{
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "not-decoded-when-offloaded", Offloaded: true},
				{Type: "text", Text: "describe"},
			},
		}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "shot",
				Arguments: "{}"},
			)}),

		harness.ToolResult{
			CallID: "c1",
			Text:   "captured",
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "not-decoded", Offloaded: true}},
		},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	prompt := model.calls[0].Prompt
	userText, ok := prompt[0].Content[0].(fantasysdk.TextPart)
	if !ok || userText.Text != offloadedImagePlaceholder {
		t.Fatalf("offloaded user image part = %#v, want placeholder TextPart", prompt[0].Content[0])
	}
	toolPart, ok := prompt[2].Content[0].(fantasysdk.ToolResultPart)
	if !ok {
		t.Fatalf("tool part = %#v", prompt[2].Content[0])
	}
	toolText, ok := toolPart.Output.(fantasysdk.ToolResultOutputContentText)
	if !ok || toolText.Text != "captured\n"+offloadedImagePlaceholder {
		t.Fatalf("offloaded tool output = %#v", toolPart.Output)
	}
}

func TestNormalizeErrorTaxonomyAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	if got := NormalizeError(context.Canceled, now); got.Failure.Code != llm.CodeAborted {
		t.Fatalf("canceled code = %q, want ABORTED", got.Failure.Code)
	}
	if got := NormalizeError(context.DeadlineExceeded, now); got.Failure.Code != llm.CodeTimeout {
		t.Fatalf("deadline code = %q, want TIMEOUT", got.Failure.Code)
	}
	if got := NormalizeError(io.ErrUnexpectedEOF, now); got.Failure.Code != llm.CodeStreamClosed {
		t.Fatalf("unexpected eof code = %q, want STREAM_CLOSED", got.Failure.Code)
	}
	if got := NormalizeError(io.EOF, now); got.Failure.Code != llm.CodeTransport {
		t.Fatalf("eof code = %q, want TRANSPORT", got.Failure.Code)
	}
	if !llm.DefaultRetryPolicy().AllowsCode(llm.CodeStreamClosed) {
		t.Fatal("default retry policy must allow STREAM_CLOSED before output is streamed")
	}
	if got := NormalizeError(http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal}, now); got.Failure.Code != llm.CodeTransport {
		t.Fatalf("http2 code = %q, want TRANSPORT", got.Failure.Code)
	}

	cases := []struct {
		name      string
		err       *fantasysdk.ProviderError
		wantCode  llm.Code
		wantDelay time.Duration
		wantReqID string
	}{
		{
			name:     "auth 401",
			err:      &fantasysdk.ProviderError{StatusCode: http.StatusUnauthorized, Message: "bad key"},
			wantCode: llm.CodeAuth,
		},
		{
			name:     "auth flag",
			err:      &fantasysdk.ProviderError{AuthError: true, Message: "expired"},
			wantCode: llm.CodeAuth,
		},
		{
			name:      "rate limit with retry-after-ms and request id",
			err:       &fantasysdk.ProviderError{StatusCode: http.StatusTooManyRequests, Message: "slow down", ResponseHeaders: map[string]string{"Retry-After-Ms": "1200", "Request-Id": "req_429"}},
			wantCode:  llm.CodeRateLimit,
			wantDelay: 1200 * time.Millisecond,
			wantReqID: "req_429",
		},
		{
			name:     "quota wording on 429",
			err:      &fantasysdk.ProviderError{StatusCode: http.StatusTooManyRequests, Message: "You exceeded your current quota"},
			wantCode: llm.CodeQuota,
		},
		{
			name:     "overloaded 529",
			err:      &fantasysdk.ProviderError{StatusCode: 529, ErrorType: "overloaded_error", TransientError: true, Message: "overloaded"},
			wantCode: llm.CodeServer,
		},
		{
			name:     "context too large",
			err:      &fantasysdk.ProviderError{StatusCode: http.StatusBadRequest, ContextTooLargeErr: true, Message: "prompt is too long"},
			wantCode: llm.CodeContextWindowExceeded,
		},
		{
			name:     "invalid request 400",
			err:      &fantasysdk.ProviderError{StatusCode: http.StatusBadRequest, Message: "bad param"},
			wantCode: llm.CodeInvalidRequest,
		},
		{
			name:     "wrapped unexpected eof",
			err:      &fantasysdk.ProviderError{Cause: io.ErrUnexpectedEOF, Message: "unexpected eof"},
			wantCode: llm.CodeStreamClosed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeError(tc.err, now)
			if got.Failure.Code != tc.wantCode || got.Failure.RetryAfter != tc.wantDelay || got.Failure.RequestID != tc.wantReqID {
				t.Fatalf("NormalizeError = %+v, want code=%q delay=%s reqID=%q", got.Failure, tc.wantCode, tc.wantDelay, tc.wantReqID)
			}
		})
	}
}

func TestFantasyStreamEmptyRefusalAndInvalidToolArguments(t *testing.T) {
	emptyModel := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop, Usage: fantasysdk.Usage{InputTokens: 10, OutputTokens: 0}},
	}}
	emptyCompleted, err := NewModel(emptyModel, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}})
	if err != nil {
		t.Fatalf("empty stop error = %v, want nil", err)
	}
	if emptyCompleted.FinishReason != harness.FinishReasonStop || emptyCompleted.Message.HasContent() {
		t.Fatalf("empty stop completed = %+v, want empty stop completion", emptyCompleted)
	}
	if emptyCompleted.Usage == nil || emptyCompleted.Usage.InputTokens != 10 {
		t.Fatalf("empty stop usage = %+v, want input_tokens=10", emptyCompleted.Usage)
	}

	reasoningOnlyModel := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "r0", Delta: "thinking"},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "r0"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop, Usage: fantasysdk.Usage{InputTokens: 12, OutputTokens: 4}},
	}}
	reasoningCompleted, err := NewModel(reasoningOnlyModel, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}})
	if err != nil {
		t.Fatalf("reasoning-only stop error = %v, want nil", err)
	}
	if reasoningCompleted.FinishReason != harness.FinishReasonStop || reasoningCompleted.Message.TextContent("") != "" || len(reasoningCompleted.Message.ReasoningBlocks()) != 1 || reasoningCompleted.Message.ReasoningBlocks()[0].Text != "thinking" {
		t.Fatalf("reasoning-only stop completed = %+v", reasoningCompleted)
	}

	prompt, err := NewModel(emptyModel, nil).WithRoute("openai", "gpt-5").buildPrompt([]harness.Message{
		harness.UserMessage{Text: "turn 1"},
		harness.AssistantMessage{}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ReasoningAssistantBlock(harness.ReasoningBlock{Text: "claude thought",
				Provider: "anthropic", Model: "claude-sonnet",
			})}),

		harness.UserMessage{Text: "turn 2"},
	})
	if err != nil {
		t.Fatalf("buildPrompt error = %v", err)
	}
	if len(prompt) != 2 || prompt[0].Role != fantasysdk.MessageRoleUser || prompt[1].Role != fantasysdk.MessageRoleUser {
		t.Fatalf("buildPrompt omitted empty assistant messages = %+v, want only 2 user messages", prompt)
	}

	refusedModel := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "cannot comply"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonContentFilter},
	}}
	if _, err := NewModel(refusedModel, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}}); llm.CodeOf(err) != llm.CodeContentRefused {
		t.Fatalf("content filter code = %q, err=%v", llm.CodeOf(err), err)
	}

	for _, rawArgs := range []string{`[1,2]`, `"str"`, `{bad`, ``} {
		badToolModel := &stepTestModel{parts: []fantasysdk.StreamPart{
			{Type: fantasysdk.StreamPartTypeToolCall, ID: "c1", ToolCallName: "Read", ToolCallInput: rawArgs},
			{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
		}}
		if _, err := NewModel(badToolModel, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}}); llm.CodeOf(err) != llm.CodeInvalidToolArguments {
			t.Fatalf("args %q code = %q, err=%v, want INVALID_TOOL_ARGUMENTS", rawArgs, llm.CodeOf(err), err)
		}
	}
}

type channelStreamModel struct {
	fantasysdk.LanguageModel
	streamFn func(ctx context.Context, call fantasysdk.Call) fantasysdk.StreamResponse
}

func (m *channelStreamModel) Stream(ctx context.Context, call fantasysdk.Call) (fantasysdk.StreamResponse, error) {
	return m.streamFn(ctx, call), nil
}

func TestFantasyModelStreamIdleTimeoutAndKeepalive(t *testing.T) {
	stalled := &channelStreamModel{
		streamFn: func(ctx context.Context, _ fantasysdk.Call) fantasysdk.StreamResponse {
			return func(yield func(fantasysdk.StreamPart) bool) {
				if !yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeTextStart, ID: "0"}) {
					return
				}
				<-ctx.Done()
				yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeError, Error: ctx.Err()})
			}
		},
	}
	_, err := NewModel(stalled, nil).
		WithStreamIdleTimeout(30*time.Millisecond).
		Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}})
	if llm.CodeOf(err) != llm.CodeTimeout {
		t.Fatalf("stalled stream code = %q, err=%v, want TIMEOUT", llm.CodeOf(err), err)
	}

	keepalive := &channelStreamModel{
		streamFn: func(ctx context.Context, _ fantasysdk.Call) fantasysdk.StreamResponse {
			return func(yield func(fantasysdk.StreamPart) bool) {
				for range 4 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(15 * time.Millisecond):
						if !yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeKeepalive}) {
							return
						}
					}
				}
				if !yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "alive"}) {
					return
				}
				yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop})
			}
		},
	}
	completed, err := NewModel(keepalive, nil).
		WithStreamIdleTimeout(40*time.Millisecond).
		Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}})
	if err != nil || completed.Message.TextContent("") != "alive" {
		t.Fatalf("keepalive stream = (%+v, %v), want text=alive", completed, err)
	}

	parentCtx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	_, err = NewModel(stalled, nil).
		WithStreamIdleTimeout(200*time.Millisecond).
		Complete(parentCtx, []harness.Message{harness.UserMessage{Text: "hi"}})
	if llm.CodeOf(err) != llm.CodeAborted {
		t.Fatalf("caller cancel code = %q, err=%v, want ABORTED", llm.CodeOf(err), err)
	}
}

func TestFantasyModelReplayIsolationAndAnthropicPrefixDigest(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "0"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", Delta: "plan"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "0", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_1"}}},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "0"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "c1", ToolCallName: "Bash", ToolCallInput: `{}`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	tools := []fantasysdk.Tool{fantasysdk.FunctionTool{Name: "Bash", InputSchema: map[string]any{"type": "object"}}}
	firstHistory := []harness.Message{harness.UserMessage{Text: "run"}}

	configured := NewModel(model, tools).
		WithSystemPrompt("sys-v1").
		WithRoute("anthropic", "claude-sonnet-4-6").
		WithPrefixBinding(true)
	first, err := configured.Complete(t.Context(), firstHistory)
	if err != nil {
		t.Fatal(err)
	}
	if source := first.Message.Source; source == nil || source.Kind != "model" || source.Provider != "anthropic" || source.Model != "claude-sonnet-4-6" {
		t.Fatalf("source = %+v", source)
	}
	gotReasoning := first.Message.ReasoningBlocks()
	if len(gotReasoning) != 1 || gotReasoning[0].Provider != "anthropic" ||
		gotReasoning[0].Model != "claude-sonnet-4-6" || gotReasoning[0].PrefixDigest == "" {
		t.Fatalf("expected stamped provenance and prefix digest, got %+v", gotReasoning)
	}

	model.parts = []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}
	history := []harness.Message{
		firstHistory[0],
		first.Message,
		harness.ToolResult{CallID: "c1", Text: "done"},
	}

	if _, err := configured.Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if len(model.calls[1].Prompt[2].Content) != 2 {
		t.Fatalf("unchanged prefix should keep reasoning+tool replay, got %#v", model.calls[1].Prompt[2].Content)
	}

	if _, err := configured.WithSystemPrompt("sys-v2").Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if len(model.calls[2].Prompt[2].Content) != 1 {
		t.Fatalf("changed system prompt should drop stale signed thinking, got %#v", model.calls[2].Prompt[2].Content)
	}

	changedHistory := slices.Clone(history)
	changedHistory[0] = harness.UserMessage{Text: "compacted summary"}
	if _, err := configured.Complete(t.Context(), changedHistory); err != nil {
		t.Fatal(err)
	}
	if len(model.calls[3].Prompt[2].Content) != 1 {
		t.Fatalf("changed prefix history should drop stale signed thinking, got %#v", model.calls[3].Prompt[2].Content)
	}

	if _, err := configured.WithRoute("openai", "gpt-5").WithPrefixBinding(false).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if len(model.calls[4].Prompt[2].Content) != 1 {
		t.Fatalf("cross-model switch should drop foreign reasoning blocks, got %#v", model.calls[4].Prompt[2].Content)
	}
}

func TestFantasyPreservesInterleavedAssistantBlocksAcrossTurnsAndFiltering(t *testing.T) {
	model := &stepTestModel{parts: []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "r1", Delta: "Thinking A"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "r1", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_a"}}},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "r1"},
		{Type: fantasysdk.StreamPartTypeTextStart, ID: "t1"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "t1", Delta: "Text A"},
		{Type: fantasysdk.StreamPartTypeTextEnd, ID: "t1"},
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "r2", Delta: "Thinking B"},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "r2", ProviderMetadata: fantasysdk.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_b"}}},
		{Type: fantasysdk.StreamPartTypeReasoningEnd, ID: "r2"},
		{Type: fantasysdk.StreamPartTypeTextStart, ID: "t2"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "t2", Delta: "Text B"},
		{Type: fantasysdk.StreamPartTypeTextEnd, ID: "t2"},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "call_1", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "call_1", Delta: `{"path":"a"}`},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "call_1"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "call_1", ToolCallName: "Read", ToolCallInput: `{"path":"a"}`},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonToolCalls},
	}}
	configured := NewModel(model, nil).
		WithSystemPrompt("sys").
		WithRoute("anthropic", "claude-sonnet-4-6").
		WithPrefixBinding(true)
	first, err := configured.Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	blocks := first.Message.ContentBlocks()
	if len(blocks) != 5 ||
		blocks[0].Type != harness.AssistantBlockTypeReasoning || blocks[0].Reasoning.Text != "Thinking A" ||
		blocks[1].Type != harness.AssistantBlockTypeText || blocks[1].Text != "Text A" ||
		blocks[2].Type != harness.AssistantBlockTypeReasoning || blocks[2].Reasoning.Text != "Thinking B" ||
		blocks[3].Type != harness.AssistantBlockTypeText || blocks[3].Text != "Text B" ||
		blocks[4].Type != harness.AssistantBlockTypeToolCall || blocks[4].Call.ID != "call_1" {
		t.Fatalf("interleaved blocks = %#v", blocks)
	}

	model.parts = []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "done"},
		{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "go"},
		first.Message,
		harness.ToolResult{CallID: "call_1", Text: "ok"},
	}
	if _, err := configured.Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	replayed := model.calls[1].Prompt[2].Content
	wantReplayed := []fantasysdk.MessagePart{
		fantasyReasoningPart(*blocks[0].Reasoning),
		fantasysdk.TextPart{Text: "Text A"},
		fantasyReasoningPart(*blocks[2].Reasoning),
		fantasysdk.TextPart{Text: "Text B"},
		fantasysdk.ToolCallPart{ToolCallID: "call_1", ToolName: "Read", Input: `{"path":"a"}`},
	}
	if !reflect.DeepEqual(replayed, wantReplayed) {
		t.Fatalf("replayed interleaved parts = %#v, want %#v", replayed, wantReplayed)
	}

	if _, err := configured.WithRoute("openai", "gpt-5").WithPrefixBinding(false).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	filtered := model.calls[2].Prompt[2].Content
	wantFiltered := []fantasysdk.MessagePart{
		fantasysdk.TextPart{Text: "Text A"},
		fantasysdk.TextPart{Text: "Text B"},
		fantasysdk.ToolCallPart{ToolCallID: "call_1", ToolName: "Read", Input: `{"path":"a"}`},
	}
	if !reflect.DeepEqual(filtered, wantFiltered) {
		t.Fatalf("filtered interleaved parts = %#v, want %#v", filtered, wantFiltered)
	}
}

func TestAssistantBlockAssemblerInterruptedBlocks(t *testing.T) {
	var assembler assistantBlockAssembler
	var finish *fantasysdk.StreamPart
	var reasoningDeltas []string
	callbacks := StreamCallbacks{
		OnReasoningDelta: func(_ string, delta string) error {
			reasoningDeltas = append(reasoningDeltas, delta)
			return nil
		},
	}
	for _, part := range []fantasysdk.StreamPart{
		{Type: fantasysdk.StreamPartTypeReasoningStart, ID: "r0", Delta: "think "},
		{Type: fantasysdk.StreamPartTypeReasoningDelta, ID: "r0", Delta: "open"},
		{Type: fantasysdk.StreamPartTypeTextStart, ID: "t0"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "t0", Delta: "   \n\t "},
		{Type: fantasysdk.StreamPartTypeTextStart, ID: "t1"},
		{Type: fantasysdk.StreamPartTypeTextDelta, ID: "t1", Delta: "visible prefix"},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "call_1", ToolCallName: "Bash"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "call_1", Delta: `{"command":"ls"}`},
		{Type: fantasysdk.StreamPartTypeToolInputEnd, ID: "call_1"},
		{Type: fantasysdk.StreamPartTypeToolCall, ID: "call_1", ToolCallName: "Bash", ToolCallInput: `{"command":"ls"}`},
		{Type: fantasysdk.StreamPartTypeToolInputStart, ID: "call_2", ToolCallName: "Read"},
		{Type: fantasysdk.StreamPartTypeToolInputDelta, ID: "call_2", Delta: `{"path":"a`},
	} {
		if err := processStreamPart(part, &assembler, &finish, callbacks); err != nil {
			t.Fatalf("processStreamPart(%v): %v", part.Type, err)
		}
	}
	if !reflect.DeepEqual(reasoningDeltas, []string{"open"}) {
		t.Fatalf("reasoningDeltas = %#v, want [open]", reasoningDeltas)
	}
	got := assembler.interruptedBlocks()
	if len(got) != 2 {
		t.Fatalf("interruptedBlocks len = %d, want 2: %#v", len(got), got)
	}
	if got[0].Type != harness.AssistantBlockTypeReasoning || got[0].Reasoning == nil || got[0].Reasoning.Text != "think open" {
		t.Fatalf("got[0] = %#v, want open reasoning block", got[0])
	}
	if got[1].Type != harness.AssistantBlockTypeText || got[1].Text != "visible prefix" {
		t.Fatalf("got[1] = %#v, want text block", got[1])
	}
}

func TestFantasyModelDropsUnsignedInterruptedReasoningOnReplay(t *testing.T) {
	model := &stepTestModel{
		parts: []fantasysdk.StreamPart{
			{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "continued"},
			{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
		},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "first"},
		harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "partial unsigned thought"}),
			harness.TextAssistantBlock("partial answer"),
		}),
		harness.UserMessage{Text: "second"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if len(model.calls) != 1 || len(model.calls[0].Prompt) != 3 {
		t.Fatalf("unexpected prompt messages: %#v", model.calls)
	}
	replayed := model.calls[0].Prompt[1].Content
	want := []fantasysdk.MessagePart{fantasysdk.TextPart{Text: "partial answer"}}
	if !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replayed interrupted assistant = %#v, want %#v", replayed, want)
	}
}

func TestFantasyModelSkipsLogOnlyRequestHeader(t *testing.T) {
	model := &stepTestModel{
		parts: []fantasysdk.StreamPart{
			{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
			{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop},
		},
	}
	history := []harness.Message{
		harness.RequestHeader{
			Reason: harness.RequestHeaderReasonInitial,
			Digest: "digest-1",
			Config: harness.RequestModelConfig{Model: "m1"},
			System: "sys",
		},
		harness.UnknownMessage{
			Kind: "future_annotation",
			Raw:  json.RawMessage(`{"kind":"future_annotation","ignorable":true}`),
		},
		harness.UserMessage{Text: "hello"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if len(model.calls) != 1 || len(model.calls[0].Prompt) != 1 || model.calls[0].Prompt[0].Role != fantasysdk.MessageRoleUser {
		t.Fatalf("unexpected outbound prompt: %#v", model.calls)
	}
}
