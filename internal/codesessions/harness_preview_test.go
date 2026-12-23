package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

type failingHarnessPreviewSink struct {
	recordingWorkerStreamSink
	failedSequence uint64
}

type recordingHarnessModelSink struct {
	recordingWorkerStreamSink
	events [][]json.RawMessage
	phases []db.HarnessModelPhase
	err    error
}

func (s *recordingHarnessModelSink) PublishHarnessModelEvents(_ context.Context, _ db.CodeSession, _ db.HarnessTurnLease, phase db.HarnessModelPhase, events []json.RawMessage, _ *db.HarnessModelCompletion) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, events)
	s.phases = append(s.phases, phase)
	return nil
}

func (s *failingHarnessPreviewSink) PublishCodeSessionStreamEvent(ctx context.Context, route CodeSessionStreamRoute, epoch int64, payload json.RawMessage) error {
	if route.PreviewSequence == s.failedSequence {
		return errors.New("preview delivery unavailable")
	}
	return s.recordingWorkerStreamSink.PublishCodeSessionStreamEvent(ctx, route, epoch, payload)
}

func TestHarnessPreviewDropsTailAfterPublishFailure(t *testing.T) {
	service := newTestService(t, nil)
	sink := &failingHarnessPreviewSink{failedSequence: 3}
	service.SetPublicEventSink(sink)
	request := previewTestRequest()
	service.PublishHarnessModelText(t.Context(), request, "upstream", 0, "first")
	if request.HarnessPreviewStopped() {
		t.Fatal("preview stopped before delivery failed")
	}
	service.PublishHarnessModelText(t.Context(), request, "upstream", 0, " missing")
	if !request.HarnessPreviewStopped() {
		t.Fatal("worker did not observe failed preview")
	}
	service.PublishHarnessModelText(t.Context(), request, "upstream", 0, " tail")
	result := harnessTextResult(request, ModelRequestResult{ErrorType: "provider_error"})
	if len(sink.publications) != 2 || len(result.Messages) != 0 || !slices.Equal(result.EventIDs, []string{request.harnessMessageID()}) {
		t.Fatalf("publications=%d, failed result=%+v", len(sink.publications), result)
	}
	service.PublishHarnessModelText(t.Context(), request, "upstream", 0, "after completion")
	if len(sink.publications) != 2 {
		t.Fatal("published after the model request ended")
	}
}

func TestHarnessPreviewReconcilesTextBlocksAndThinking(t *testing.T) {
	service := newTestService(t, nil)
	sink := &recordingWorkerStreamSink{}
	service.SetPublicEventSink(sink)
	request := previewTestRequest()
	if err := service.StartModelThinking(t.Context(), request, "upstream", 0); err != nil {
		t.Fatal(err)
	}
	service.PublishHarnessModelText(t.Context(), request, "upstream", 3, "hello")
	service.PublishHarnessModelText(t.Context(), request, "upstream", 3, " world")
	service.PublishHarnessModelText(t.Context(), request, "upstream", 2, "second block")
	if len(sink.publications) != 5 {
		t.Fatalf("publications = %d, want 5", len(sink.publications))
	}
	textID := request.harnessMessageID()
	thinkingBlock := maevents.StableAssistantEventID(request.CodeSessionID, "upstream", 0, "agent.thinking")
	thinkingID := request.harnessThinkingID(thinkingBlock)
	assertHarnessPreviewPayload(t, sink.publications[0], request, 0, modelPreviewStart{
		Type: "event_start", Event: modelPreviewTarget{Type: "agent.thinking", ID: thinkingID},
	})
	assertHarnessPreviewPayload(t, sink.publications[1], request, 1, modelPreviewStart{
		Type: "event_start", Event: modelPreviewTarget{Type: "agent.message", ID: textID},
	})
	for i, text := range []string{"hello", " world", "second block"} {
		index := 0
		if i == 2 {
			index = 1
		}
		assertHarnessPreviewPayload(t, sink.publications[i+2], request, uint64(i+2), modelPreviewDelta{
			Type: "event_delta", EventID: textID,
			Delta: modelPreviewContentDelta{Type: "content_delta", Index: index, Content: ModelRequestContent{Type: "text", Text: &text}},
		})
	}
	result := harnessTextResult(request, ModelRequestResult{Messages: []ModelRequestMessage{
		{ID: thinkingBlock, Type: "agent.thinking", Content: []ModelRequestContent{{Type: "thinking", Text: new("private")}}},
		{ID: maevents.StableAssistantEventID(request.CodeSessionID, "upstream", 2, "agent.message"), Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: new("second block")}}},
		{ID: maevents.StableAssistantEventID(request.CodeSessionID, "upstream", 3, "agent.message"), Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: new("hello world")}}},
	}})
	if result.ErrorType != "" || !slices.Equal(result.EventIDs, []string{thinkingID, textID}) ||
		len(result.Messages) != 2 || len(result.Messages[0].Content) != 0 || len(result.Messages[1].Content) != 2 ||
		*result.Messages[1].Content[0].Text != "hello world" || *result.Messages[1].Content[1].Text != "second block" {
		t.Fatalf("buffered result = %+v", result)
	}
}

