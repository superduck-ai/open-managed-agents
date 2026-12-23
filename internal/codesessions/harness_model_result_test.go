package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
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
	if err := (&Service{}).ApplyHarnessModelFrame(t.Context(), &ModelRequest{}, frame); !errors.Is(err, ErrProtocol) {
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

func TestHarnessSummaryPromptMatchesCrushSections(t *testing.T) {
	prompt, err := HarnessSummaryPrompt()
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"## Current State", "## Files & Changes", "## Technical Context", "## Strategy & Approach", "## Exact Next Steps"} {
		if !strings.Contains(prompt, section) {
			t.Fatalf("summary prompt missing section %q", section)
		}
	}
	if got := HarnessSummaryUserPrompt(); got != "Provide a detailed summary of our conversation above." {
		t.Fatalf("summary user prompt = %q", got)
	}
}

func TestHarnessCompactionEndModelRequestSuppressesPublicOutput(t *testing.T) {
	var captured *db.HarnessModelCompletion
	var capturedEvents []json.RawMessage
	sink := &capturingHarnessCompactionSink{
		onPublish: func(events []json.RawMessage, commit *db.HarnessModelCompletion) {
			capturedEvents = events
			captured = commit
		},
	}
	service := &Service{sink: sink}
	request := &ModelRequest{
		StartID:              "sevt_start",
		CodeSessionID:        "cse_test",
		ThreadID:             "sthr_primary",
		Model:                "claude-sonnet-4-6",
		SuppressPublicOutput: true,
		harnessCompaction:    true,
		harnessLease:         &db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}, Epoch: 1},
	}
	err := service.EndModelRequest(t.Context(), request, ModelRequestResult{
		EndedAt:                    time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC),
		harnessNext:                HarnessModelCompacted,
		harnessCompactedThroughSeq: 7,
		harnessCompactionSummary:   "## Current State\nDone.",
		Messages:                   []ModelRequestMessage{{ID: "m1", Type: "agent.message"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if captured == nil || captured.CompactedThroughSeq != 7 || captured.CompactionSummary != "## Current State\nDone." {
		t.Fatalf("captured compaction commit = %+v", captured)
	}
	if len(capturedEvents) != 1 || !strings.Contains(string(capturedEvents[0]), `"span.model_request_end"`) {
		t.Fatalf("compaction leaked non-span public events: %s", capturedEvents)
	}
	if err := service.EndModelRequest(t.Context(), request, ModelRequestResult{
		EndedAt:     time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC),
		harnessNext: HarnessModelDone,
	}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("expected ErrProtocol for mismatched compaction action, got %v", err)
	}
}

type capturingHarnessCompactionSink struct {
	recordingWorkerStreamSink
	onPublish func([]json.RawMessage, *db.HarnessModelCompletion)
}

func (s *capturingHarnessCompactionSink) PublishHarnessModelEvents(_ context.Context, _ db.CodeSession, _ db.HarnessTurnLease, _ db.HarnessModelPhase, events []json.RawMessage, commit *db.HarnessModelCompletion) error {
	s.onPublish(events, commit)
	return nil
}

func TestHarnessModelStreamPersistsReasoningPrivatelyWithoutPublicLeak(t *testing.T) {
	var captured *db.HarnessModelCompletion
	var capturedEvents []json.RawMessage
	sink := &capturingHarnessCompactionSink{
		onPublish: func(events []json.RawMessage, commit *db.HarnessModelCompletion) {
			capturedEvents = events
			captured = commit
		},
	}
	service := &Service{sink: sink}
	request := &ModelRequest{
		StartID:       "sevt_start",
		CodeSessionID: "cse_test",
		ThreadID:      "sthr_primary",
		Model:         "default/anthropic/claude-sonnet-4-6",
		harnessLease:  &db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}, Epoch: 1},
	}
	wantReasoning := []harness.ReasoningBlock{
		{Text: "secret reasoning", Signature: "sig_secret"},
		{RedactedData: "opaque_redacted"},
	}
	final := HarnessModelFinal{
		Facts:     HarnessModelFacts{EndedAt: time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)},
		Blocks:    []HarnessModelBlock{{Index: 0, Thinking: true}, {Index: 1, Thinking: true}, {Index: 2, Text: "final answer"}},
		Reasoning: wantReasoning,
		Next:      HarnessModelDone,
	}
	if err := service.EndModelRequest(t.Context(), request, final.requestResult(request)); err != nil {
		t.Fatal(err)
	}
	if captured == nil || !reflect.DeepEqual(captured.Message.ReasoningBlocks(), wantReasoning) || captured.Message.TextContent("\n") != "final answer" {
		t.Fatalf("captured completion = %#v, want reasoning %#v", captured, wantReasoning)
	}
	if src := captured.Message.Source; src == nil || src.Kind != "model" || src.Provider != "default" || src.Model != request.Model {
		t.Fatalf("model source = %+v", src)
	}
	for _, raw := range capturedEvents {
		text := string(raw)
		for _, secret := range []string{"secret reasoning", "sig_secret", "opaque_redacted"} {
			if strings.Contains(text, secret) {
				t.Fatalf("public event leaked private reasoning %q: %s", secret, text)
			}
		}
	}
	toolFinal := HarnessModelFinal{
		Facts:     HarnessModelFacts{EndedAt: time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)},
		Blocks:    []HarnessModelBlock{{Index: 0, Thinking: true}, {Index: 1, Thinking: true}},
		Reasoning: wantReasoning,
		Calls:     []harness.ToolCall{{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}},
		Next:      HarnessModelTool,
	}
	toolResult := harnessTextResult(request, toolFinal.requestResult(request))
	transition, err := harnessModelTransition(request, toolResult)
	if err != nil {
		t.Fatal(err)
	}
	assistant, ok := transition.Messages[0].(harness.AssistantMessage)
	if !ok || !reflect.DeepEqual(assistant.ReasoningBlocks(), wantReasoning) || len(assistant.ToolCalls()) != 1 {
		t.Fatalf("tool transition assistant = %#v, want reasoning %#v", transition.Messages[0], wantReasoning)
	}
}

