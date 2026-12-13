package cloudharness

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestModelTransitionRejectsDuplicateToolCalls(t *testing.T) {
	call := ToolCall{ID: "dup", Name: "read", Arguments: "{}"}
	if _, err := ComputeModelTransition(ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{call, call}}}); !errors.Is(err, ErrUnexpectedInput) {
		t.Fatalf("duplicate calls error = %v, want ErrUnexpectedInput", err)
	}
}

func TestModelTransitionCanBeReplayed(t *testing.T) {
	work := ModelWork{}
	call := ToolCall{ID: "current", Name: "add", Arguments: "{}"}
	message := AssistantMessage{Calls: []ToolCall{call}}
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
		{"text completes the turn", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Text: "done"}, FinishReason: FinishReasonStop}, []Message{AssistantMessage{Text: "done"}}, nil},
		{"empty stop completes without appending assistant message", ModelWork{AutoExecuteTools: true}, ModelCompleted{FinishReason: FinishReasonStop}, nil, nil},
		{"reasoning only stop completes with reasoning message", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Reasoning: []ReasoningBlock{{Text: "quiet thought"}}}, FinishReason: FinishReasonStop}, []Message{AssistantMessage{Reasoning: []ReasoningBlock{{Text: "quiet thought"}}}}, nil},
		{"tool runs automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{tool}}, FinishReason: FinishReasonToolCalls}, []Message{AssistantMessage{Calls: []ToolCall{tool}}}, ToolWork{Calls: []ToolCall{tool}}},
		{"multiple tools run automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{tool, second}}, FinishReason: FinishReasonToolCalls}, []Message{AssistantMessage{Calls: []ToolCall{tool, second}}}, ToolWork{Calls: []ToolCall{tool, second}}},
		{"choice waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{choice}}, FinishReason: FinishReasonToolCalls}, []Message{AssistantMessage{Calls: []ToolCall{choice}}}, UserChoiceWork{Calls: []ToolCall{choice}}},
		{"mixed choice and tool waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{tool, choice}}, FinishReason: FinishReasonToolCalls}, []Message{AssistantMessage{Calls: []ToolCall{tool, choice}}}, UserChoiceWork{Calls: []ToolCall{tool, choice}}},
		{"choice routing must be enabled", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{choice}}, FinishReason: FinishReasonToolCalls}, []Message{AssistantMessage{Calls: []ToolCall{choice}}}, ToolWork{Calls: []ToolCall{choice}}},
		{"max tokens completes without dispatching calls", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Text: "partial", Reasoning: []ReasoningBlock{{Text: "thought"}}, Calls: []ToolCall{tool}}, FinishReason: FinishReasonMaxTokens}, []Message{AssistantMessage{Text: "partial", Reasoning: []ReasoningBlock{{Text: "thought"}}}}, nil},
		{"max tokens thinking only completes without text", ModelWork{AutoExecuteTools: true}, ModelCompleted{Message: AssistantMessage{Reasoning: []ReasoningBlock{{Text: "deep thought"}}}, FinishReason: FinishReasonMaxTokens}, []Message{AssistantMessage{Reasoning: []ReasoningBlock{{Text: "deep thought"}}}}, nil},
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
		Message:      AssistantMessage{Calls: []ToolCall{tool}},
		FinishReason: FinishReasonMaxTokens,
	})
	if err != nil || got.Pending != nil || len(got.Messages) != 0 {
		t.Fatalf("max tokens tool-only transition = (%#v, %v), want empty transition with nil pending", got, err)
	}
}

func TestInterruptedToolResultsDistinguishDispatchState(t *testing.T) {
	first := ToolCall{ID: "call-1", Name: "read", Arguments: "{}"}
	second := ToolCall{ID: "call-2", Name: "write", Arguments: "{}"}

	approvalMsgs := interruptedToolResults(ApprovalWork{Calls: []ToolCall{first}})
	if len(approvalMsgs) != 1 {
		t.Fatalf("approval interrupted results = %+v", approvalMsgs)
	}
	approvalRes := approvalMsgs[0].(ToolResult)
	if !approvalRes.Failed || !strings.Contains(approvalRes.Text, "ABORTED_BEFORE_DISPATCH") {
		t.Fatalf("approval interrupted result = %+v, want ABORTED_BEFORE_DISPATCH", approvalRes)
	}

	undispatchedMsgs := interruptedToolResults(ToolWork{
		Calls:      []ToolCall{first, second},
		Received:   []ToolResult{{CallID: first.ID, Text: "ok"}},
		Dispatched: false,
	})
	if len(undispatchedMsgs) != 2 {
		t.Fatalf("undispatched tool results = %+v", undispatchedMsgs)
	}
	undispatchedRes := undispatchedMsgs[1].(ToolResult)
	if !undispatchedRes.Failed || !strings.Contains(undispatchedRes.Text, "ABORTED_BEFORE_DISPATCH") {
		t.Fatalf("undispatched tool result = %+v, want ABORTED_BEFORE_DISPATCH", undispatchedRes)
	}

	dispatchedMsgs := interruptedToolResults(ToolWork{
		Calls:      []ToolCall{first, second},
		Received:   []ToolResult{{CallID: first.ID, Text: "ok"}},
		Dispatched: true,
	})
	if len(dispatchedMsgs) != 2 {
		t.Fatalf("dispatched tool results = %+v", dispatchedMsgs)
	}
	dispatchedRes := dispatchedMsgs[1].(ToolResult)
	if !dispatchedRes.Failed || !strings.Contains(dispatchedRes.Text, "TOOL_OUTCOME_UNKNOWN") {
		t.Fatalf("dispatched tool result = %+v, want TOOL_OUTCOME_UNKNOWN", dispatchedRes)
	}
}