func TestHarnessThinkingFinalPublishesOnce(t *testing.T) {
	for _, earlyFailure := range []bool{true, false} {
		endedAt := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
		service := newTestService(t, nil)
		sink := &recordingHarnessModelSink{}
		service.SetPublicEventSink(sink)
		request := previewTestRequest()
		if err := service.StartModelThinking(t.Context(), request, request.StartID, 0); err != nil {
			t.Fatal(err)
		}
		blockID := maevents.StableAssistantEventID(request.CodeSessionID, request.StartID, 0, "agent.thinking")
		eventID := request.harnessThinkingID(blockID)
		if earlyFailure {
			sink.err = errors.New("early publication unavailable")
		}
		if err := service.EndModelThinking(t.Context(), request, request.StartID, 0); (err != nil) != earlyFailure {
			t.Fatalf("thinking completion error=%v, expected failure=%t", err, earlyFailure)
		}
		wantPhases := []db.HarnessModelPhase{db.HarnessModelEnd}
		if !earlyFailure {
			if err := service.EndModelThinking(t.Context(), request, request.StartID, 0); err != nil {
				t.Fatal(err)
			}
			wantPhases = []db.HarnessModelPhase{db.HarnessModelThinking, db.HarnessModelEnd}
		}
		sink.err = nil
		frame := HarnessModelFrame{Type: HarnessModelFinish, Result: &HarnessModelFinal{
			Facts:  HarnessModelFacts{EndedAt: endedAt},
			Blocks: []HarnessModelBlock{{Index: 0, Thinking: true}, {Index: 1, Text: "answer"}},
			Next:   HarnessModelDone,
		}}
		if err := service.ApplyHarnessModelFrame(t.Context(), request, frame); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sink.phases, wantPhases) || len(slices.Concat(sink.events...)) != 3 {
			t.Fatalf("model publications: %v, %s", sink.phases, sink.events)
		}
		events := slices.Concat(sink.events...)
		var thinking struct {
			ModelRequestMessage
			ProcessedAt time.Time `json:"processed_at"`
		}
		if err := json.Unmarshal(events[0], &thinking); err != nil || thinking.ID != eventID || thinking.Type != "agent.thinking" || len(thinking.Content) != 0 {
			t.Fatalf("thinking completion=%+v, %v", thinking, err)
		}
		if earlyFailure != thinking.ProcessedAt.Equal(endedAt) {
			t.Fatalf("thinking processed_at=%v, gateway ended_at=%v, early failure=%t", thinking.ProcessedAt, endedAt, earlyFailure)
		}
		for i, kind := range []string{"agent.message", "span.model_request_end"} {
			var event modelRequestEvent
			if err := json.Unmarshal(events[i+1], &event); err != nil || event.Type != kind ||
				!event.ProcessedAt.Equal(thinking.ProcessedAt) {
				t.Fatalf("completion event=%+v, err=%v, want type=%s at %v", event, err, kind, thinking.ProcessedAt)
			}
			if kind == "span.model_request_end" && !event.CreatedAt.Equal(endedAt) {
				t.Fatalf("model end source time=%v, want %v", event.CreatedAt, endedAt)
			}
		}
	}
}

func previewTestRequest() *ModelRequest {
	return &ModelRequest{StartID: "request", CodeSessionID: "code", harnessLease: &db.HarnessTurnLease{Epoch: 7},
		codeSession: db.CodeSession{WorkspaceUUID: "workspace", SessionExternalID: "session"}}
}

