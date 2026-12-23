package codesessions

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
)

func TestHarnessAssistantRejectsConflictingText(t *testing.T) {
	for _, threadID := range []string{"", "child"} {
		request := previewTestRequest()
		request.toolThreadID = threadID
		request.harnessPreview.eventIDs = []string{request.harnessMessageID()}
		final := HarnessModelFinal{
			Blocks:          []HarnessModelBlock{{Text: "public"}},
			AssistantBlocks: []harness.AssistantBlock{harness.TextAssistantBlock("different")},
			Next:            HarnessModelDone,
		}
		phase, events, commit, err := captureAssistantStep(t, request, final)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("worker expected protocol error, got %v", err)
		}
		if phase != db.HarnessModelError || commit != nil || len(events) != 1 {
			t.Fatalf("inconsistent reply accepted: phase=%v events=%d commit=%v", phase, len(events), commit != nil)
		}
		var end modelRequestEvent
		if err := json.Unmarshal(events[0], &end); err != nil || end.Error == nil || end.Error.Type != "invalid_response" || !slices.Equal(end.EventIDs, request.harnessPreview.eventIDs) {
			t.Fatalf("unexpected failure event: %s", events[0])
		}
	}
}

func TestHarnessAssistantSnapshot(t *testing.T) {
	request := previewTestRequest()
	text := "answer"
	raw := ModelRequestResult{
		harnessNext: HarnessModelDone,
		Messages:    []ModelRequestMessage{{Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: &text, Source: &messagemedia.Source{Data: "private"}}}}},
	}
	step, err := deriveHarnessStep(request, raw)
	if err != nil || step.transition == nil || request.harnessPreview.finished {
		t.Fatalf("derive step: %+v %v", step, err)
	}
	text = "changed"
	block := step.result.Messages[0].Content[0]
	message := step.transition.Messages[0].(harness.AssistantMessage)
	if block.Source != nil || *block.Text != "answer" || message.TextContent("\n") != *block.Text || raw.Messages[0].Content[0].Source == nil {
		t.Fatalf("unexpected text snapshot: %+v %+v", block, message)
	}
}

func TestHarnessAssistantStep(t *testing.T) {
	private := harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "private", Signature: "secret"})
	for _, tc := range []struct {
		name   string
		blocks []harness.AssistantBlock
		hidden bool
	}{
		{"merged", []harness.AssistantBlock{private, harness.TextAssistantBlock("first\nsecond")}, false},
		{"split", []harness.AssistantBlock{private, harness.TextAssistantBlock("first"), harness.TextAssistantBlock("second")}, false},
		{"hidden", []harness.AssistantBlock{private, harness.TextAssistantBlock("first\nsecond")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := previewTestRequest()
			request.SuppressPublicOutput = tc.hidden
			request.harnessPreview.textBlocks = map[string]int{}
			for position, index := range []int{2, 1} {
				request.harnessPreview.textBlocks[maevents.StableAssistantEventID(request.CodeSessionID, request.StartID, index, "agent.message")] = position
			}
			final := HarnessModelFinal{
				Blocks:          []HarnessModelBlock{{Thinking: true}, {Index: 1, Text: "second"}, {Index: 2, Text: "first"}},
				AssistantBlocks: tc.blocks, Next: HarnessModelDone,
			}
			phase, events, commit, err := captureAssistantStep(t, request, final)
			if err != nil {
				t.Fatal(err)
			}
			if phase != db.HarnessModelEnd || commit == nil || !reflect.DeepEqual(commit.Message.Blocks, tc.blocks) || len(events) == 0 {
				t.Fatalf("unexpected completion: %v %+v", phase, commit)
			}
			var end modelRequestEvent
			if err := json.Unmarshal(events[len(events)-1], &end); err != nil || end.StartID != request.StartID {
				t.Fatalf("end: %+v %v", end, err)
			}
			if tc.hidden {
				if len(events) != 1 || len(end.EventIDs) != 0 {
					t.Fatalf("unexpected public output: %s", events)
				}
				return
			}
			for _, raw := range events {
				if strings.Contains(string(raw), "private") || strings.Contains(string(raw), "secret") {
					t.Fatal("private reasoning leaked")
				}
			}
			thinking := request.harnessThinkingID(maevents.StableAssistantEventID(request.CodeSessionID, request.StartID, 0, "agent.thinking"))
			if len(events) != 3 || !slices.Equal(end.EventIDs, []string{thinking, request.harnessMessageID()}) {
				t.Fatalf("events: %s", events)
			}
			var message ModelRequestMessage
			want := ModelRequestMessage{ID: request.harnessMessageID(), Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: new("first")}, {Type: "text", Text: new("second")}}}
			if err := json.Unmarshal(events[1], &message); err != nil || !reflect.DeepEqual(message, want) {
				t.Fatalf("message: %s", events[1])
			}
		})
	}
}

func captureAssistantStep(t *testing.T, request *ModelRequest, final HarnessModelFinal) (db.HarnessModelPhase, []json.RawMessage, *db.HarnessModelCompletion, error) {
	t.Helper()
	var phase db.HarnessModelPhase
	var events []json.RawMessage
	var commit *db.HarnessModelCompletion
	service := Service{sink: &capturingHarnessPhaseSink{onPublish: func(p db.HarnessModelPhase, e []json.RawMessage, c *db.HarnessModelCompletion) {
		phase, events, commit = p, e, c
	}}}
	final.Facts.EndedAt = time.Unix(123, 0).UTC()
	err := service.ApplyHarnessModelFrame(t.Context(), request, HarnessModelFrame{Type: HarnessModelFinish, Result: &final})
	return phase, events, commit, err
}