func TestHarnessModelStreamCommitsRuntimeContextSnapshot(t *testing.T) {
	var captured *db.HarnessModelCompletion
	sink := &capturingHarnessCompactionSink{
		onPublish: func(_ []json.RawMessage, commit *db.HarnessModelCompletion) {
			captured = commit
		},
	}
	service := &Service{sink: sink}
	request := &ModelRequest{
		StartID:       "sevt_start",
		CodeSessionID: "cse_test",
		ThreadID:      "sthr_primary",
		Model:         "claude-sonnet-4-6",
		harnessLease:  &db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-ctx"}, Epoch: 1},
	}
	snapshotMsg := HarnessInjectedMessage{
		ID:   "evt-1:runtime-context:abc",
		Text: "Current runtime context. This snapshot supersedes earlier runtime-context snapshots.\n\nWorking directory: /workspace",
		Source: &harness.UserMessageSource{
			Kind:     harness.MessageSourceRuntimeContext,
			Form:     "snapshot",
			Sections: []harness.ContextSection{{Name: "working-directory", Text: "Working directory: /workspace"}},
		},
	}
	final := HarnessModelFinal{
		Facts:            HarnessModelFacts{EndedAt: time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)},
		Blocks:           []HarnessModelBlock{{Index: 0, Text: "done"}},
		InjectedMessages: []HarnessInjectedMessage{snapshotMsg},
		Next:             HarnessModelDone,
	}
	if err := service.EndModelRequest(t.Context(), request, final.requestResult(request)); err != nil {
		t.Fatalf("EndModelRequest with runtime-context snapshot failed: %v", err)
	}
	if captured == nil || len(captured.InjectedMessages) != 1 || captured.InjectedMessages[0].ID != snapshotMsg.ID {
		t.Fatalf("captured completion injected messages = %#v, want %q", captured, snapshotMsg.ID)
	}
	user, ok := captured.InjectedMessages[0].Message.(harness.UserMessage)
	if !ok || user.Source == nil || user.Source.Kind != harness.MessageSourceRuntimeContext || len(user.Source.Sections) != 1 {
		t.Fatalf("captured runtime-context message = %#v", captured.InjectedMessages[0].Message)
	}
}

func TestHarnessModelStreamCommitsAndValidatesRequestHeader(t *testing.T) {
	var captured *db.HarnessModelCompletion
	sink := &capturingHarnessCompactionSink{
		onPublish: func(_ []json.RawMessage, commit *db.HarnessModelCompletion) {
			captured = commit
		},
	}
	service := &Service{sink: sink}
	request := &ModelRequest{
		StartID:       "sevt_start",
		CodeSessionID: "cse_test",
		ThreadID:      "sthr_primary",
		Model:         "claude-sonnet-4-6",
		harnessLease:  &db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-hdr"}, Epoch: 1},
	}
	cfg := harness.RequestModelConfig{
		Provider:        "anthropic",
		Model:           "anthropic/claude-sonnet-4-6",
		APIBackend:      "messages",
		MaxOutputTokens: 16384,
	}
	header := harness.RequestHeader{
		Reason: harness.RequestHeaderReasonInitial,
		Digest: harness.ComputeRequestHeaderDigest(cfg, "system prompt", nil),
		Config: cfg,
		System: "system prompt",
	}
	final := HarnessModelFinal{
		Facts:  HarnessModelFacts{EndedAt: time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)},
		Blocks: []HarnessModelBlock{{Index: 0, Text: "done"}},
		RequestHeader: &HarnessRequestHeader{
			ID:     "turn-hdr:1:request_header",
			Header: header,
		},
		Next: HarnessModelDone,
	}
	if err := service.EndModelRequest(t.Context(), request, final.requestResult(request)); err != nil {
		t.Fatalf("EndModelRequest with request header failed: %v", err)
	}
	if captured == nil || captured.RequestHeader == nil || captured.RequestHeader.ID != "turn-hdr:1:request_header" {
		t.Fatalf("captured request header = %#v", captured)
	}
	gotHeader, ok := captured.RequestHeader.Message.(harness.RequestHeader)
	if !ok || gotHeader.Digest != header.Digest || gotHeader.System != "system prompt" {
		t.Fatalf("captured request header message = %#v", captured.RequestHeader.Message)
	}

	invalid := final
	invalid.RequestHeader = &HarnessRequestHeader{
		ID:     "turn-hdr:1:request_header",
		Header: harness.RequestHeader{Reason: "invalid"},
	}
	if err := service.EndModelRequest(t.Context(), request, invalid.requestResult(request)); err == nil {
		t.Fatal("expected invalid request header to fail validation")
	}
}