func assertHarnessPreviewPayload(t *testing.T, publication workerStreamPublication, request *ModelRequest, sequence uint64, payload any) {
	t.Helper()
	want, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if publication.route.ModelRequestID != request.StartID || publication.route.PreviewSequence != sequence ||
		publication.workerEpoch != request.harnessLease.Epoch || string(publication.payload) != string(want) {
		t.Fatalf("preview=%+v %s, want sequence %d and payload %s", publication.route, publication.payload, sequence, want)
	}
}

func TestHarnessRetryBlockedClosesOriginalSpan(t *testing.T) {
	service := newTestService(t, nil)
	sink := &recordingHarnessModelSink{}
	service.SetPublicEventSink(sink)
	request := previewTestRequest()
	request.harnessRetryBlocked = true
	err := service.ApplyHarnessModelFrame(t.Context(), request, HarnessModelFrame{Type: HarnessModelFinish, Result: &HarnessModelFinal{Facts: HarnessModelFacts{ErrorType: "rate_limit_error", EndedAt: time.Now().UTC()}}})
	if err != nil || !slices.Equal(sink.phases, []db.HarnessModelPhase{db.HarnessModelRetryBlocked}) || len(sink.events[0]) != 1 {
		t.Fatalf("phases=%v err=%v", sink.phases, err)
	}
	var end modelRequestEvent
	if err := json.Unmarshal(sink.events[0][0], &end); err != nil || end.Type != "span.model_request_end" || end.StartID != request.StartID || end.Error == nil {
		t.Fatalf("end=%+v err=%v", end, err)
	}
}

func TestHarnessModelStartOwner(t *testing.T) {
	for _, tc := range []struct{ thread, owner string }{
		{"child", "sthr_child"},
		{"session", ""},
		{"", ""},
	} {
		sink := &recordingHarnessModelSink{}
		s := &Service{sink: sink}
		req := &ModelRequest{ThreadID: "sthr_child", harnessLease: &db.HarnessTurnLease{Ref: db.HarnessTurnRef{SessionUUID: "session", ThreadUUID: tc.thread}}}
		if tc.thread != "child" {
			req.ThreadID = "sthr_primary"
		}
		for _, kind := range []string{"span.model_request_start", "span.model_request_end"} {
			if err := s.publishModelRequestEvent(t.Context(), req, modelRequestEvent{Type: kind}, nil, nil); err != nil {
				t.Fatal(err)
			}
			var event modelRequestEvent
			if err := json.Unmarshal(sink.events[len(sink.events)-1][0], &event); err != nil {
				t.Fatal(err)
			}
			want := tc.owner
			if kind == "span.model_request_end" {
				want = req.ThreadID
			}
			if event.OwnerThreadID != want {
				t.Fatalf("%s thread %q owner %q, want %q", kind, tc.thread, event.OwnerThreadID, want)
			}
		}
	}
}

func TestHarnessDrainDistinguishesCancellation(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  db.HarnessModelPhase
	}{
		{context.Canceled, db.HarnessModelError},
		{context.DeadlineExceeded, db.HarnessModelError},
		{ErrHarnessDrainTimeout, db.HarnessModelDrained},
	} {
		service := newTestService(t, nil)
		sink := &recordingHarnessModelSink{}
		service.SetPublicEventSink(sink)
		request := previewTestRequest()
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(tc.cause)
		service.AbortHarnessModelStream(ctx, request, HarnessModelFacts{Usage: ModelRequestUsage{InputTokens: new(int64(17))}})
		if !slices.Equal(sink.phases, []db.HarnessModelPhase{tc.want}) || len(sink.events[0]) != 1 {
			t.Fatalf("cause=%v phases=%v", tc.cause, sink.phases)
		}
		var end modelRequestEvent
		if err := json.Unmarshal(sink.events[0][0], &end); err != nil || end.StartID != request.StartID || end.Error == nil || end.Error.Type != "incomplete_response" || end.Usage == nil || end.Usage.InputTokens == nil || *end.Usage.InputTokens != 17 {
			t.Fatalf("aborted request lost facts: %+v err=%v", end, err)
		}
	}
}
