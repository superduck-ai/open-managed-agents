package codesessions

import (
	"errors"
	"reflect"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessModelFinishRejectsMissingAction(t *testing.T) {
	frame := HarnessModelFrame{Type: HarnessModelFinish, Result: &HarnessModelFinal{
		Facts:  HarnessModelFacts{EndedAt: time.Now()},
		Blocks: []HarnessModelBlock{{Text: "hello"}},
	}}
	if err := (&Service{}).applyHarnessModelFrame(t.Context(), &ModelRequest{}, frame); !errors.Is(err, ErrProtocol) {
		t.Fatalf("missing action = %v, want protocol error", err)
	}
}

func TestHarnessModelResultKeepsOnlyRestorableText(t *testing.T) {
	request := &ModelRequest{StartID: "start", CodeSessionID: "cse_test"}
	redacted := ModelRequestMessage{ID: "redacted", Type: "agent.message", Content: []ModelRequestContent{{Type: "redacted"}}}
	nontext := harnessTextResult(request, ModelRequestResult{Messages: []ModelRequestMessage{redacted}})
	if nontext.ErrorType != "invalid_response" || len(nontext.Messages) != 0 {
		t.Fatalf("non-text generation was accepted: %+v", nontext)
	}
	message := ModelRequestMessage{ID: "reply", Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: new("hello")}}}
	result := harnessTextResult(request, ModelRequestResult{Messages: []ModelRequestMessage{redacted, message}})
	if result.ErrorType != "" || len(result.Messages) != 1 || len(result.Messages[0].Content) != 1 ||
		len(result.EventIDs) != 1 || result.EventIDs[0] != request.harnessMessageID() || result.Messages[0].Content[0].Text == nil ||
		*result.Messages[0].Content[0].Text != "hello" {
		t.Fatalf("unexpected harness reply: %+v", result)
	}
}

func TestHarnessModelResultRejectsInvalidToolCalls(t *testing.T) {
	request := &ModelRequest{StartID: "start", CodeSessionID: "cse_test"}
	for _, input := range []ModelRequestResult{
		{ToolUseIDs: []string{"one"}, ToolUses: []ModelRequestToolUse{{ID: "two", Name: "Read", Input: []byte(`{}`)}}},
		{ToolUseIDs: []string{"one", "two"}, ToolUses: []ModelRequestToolUse{{ID: "one", Name: "Read", Input: []byte(`{}`)}, {ID: "two", Name: "Unknown", Input: []byte(`{}`)}}},
		{ToolUseIDs: []string{"dup", "dup"}, ToolUses: []ModelRequestToolUse{{ID: "dup", Name: "Read", Input: []byte(`{}`)}, {ID: "dup", Name: "Grep", Input: []byte(`{}`)}}},
	} {
		result := harnessTextResult(request, input)
		if result.ErrorType != "invalid_response" || len(result.ToolUses) != 0 {
			t.Fatalf("invalid tool calls accepted: %+v", result)
		}
	}
}

func TestHarnessModelResultKeepsMultipleToolCalls(t *testing.T) {
	request := &ModelRequest{StartID: "start", CodeSessionID: "cse_test"}
	result := harnessTextResult(request, ModelRequestResult{
		ToolUseIDs: []string{"one", "two"},
		ToolUses: []ModelRequestToolUse{
			{ID: "one", Name: "Read", Input: []byte(`{"file_path":"/tmp/a"}`)},
			{ID: "two", Name: "Grep", Input: []byte(`{"pattern":"ok"}`)},
		},
		harnessNext: HarnessModelTool,
	})
	if result.ErrorType != "" || len(result.ToolUses) != 2 || len(result.Messages) != 0 {
		t.Fatalf("unexpected multi-tool result: %+v", result)
	}
	want := harness.ToolWork{Calls: []harness.ToolCall{
		{ID: "one", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: "two", Name: "Grep", Arguments: `{"pattern":"ok"}`},
	}}
	transition, err := harnessModelTransition(request, result)
	if err != nil || !reflect.DeepEqual(transition.Pending, want) {
		t.Fatalf("multi-tool transition = %+v, %v", transition, err)
	}
}

func TestHarnessModelTransitionWaitsForRootChoice(t *testing.T) {
	read := ModelRequestToolUse{ID: "read", Name: "Read", Input: []byte(`{"file_path":"/tmp/a"}`)}
	choice := ModelRequestToolUse{ID: "pick", Name: sessioncontract.HarnessAskUserQuestion,
		Input: []byte(`{"questions":[{"id":"color","question":"Which color?","options":[{"label":"Blue"},{"label":"Green"}]}]}`)}
	request := &ModelRequest{}
	result := harnessTextResult(request, ModelRequestResult{
		ToolUseIDs: []string{read.ID, choice.ID}, ToolUses: []ModelRequestToolUse{read, choice}, harnessNext: HarnessModelUserChoice,
	})
	transition, err := harnessModelTransition(request, result)
	want := harness.UserChoiceWork{Calls: []harness.ToolCall{
		{ID: harness.ToolCallID(read.ID), Name: read.Name, Arguments: string(read.Input)},
		{ID: harness.ToolCallID(choice.ID), Name: choice.Name, Arguments: string(choice.Input)},
	}}
	if result.ErrorType != "" || err != nil || !reflect.DeepEqual(transition.Pending, want) {
		t.Fatalf("choice transition = %+v, %v, result error type = %q", transition, err, result.ErrorType)
	}
}

func TestHarnessModelTransitionRejectsDispatchOfUserChoice(t *testing.T) {
	result := ModelRequestResult{
		harnessNext: HarnessModelTool,
		ToolUses: []ModelRequestToolUse{
			{ID: "read", Name: "Read", Input: []byte(`{}`)},
			{ID: "pick", Name: sessioncontract.HarnessAskUserQuestion, Input: []byte(`{}`)},
		},
	}
	if _, err := harnessModelTransition(&ModelRequest{}, result); !errors.Is(err, ErrProtocol) {
		t.Fatalf("choice dispatched as a tool: %v", err)
	}
}

func TestHarnessToolLimitIncludesIncomingBatch(t *testing.T) {
	cases := []struct {
		existing int
		incoming int
		exceeded bool
	}{
		{existing: 0, incoming: db.HarnessMaxToolCalls, exceeded: false},
		{existing: 0, incoming: db.HarnessMaxToolCalls + 1, exceeded: true},
		{existing: db.HarnessMaxToolCalls - 1, incoming: 1, exceeded: false},
		{existing: db.HarnessMaxToolCalls - 1, incoming: 4, exceeded: true},
		{existing: db.HarnessMaxToolCalls, incoming: 1, exceeded: true},
	}
	for _, tc := range cases {
		if got := harnessToolLimitExceeded(tc.existing, tc.incoming); got != tc.exceeded {
			t.Fatalf("harnessToolLimitExceeded(%d, %d) = %t, want %t", tc.existing, tc.incoming, got, tc.exceeded)
		}
	}
}