func TestHarnessInStepCompactionEndModelRequestUsesThinkingPhase(t *testing.T) {
	var capturedPhase db.HarnessModelPhase
	var capturedCommit *db.HarnessModelCompletion
	var capturedEvents []json.RawMessage
	sink := &capturingHarnessPhaseSink{
		onPublish: func(phase db.HarnessModelPhase, events []json.RawMessage, commit *db.HarnessModelCompletion) {
			capturedPhase = phase
			capturedEvents = events
			capturedCommit = commit
		},
	}
	service := &Service{sink: sink}
	request := &ModelRequest{
		StartID:                 "sevt_instep",
		CodeSessionID:           "cse_test",
		ThreadID:                "sthr_primary",
		Model:                   "default/deepseek/deepseek-flash",
		SuppressPublicOutput:    true,
		harnessInStepCompaction: true,
		harnessLease:            &db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}, Epoch: 1},
	}
	err := service.EndModelRequest(t.Context(), request, ModelRequestResult{
		EndedAt:     time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC),
		harnessNext: HarnessModelCompacted,
		Messages:    []ModelRequestMessage{{ID: "m1", Type: "agent.message"}},
		Usage:       ModelRequestUsage{InputTokens: new(int64(120)), OutputTokens: new(int64(45))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if capturedPhase != db.HarnessModelThinking {
		t.Fatalf("captured phase = %v, want HarnessModelThinking", capturedPhase)
	}
	if capturedCommit != nil {
		t.Fatalf("expected nil completion commit, got %+v", capturedCommit)
	}
	if len(capturedEvents) != 1 || !strings.Contains(string(capturedEvents[0]), `"span.model_request_end"`) || !strings.Contains(string(capturedEvents[0]), `"sevt_instep"`) {
		t.Fatalf("unexpected events: %s", capturedEvents)
	}
}

type capturingHarnessPhaseSink struct {
	recordingWorkerStreamSink
	onPublish func(db.HarnessModelPhase, []json.RawMessage, *db.HarnessModelCompletion)
}

func (s *capturingHarnessPhaseSink) PublishHarnessModelEvents(_ context.Context, _ db.CodeSession, _ db.HarnessTurnLease, phase db.HarnessModelPhase, events []json.RawMessage, commit *db.HarnessModelCompletion) error {
	s.onPublish(phase, events, commit)
	return nil
}

func TestHarnessCompactionNoticeIdentity(t *testing.T) {
	var got []json.RawMessage
	service := &Service{sink: &capturingHarnessCompactionSink{onPublish: func(events []json.RawMessage, _ *db.HarnessModelCompletion) { got = events }}}
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Status: "active", ExternalID: "cs", SessionUUID: "root"}, Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{SessionUUID: "root"}}}
	service.primaryThreadIDs.Store("root", "sthr_primary")
	summary := &db.HarnessStepSummary{ThreadID: "root", CompactionID: "cmp", Summary: "private", UpToSeq: 3}
	publish := func(id string) error {
		return service.PublishHarnessCompactedEvent(t.Context(), claim, id, 42, summary)
	}
	if !errors.Is(publish("different"), db.ErrInvalidState) || len(got) != 0 {
		t.Fatal("accepted mismatched compaction ID")
	}
	summary.ThreadID = "child"
	if !errors.Is(publish("cmp"), db.ErrInvalidState) || len(got) != 0 {
		t.Fatal("accepted mismatched thread")
	}
	summary.ThreadID = "root"
	if err := publish("cmp"); err != nil || len(got) != 1 {
		t.Fatalf("events=%s err=%v", got, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got[0], &fields); err != nil || len(fields) != 5 || string(fields["type"]) != `"agent.thread_context_compacted"` || string(fields["pre_compaction_tokens"]) != "42" || string(fields["_owner_session_thread_id"]) != `"sthr_primary"` || fields["id"] == nil || fields["processed_at"] == nil || strings.Contains(string(got[0]), "private") {
		t.Fatalf("notice=%s err=%v", got, err)
	}
}
