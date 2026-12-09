package cloudharness

import (
	"errors"
	"reflect"
	"testing"
)

func TestModelTransitionRejectsDuplicateToolCalls(t *testing.T) {
	call := ToolCall{ID: "dup", Name: "read", Arguments: "{}"}
	if _, err := ComputeModelTransition(ModelWork{AutoExecuteTools: true}, AssistantMessage{Calls: []ToolCall{call, call}}); !errors.Is(err, ErrUnexpectedInput) {
		t.Fatalf("duplicate calls error = %v, want ErrUnexpectedInput", err)
	}
}

func TestModelTransitionCanBeReplayed(t *testing.T) {
	work := ModelWork{}
	call := ToolCall{ID: "current", Name: "add", Arguments: "{}"}
	message := AssistantMessage{Calls: []ToolCall{call}}
	first, err := ComputeModelTransition(work, message)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ComputeModelTransition(work, message)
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
		name    string
		work    ModelWork
		message AssistantMessage
		pending Work
	}{
		{"text completes the turn", ModelWork{AutoExecuteTools: true}, AssistantMessage{Text: "done"}, nil},
		{"tool runs automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, AssistantMessage{Calls: []ToolCall{tool}}, ToolWork{Calls: []ToolCall{tool}}},
		{"multiple tools run automatically", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, AssistantMessage{Calls: []ToolCall{tool, second}}, ToolWork{Calls: []ToolCall{tool, second}}},
		{"choice waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, AssistantMessage{Calls: []ToolCall{choice}}, UserChoiceWork{Calls: []ToolCall{choice}}},
		{"mixed choice and tool waits for an answer", ModelWork{AutoExecuteTools: true, UserChoiceTool: choice.Name}, AssistantMessage{Calls: []ToolCall{tool, choice}}, UserChoiceWork{Calls: []ToolCall{tool, choice}}},
		{"choice routing must be enabled", ModelWork{AutoExecuteTools: true}, AssistantMessage{Calls: []ToolCall{choice}}, ToolWork{Calls: []ToolCall{choice}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ComputeModelTransition(tt.work, tt.message)
			want := Transition{Pending: tt.pending, Messages: []Message{tt.message}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("transition = %#v, %v, want %#v", got, err, want)
			}
		})
	}
}
