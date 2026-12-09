package fantasyadapter

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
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

func TestFantasyStreamPreservesReasoningAndReplaysMetadata(t *testing.T) {
	encrypted := "enc_reasoning_payload"
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "0"},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "0", Delta: "step "},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "0", Delta: "one"},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "0", ProviderMetadata: fantasy.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_"}}},
		{Type: fantasy.StreamPartTypeReasoningDelta, ID: "0", ProviderMetadata: fantasy.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "part"}}},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "0"},
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "1", ProviderMetadata: fantasy.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}}},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "1", ProviderMetadata: fantasy.ProviderMetadata{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}}},
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "2"},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "2", ProviderMetadata: fantasy.ProviderMetadata{openai.Name: &openai.ResponsesReasoningMetadata{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}}},
		{Type: fantasy.StreamPartTypeReasoningStart, ID: "3"},
		{Type: fantasy.StreamPartTypeReasoningEnd, ID: "3"},
		{Type: fantasy.StreamPartTypeTextDelta, ID: "4", Delta: "calling tool"},
		{Type: fantasy.StreamPartTypeToolCall, ID: "toolu_1", ToolCallName: "Read", ToolCallInput: `{"file_path":"/tmp/a"}`},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls},
	}}
	first, err := NewModel(model, nil).Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "Inspect."}})
	if err != nil {
		t.Fatal(err)
	}
	wantReasoning := []harness.ReasoningBlock{
		{Text: "step one", Signature: "sig_part"},
		{RedactedData: "opaque_1"},
		{ResponsesData: &harness.ReasoningResponsesData{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}},
		{},
	}
	if !reflect.DeepEqual(first.Message.Reasoning, wantReasoning) {
		t.Fatalf("collected reasoning = %#v, want %#v", first.Message.Reasoning, wantReasoning)
	}
	model.parts = []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "done"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
	}
	history := []harness.Message{
		harness.UserMessage{Text: "Inspect."},
		first.Message,
		harness.ToolResult{CallID: "toolu_1", Text: "ok"},
	}
	if _, err := NewModel(model, nil).Complete(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	wantAssistant := fantasy.Message{
		Role: fantasy.MessageRoleAssistant,
		Content: []fantasy.MessagePart{
			fantasy.ReasoningPart{
				Text:            "step one",
				ProviderOptions: fantasy.ProviderOptions{anthropic.Name: &anthropic.ReasoningOptionMetadata{Signature: "sig_part"}},
			},
			fantasy.ReasoningPart{
				ProviderOptions: fantasy.ProviderOptions{anthropic.Name: &anthropic.ReasoningOptionMetadata{RedactedData: "opaque_1"}},
			},
			fantasy.ReasoningPart{
				ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesReasoningMetadata{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}},
			},
			fantasy.ReasoningPart{},
			fantasy.TextPart{Text: "calling tool"},
			fantasy.ToolCallPart{ToolCallID: "toolu_1", ToolName: "Read", Input: `{"file_path":"/tmp/a"}`},
		},
	}
	if !reflect.DeepEqual(model.calls[1].Prompt[1], wantAssistant) {
		t.Fatalf("replayed assistant prompt = %#v, want %#v", model.calls[1].Prompt[1], wantAssistant)
	}
}

func TestFantasyModelPassesSamplingOptionsAndHeaders(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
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
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
	}}
	history := []harness.Message{
		harness.UserMessage{
			Text: "Read this",
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: tinyPNG},
				{Type: "text", Text: "Read this"},
			},
		},
		harness.AssistantMessage{
			Calls: []harness.ToolCall{{ID: "call_1", Name: "Read", Arguments: `{"file_path":"/tmp/a.png"}`}},
		},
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
	filePart, ok := prompt[0].Content[0].(fantasy.FilePart)
	if !ok || filePart.MediaType != "image/png" || len(filePart.Data) == 0 {
		t.Fatalf("user part[0] = %#v, want FilePart(image/png)", prompt[0].Content[0])
	}
	textPart, ok := prompt[0].Content[1].(fantasy.TextPart)
	if !ok || textPart.Text != "Read this" {
		t.Fatalf("user part[1] = %#v, want TextPart", prompt[0].Content[1])
	}
	toolPart, ok := prompt[2].Content[0].(fantasy.ToolResultPart)
	if !ok {
		t.Fatalf("tool part = %#v, want ToolResultPart", prompt[2].Content[0])
	}
	mediaOut, ok := toolPart.Output.(fantasy.ToolResultOutputContentMedia)
	if !ok || mediaOut.MediaType != "image/png" || mediaOut.Data != tinyPNG || mediaOut.Text != "badge" {
		t.Fatalf("tool output = %#v, want ToolResultOutputContentMedia", toolPart.Output)
	}
}

func TestFantasyModelCompletePromptAppliesAssembledPrompt(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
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
	if part, ok := model.calls[0].Prompt[0].Content[0].(fantasy.TextPart); !ok || part.Text != "assembled system" {
		t.Fatalf("system part = %#v", model.calls[0].Prompt[0])
	}
	if part, ok := model.calls[0].Prompt[2].Content[0].(fantasy.TextPart); !ok || part.Text != "assembled reminder" {
		t.Fatalf("reminder part = %#v", model.calls[0].Prompt[2])
	}
}

func TestFantasyModelProjectsOffloadedImagesAsPlaceholders(t *testing.T) {
	model := &stepTestModel{parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "ok"},
		{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
	}}
	history := []harness.Message{
		harness.UserMessage{
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "not-decoded-when-offloaded", Offloaded: true},
				{Type: "text", Text: "describe"},
			},
		},
		harness.AssistantMessage{Calls: []harness.ToolCall{{ID: "c1", Name: "shot", Arguments: "{}"}}},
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
	userText, ok := prompt[0].Content[0].(fantasy.TextPart)
	if !ok || userText.Text != offloadedImagePlaceholder {
		t.Fatalf("offloaded user image part = %#v, want placeholder TextPart", prompt[0].Content[0])
	}
	toolPart, ok := prompt[2].Content[0].(fantasy.ToolResultPart)
	if !ok {
		t.Fatalf("tool part = %#v", prompt[2].Content[0])
	}
	toolText, ok := toolPart.Output.(fantasy.ToolResultOutputContentText)
	if !ok || toolText.Text != "captured\n"+offloadedImagePlaceholder {
		t.Fatalf("offloaded tool output = %#v", toolPart.Output)
	}
}
