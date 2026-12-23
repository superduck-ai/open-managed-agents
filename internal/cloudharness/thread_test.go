package cloudharness

import (
	"errors"
	"reflect"
	"testing"
)

func TestModelTransitionRejectsDuplicateToolCalls(t *testing.T) {
	call := ToolCall{ID: "dup", Name: "read", Arguments: "{}"}
	if _, err := ComputeModelTransition(ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(call), ToolCallAssistantBlock(call)})}); !errors.Is(err, ErrUnexpectedInput) {
		t.Fatalf("duplicate calls error = %v, want ErrUnexpectedInput", err)
	}
}

func TestModelTransitionCanBeReplayed(t *testing.T) {
	work := ModelWork{}
	call := ToolCall{ID: "current", Name: "add", Arguments: "{}"}
	message := NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(call)})

	first, err := ComputeModelTransition(work, ModelCompleted{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	second, err := ComputeModelTransition(work, ModelCompleted{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	want := Transition{Pending: ApprovalWork{Calls: []ToolCall{call}, ApprovalIDs: []ToolCallID{call.ID}}, Messages: []Message{message}}
	if !reflect.DeepEqual(first, want) || !reflect.DeepEqual(first, second) {
		t.Fatalf("first = %#v, second = %#v, want %#v", first, second, want)
	}
}

func TestModelTransitionAfterCompletion(t *testing.T) {
	tool := ToolCall{ID: "call", Name: "read", Arguments: "{}"}
	second := ToolCall{ID: "call-2", Name: "grep", Arguments: "{}"}
	choice := ToolCall{ID: "choice", Name: "ask", Arguments: "{}"}
	for _, tt := range []struct {
		name         string
		work         ModelWork
		completed    ModelCompleted
		wantMessages []Message
		pending      Work
	}{
		{"text completes the turn", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: TextAssistantMessage("done"), FinishReason: FinishReasonStop}, []Message{TextAssistantMessage("done")}, nil},
		{"empty stop completes without appending assistant message", ModelWork{AutoExecuteTools: true}, ModelCompleted{FinishReason: FinishReasonStop}, nil, nil},
		{"reasoning only stop completes with reasoning message", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "quiet thought"})}), FinishReason: FinishReasonStop}, []Message{NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "quiet thought"})})}, nil},
		{"tool runs automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool)}), FinishReason: FinishReasonToolCalls}, []Message{NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool)})}, ToolWork{Calls: []ToolCall{tool}}},
		{"multiple tools run automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool), ToolCallAssistantBlock(second)}), FinishReason: FinishReasonToolCalls}, []Message{NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool), ToolCallAssistantBlock(second)})}, ToolWork{Calls: []ToolCall{tool, second}}},
		{"choice waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(choice)}), FinishReason: FinishReasonToolCalls}, []Message{NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(choice)})}, UserChoiceWork{Calls: []ToolCall{choice}}},
		{"mixed choice and tool waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool), ToolCallAssistantBlock(choice)}), FinishReason: FinishReasonToolCalls}, []Message{NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool), ToolCallAssistantBlock(choice)})}, UserChoiceWork{Calls: []ToolCall{tool, choice}}},
		{"choice routing must be enabled", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(choice)}), FinishReason: FinishReasonToolCalls}, []Message{NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(choice)})}, ToolWork{Calls: []ToolCall{choice}}},
		{"max tokens completes without dispatching calls", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "thought"}), TextAssistantBlock("partial"), ToolCallAssistantBlock(tool)}), FinishReason: FinishReasonMaxTokens}, []Message{NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "thought"}), TextAssistantBlock("partial")})}, nil},
		{"max tokens thinking only completes without text", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "deep thought"})}), FinishReason: FinishReasonMaxTokens}, []Message{NewAssistantMessage([]AssistantBlock{ReasoningAssistantBlock(ReasoningBlock{Text: "deep thought"})})}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ComputeModelTransition(tt.work, tt.completed)
			want := Transition{Pending: tt.pending, Messages: tt.wantMessages}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("transition = %#v, %v, want %#v", got, err, want)
			}
		})
	}
}

func TestModelTransitionMaxTokensToolOnlyDropsCallsWithoutEmptyMessage(t *testing.T) {
	tool := ToolCall{ID: "call", Name: "read", Arguments: "{}"}
	got, err := ComputeModelTransition(ModelWork{AutoExecuteTools: true}, ModelCompleted{
		Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(tool)}),

		FinishReason: FinishReasonMaxTokens,
	})
	if err != nil || got.Pending != nil || len(got.Messages) != 0 {
		t.Fatalf("max tokens tool-only transition = (%#v, %v), want empty transition with nil pending", got, err)
	}
}
