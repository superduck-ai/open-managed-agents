package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
)

func TestWorkerPreviewConverterHandlesConcurrentBatches(t *testing.T) {
	const batchCount = 32
	converter := newWorkerPreviewConverter()
	errs := make(chan error, batchCount)
	var workers sync.WaitGroup
	workers.Add(batchCount)
	for index := range batchCount {
		go func() {
			defer workers.Done()
			batch := previewTestBatch()
			batch.CodeSessionID = fmt.Sprintf("cse-%d", index)
			events := convertPreviewTestPayloads(converter, batch, []json.RawMessage{
				json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"raw-start"}`),
				json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-start"}`),
			})
			if len(events) != 1 {
				errs <- fmt.Errorf("batch %d produced %d preview events, want 1", index, len(events))
			}
		}()
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestWorkerPreviewConverterMessageStopClearsAllBlocks(t *testing.T) {
	converter := newWorkerPreviewConverter()
	batch := previewTestBatch()
	events := convertPreviewTestPayloads(converter, batch, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"raw-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_stop"},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"message-stop"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"orphan"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-delta"}`),
	})

	if len(events) != 2 {
		t.Fatalf("preview event count = %d, want two block starts: %#v", len(events), events)
	}
	if testPreviewStateCount(converter) != 0 {
		t.Fatalf("state after message stop = %d, want zero", testPreviewStateCount(converter))
	}
}

func TestWorkerPreviewConverterExpiresBlockLazilyWithoutDroppingActiveMessage(t *testing.T) {
	converter := newWorkerPreviewConverter()
	now := time.Now().UTC()
	scope := previewScope{codeSessionID: "cse_test", workerEpoch: 1, rawSessionID: "raw-session"}
	addTestPreviewState(converter, scope, &previewState{
		messageID: "msg_test",
		updatedAt: now,
		blocks: map[int]previewBlock{
			0: {eventID: "expired", eventType: "agent.message", updatedAt: now.Add(-previewCacheTTL - time.Second)},
			1: {eventID: "active", eventType: "agent.message", updatedAt: now},
		},
	})

	state, exists := converter.shardFor(scope.sessionExternalID).activePreviewState(scope, now)
	if !exists {
		t.Fatal("active message state expired with an expired sibling block")
	}
	if _, exists := state.blocks[0]; exists {
		t.Fatal("expired block was not removed on access")
	}
	if _, exists := state.blocks[1]; !exists || len(state.blocks) != 1 {
		t.Fatalf("active block state = exists:%t total:%d, want true and 1", exists, len(state.blocks))
	}
}

func TestWorkerPreviewConverterExpiresDedupEntryLazily(t *testing.T) {
	converter := newWorkerPreviewConverter()
	batch := previewTestBatch()
	payload := workerStreamPayload{UUID: "event-test"}
	now := time.Now().UTC()
	shard := converter.shardFor(batch.SessionExternalID)

	if shard.isDuplicate(batch, payload, now) {
		t.Fatal("first event was treated as duplicate")
	}
	if !shard.isDuplicate(batch, payload, now.Add(previewCacheTTL)) {
		t.Fatal("event at dedup expiry boundary was not treated as duplicate")
	}
	if shard.isDuplicate(batch, payload, now.Add(previewCacheTTL+time.Nanosecond)) {
		t.Fatal("expired dedup entry was treated as duplicate")
	}
}

func TestWorkerPreviewConverterResetSessionKeepsOtherSessions(t *testing.T) {
	converter := newWorkerPreviewConverter()
	firstScope := previewScope{sessionExternalID: "session-first", codeSessionID: "cse-first", workerEpoch: 1}
	secondScope := previewScope{sessionExternalID: "session-second", codeSessionID: "cse-second", workerEpoch: 1}
	addTestPreviewState(converter, firstScope, &previewState{})
	addTestPreviewState(converter, secondScope, &previewState{})
	firstSeen := seenStreamEventKey{sessionExternalID: "session-first", codeSessionID: "cse-first", workerEpoch: 1, eventUUID: "first"}
	secondSeen := seenStreamEventKey{sessionExternalID: "session-second", codeSessionID: "cse-second", workerEpoch: 1, eventUUID: "second"}
	addTestSeenEvent(converter, firstSeen, time.Now().UTC())
	addTestSeenEvent(converter, secondSeen, time.Now().UTC())

	converter.resetSession("session-first")

	if hasTestPreviewState(converter, firstScope) || hasTestSeenEvent(converter, firstSeen) {
		t.Fatal("reset session state was retained")
	}
	if !hasTestPreviewState(converter, secondScope) || !hasTestSeenEvent(converter, secondSeen) {
		t.Fatal("reset removed another session's preview state")
	}
}

func TestWorkerPreviewConverterEvictsOldestMessageAtCapacity(t *testing.T) {
	converter := newWorkerPreviewConverter()
	now := time.Now().UTC()
	oldestScope := previewScope{codeSessionID: "cse_test", workerEpoch: 1, rawSessionID: "oldest"}
	shard := converter.shardFor(oldestScope.sessionExternalID)
	perShardCap := max(1, (maxPreviewMessages+previewShardCount-1)/previewShardCount)
	shard.startPreviewMessage(oldestScope, "msg_oldest", now)
	for workerEpoch := int64(2); workerEpoch <= int64(perShardCap); workerEpoch++ {
		shard.startPreviewMessage(previewScope{codeSessionID: "cse_test", workerEpoch: workerEpoch}, "msg_test", now)
	}
	shard.startPreviewMessage(previewScope{codeSessionID: "cse_test", workerEpoch: int64(perShardCap) + 1}, "msg_newest", now)

	if hasTestPreviewState(converter, oldestScope) {
		t.Fatal("oldest message state was retained beyond LRU capacity")
	}
	if testPreviewStateCount(converter) != perShardCap {
		t.Fatalf("message state count = %d, want %d", testPreviewStateCount(converter), perShardCap)
	}
}

func TestWorkerPreviewConverterFiltersNonPreviewStreamVariantsBeforeDedup(t *testing.T) {
	converter := newWorkerPreviewConverter()
	first := previewTestBatch()
	firstEvents := convertPreviewTestPayloads(converter, first, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test","content":[]}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"message-start","ttft_ms":5821}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"The"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-delta"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signature"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"signature-delta"}`),
	})
	if len(firstEvents) != 1 {
		t.Fatalf("first preview event count = %d, want one thinking start: %#v", len(firstEvents), firstEvents)
	}

	second := previewTestBatch()
	secondEvents := convertPreviewTestPayloads(converter, second, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_stop","index":0},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-stop"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tool_test","name":"Bash","input":{}}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"tool-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"input-json-delta"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_stop","index":1},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"tool-stop"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"","citations":null}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"citations_delta","citation":{"type":"page_location","cited_text":"source"}}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"citation-delta"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Hi"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-delta"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"future_event","future_field":true},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"future-event"}`),
	})
	if len(secondEvents) != 2 {
		t.Fatalf("second preview event count = %d, want text start and delta: %#v", len(secondEvents), secondEvents)
	}
	wantTextID := managedagentsevents.StableAssistantEventID(second.CodeSessionID, "msg_test", 2, "agent.message")
	assertPreviewStart(t, secondEvents[0].Payload, "agent.message", wantTextID)
	assertPreviewDelta(t, secondEvents[1].Payload, wantTextID, "Hi")

	last := previewTestBatch()
	lastEvents := convertPreviewTestPayloads(converter, last, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"message-delta"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_stop"},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"message-stop"}`),
	})
	if len(lastEvents) != 0 {
		t.Fatalf("terminal preview events = %#v, want none", lastEvents)
	}
	if testPreviewStateCount(converter) != 0 {
		t.Fatalf("state count after message stop = %d, want zero", testPreviewStateCount(converter))
	}

	for _, eventUUID := range []string{
		"signature-delta",
		"tool-start",
		"input-json-delta",
		"citation-delta",
		"future-event",
		"message-delta",
	} {
		key := seenStreamEventKey{codeSessionID: first.CodeSessionID, workerEpoch: first.WorkerEpoch, eventUUID: eventUUID}
		if seen := hasTestSeenEvent(converter, key); seen {
			t.Errorf("non-preview stream event %q entered dedup state", eventUUID)
		}
	}
}

func TestWorkerPreviewConverterEmitsThinkingStatusOnly(t *testing.T) {
	converter := newWorkerPreviewConverter()
	batch := previewTestBatch()
	events := convertPreviewTestPayloads(converter, batch, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"raw-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"The"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-one"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" user"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"thinking-two"}`),
	})

	if len(events) != 1 {
		t.Fatalf("thinking previews = %d, want one status", len(events))
	}
	wantID := managedagentsevents.StableAssistantEventID(batch.CodeSessionID, "msg_test", 0, "agent.thinking")
	assertPreviewStart(t, events[0].Payload, "agent.thinking", wantID)

	if events[0].ExternalID != wantID {
		t.Fatalf("thinking preview frame id = %q, want %q", events[0].ExternalID, wantID)
	}
}

func TestWorkerPreviewConverterForwardsTextFragmentsAcrossBatches(t *testing.T) {
	converter := newWorkerPreviewConverter()
	first := previewTestBatch()
	firstEvents := convertPreviewTestPayloads(converter, first, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"raw-start"}`),
	})
	if len(firstEvents) != 0 {
		t.Fatalf("message_start events = %#v, want none", firstEvents)
	}
	second := previewTestBatch()
	payloads := []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-one"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" world"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-two"}`),
	}

	events := convertPreviewTestPayloads(converter, second, payloads)
	if len(events) != 3 {
		t.Fatalf("preview event count = %d, want 3: %#v", len(events), events)
	}
	wantID := managedagentsevents.StableAssistantEventID(second.CodeSessionID, "msg_test", 1, "agent.message")
	assertPreviewStart(t, events[0].Payload, "agent.message", wantID)
	assertPreviewDelta(t, events[1].Payload, wantID, "Hello")
	assertPreviewDelta(t, events[2].Payload, wantID, " world")
	for index, event := range events {
		if event.ExternalID != wantID {
			t.Fatalf("text preview frame %d id = %q, want %q", index, event.ExternalID, wantID)
		}
		if event.ProcessedAt.IsZero() {
			t.Fatalf("preview event %d processing time is zero", index)
		}
	}

	if duplicates := convertPreviewTestPayloads(converter, second, payloads); len(duplicates) != 0 {
		t.Fatalf("duplicate worker events produced previews: %#v", duplicates)
	}
}

func TestPreviewSessionEventDistinguishesPrimaryAndChildScopes(t *testing.T) {
	batch := previewTestBatch()
	processedAt := time.Date(2026, time.August, 20, 1, 2, 3, 0, time.UTC)
	primary := previewSessionEvent(batch, workerStreamPayload{}, processedAt, "primary-event", "event_start", json.RawMessage(`{}`))
	if !primary.PrimaryThread || primary.ThreadExternalID != nil {
		t.Fatalf("primary preview routing = %#v, want primary scope without physical thread id", primary)
	}

	parentToolUseID := "tool-parent"
	child := previewSessionEvent(batch, workerStreamPayload{ParentToolUseID: &parentToolUseID}, processedAt, "child-event", "event_start", json.RawMessage(`{}`))
	wantThreadID := managedagentsevents.ClaudeTaskThreadID(batch.CodeSessionID, parentToolUseID)
	if child.PrimaryThread || child.ThreadExternalID == nil || *child.ThreadExternalID != wantThreadID {
		t.Fatalf("child preview routing = %#v, want child thread %q", child, wantThreadID)
	}
}

func TestPreviewSSEHasNoPersistedEventEnvelope(t *testing.T) {
	processedAt := time.Date(2026, time.August, 20, 1, 2, 5, 0, time.UTC)
	event := previewSessionEvent(
		previewTestBatch(),
		workerStreamPayload{},
		processedAt,
		"preview-event",
		previewEventStart,
		json.RawMessage(`{"type":"event_start","event":{"id":"preview-event","type":"agent.message"}}`),
	)
	recorder := httptest.NewRecorder()

	writeSSE(recorder, event, "primary-thread")
	if !strings.HasPrefix(recorder.Body.String(), "id: preview-event\nevent: event_start\n") {
		t.Fatalf("preview SSE has the wrong frame ID: %s", recorder.Body.String())
	}

	data := strings.TrimSpace(strings.TrimPrefix(strings.Split(recorder.Body.String(), "\n")[2], "data: "))
	var payload struct {
		CreatedAt       string `json:"created_at"`
		ProcessedAt     string `json:"processed_at"`
		SessionThreadID string `json:"session_thread_id"`
	}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		t.Fatalf("decode preview SSE data: %v", err)
	}
	if payload.CreatedAt != "" || payload.ProcessedAt != "" || payload.SessionThreadID != "" {
		t.Fatalf("preview gained persisted event fields: %+v", payload)
	}
}

func TestPreviewSSEFrameIDsMatchFinalContentBlocks(t *testing.T) {
	batch := previewTestBatch()
	previews := convertPreviewTestPayloads(newWorkerPreviewConverter(), batch, []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","uuid":"message-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}},"session_id":"raw-session","uuid":"thinking-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_stop","index":0},"session_id":"raw-session","uuid":"thinking-stop"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text"}},"session_id":"raw-session","uuid":"message-start-block"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}},"session_id":"raw-session","uuid":"message-delta-one"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" world"}},"session_id":"raw-session","uuid":"message-delta-two"}`),
	})
	if len(previews) != 4 {
		t.Fatalf("preview count = %d, want 4", len(previews))
	}
	thinkingID := managedagentsevents.StableAssistantEventID(batch.CodeSessionID, "msg_test", 0, "agent.thinking")
	messageID := managedagentsevents.StableAssistantEventID(batch.CodeSessionID, "msg_test", 1, "agent.message")
	events := []sessionStreamEvent{
		previews[0],
		{ExternalID: thinkingID, EventType: "agent.thinking", Payload: json.RawMessage(`{"type":"agent.thinking"}`)},
		previews[1], previews[2], previews[3],
		{ExternalID: messageID, EventType: "agent.message", Payload: json.RawMessage(`{"type":"agent.message"}`)},
	}
	wantIDs := []string{thinkingID, thinkingID, messageID, messageID, messageID, messageID}
	recorder := httptest.NewRecorder()
	for _, event := range events {
		writeSSE(recorder, event, "primary-thread")
	}
	frames := strings.Split(strings.TrimSpace(recorder.Body.String()), "\n\n")
	if len(frames) != len(events) {
		t.Fatalf("SSE frame count = %d, want %d", len(frames), len(events))
	}
	for index, frame := range frames {
		if !strings.HasPrefix(frame, "id: "+wantIDs[index]+"\n") {
			t.Errorf("frame %d has wrong transport ID, want %s: %s", index, wantIDs[index], frame)
		}
	}
	if thinkingID == messageID {
		t.Fatal("thinking and message blocks must have distinct IDs")
	}
}

func TestPreviewSSEUsesTargetEventIDInFrameAndPayload(t *testing.T) {
	cases := []struct {
		name   string
		event  sessionStreamEvent
		wantID string
	}{
		{
			name: "thinking start",
			event: sessionStreamEvent{
				ExternalID: "sevt_thinking",
				EventType:  previewEventStart,
				Payload:    json.RawMessage(`{"type":"event_start","event":{"id":"sevt_thinking","type":"agent.thinking"}}`),
			},
			wantID: "sevt_thinking",
		},
		{
			name: "message start",
			event: sessionStreamEvent{
				ExternalID: "sevt_message",
				EventType:  previewEventStart,
				Payload:    json.RawMessage(`{"type":"event_start","event":{"id":"sevt_message","type":"agent.message"}}`),
			},
			wantID: "sevt_message",
		},
		{
			name: "message delta",
			event: sessionStreamEvent{
				ExternalID: "sevt_message",
				EventType:  previewEventDelta,
				Payload:    json.RawMessage(`{"type":"event_delta","event_id":"sevt_message","delta":{"index":0}}`),
			},
			wantID: "sevt_message",
		},
		{
			name: "legacy envelope ID differs from target",
			event: sessionStreamEvent{
				ExternalID: "sevt_envelope",
				EventType:  previewEventDelta,
				Payload:    json.RawMessage(`{"type":"event_delta","event_id":"sevt_message","delta":{"index":0}}`),
			},
			wantID: "sevt_message",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, threadID := range []string{"primary-thread", "child-thread"} {
				recorder := httptest.NewRecorder()
				writeSSE(recorder, tc.event, threadID)
				body := recorder.Body.String()
				prefix := "id: " + tc.wantID + "\nevent: " + tc.event.EventType + "\ndata: "
				if !strings.HasPrefix(body, prefix) || !strings.Contains(strings.TrimPrefix(body, prefix), tc.wantID) {
					t.Fatalf("preview SSE frame and payload must share the target ID: %s", body)
				}
			}
		})
	}
}

func TestPersistedSSEUsesEventID(t *testing.T) {
	event := sessionStreamEvent{
		ExternalID: "sevt_test",
		EventType:  "agent.message",
		Payload:    json.RawMessage(`{"type":"agent.message","id":"sevt_test"}`),
	}
	for _, threadID := range []string{"primary-thread", "child-thread"} {
		t.Run(threadID, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeSSE(recorder, event, threadID)
			body := recorder.Body.String()
			if !strings.HasPrefix(body, "id: sevt_test\nevent: agent.message\n") {
				t.Fatalf("persisted SSE does not use the event id: %s", body)
			}
			var payload struct {
				ID              string `json:"id"`
				SessionThreadID string `json:"session_thread_id"`
			}
			data := strings.TrimSpace(strings.TrimPrefix(strings.Split(body, "\n")[2], "data: "))
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				t.Fatalf("decode SSE data: %v", err)
			}
			if payload.ID != event.ExternalID || payload.SessionThreadID != threadID {
				t.Fatalf("SSE data and frame id differ: %+v", payload)
			}
		})
	}
}

func TestPersistedSSEDoesNotWriteInvalidEventID(t *testing.T) {
	event := sessionStreamEvent{
		ExternalID: "sevt_test\nretry: 0",
		EventType:  "agent.message",
		Payload:    json.RawMessage(`{"type":"agent.message"}`),
	}
	recorder := httptest.NewRecorder()

	writeSSE(recorder, event, "primary-thread")

	if body := recorder.Body.String(); strings.Contains(body, "id: ") || strings.Contains(body, "retry: 0\n") {
		t.Fatalf("invalid event id escaped into SSE fields: %s", body)
	}
}

func TestNewStreamSubscriberReceivesOnlyLaterEvents(t *testing.T) {
	hub := newStreamHub()
	event := sessionStreamEvent{
		ExternalID:        "sevt_before",
		WorkspaceUUID:     "workspace-test",
		SessionExternalID: "session-test",
		EventType:         "agent.message",
	}
	hub.broadcastEvent(event)
	subID, deliveries := hub.subscribe("workspace-test", "session-test")
	defer hub.unsubscribe(subID)
	select {
	case delivery := <-deliveries:
		t.Fatalf("new subscriber replayed an earlier event: %#v", delivery)
	default:
	}
	event.ExternalID = "sevt_after"
	hub.broadcastEvent(event)
	select {
	case delivery := <-deliveries:
		got, ok := delivery.(sessionEventDelivery)
		if !ok || got.event.ExternalID != "sevt_after" {
			t.Fatalf("new subscriber received %#v, want later event", delivery)
		}
	default:
		t.Fatal("new subscriber missed a later event")
	}
}

func TestSessionFanoutConvertsWorkerStreamOncePerInstance(t *testing.T) {
	bus := sessionfanout.NewLocal()
	publisher := newFanoutTestHandler(bus)
	receiver := newFanoutTestHandler(bus)
	_, firstCh := receiver.streams.subscribe("workspace-test", "session-test")
	_, secondCh := receiver.streams.subscribe("workspace-test", "session-test")
	_, childCh := receiver.streams.subscribe("workspace-test", "session-test")
	first := newStreamConnection("thread-test", true, map[string]struct{}{"agent.message": {}})
	second := newStreamConnection("thread-test", true, map[string]struct{}{"agent.message": {}})
	child := newStreamConnection("child-thread-test", false, map[string]struct{}{"agent.message": {}})
	primaryStreams := []struct {
		connection *streamConnection
		ch         <-chan streamDelivery
	}{
		{connection: first, ch: firstCh},
		{connection: second, ch: secondCh},
	}

	batch := previewTestBatch()
	payloads := []json.RawMessage{
		json.RawMessage(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_test"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"raw-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-start"}`),
		json.RawMessage(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}},"session_id":"raw-session","parent_tool_use_id":null,"uuid":"text-delta"}`),
	}
	for _, payload := range payloads {
		batch.Payload = payload
		if err := publisher.publishFanout(context.Background(), batch.SessionExternalID, sessionfanout.KindCodeSessionStream, batch); err != nil {
			t.Fatalf("publish fanout: %v", err)
		}
	}

	for index, stream := range primaryStreams {
		events := collectConnectionEvents(t, stream.connection, stream.ch, 2)
		if len(events) != 2 || events[0].EventType != previewEventStart || events[1].EventType != previewEventDelta {
			t.Fatalf("connection %d preview events = %#v, want start and delta", index, events)
		}
	}
	if events := collectConnectionEvents(t, child, childCh, 2); len(events) != 0 {
		t.Fatalf("primary preview leaked to child connection: %#v", events)
	}
	if seen := testSeenEventCount(receiver.previews); seen != 3 {
		t.Fatalf("instance preview dedup state = %d, want one three-event batch", seen)
	}
}

func addTestPreviewState(c *workerPreviewConverter, scope previewScope, state *previewState) {
	shard := c.shardFor(scope.sessionExternalID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	shard.states.Add(scope, state)
	scopes := shard.sessionScopes[scope.sessionExternalID]
	if scopes == nil {
		scopes = make(map[previewScope]struct{}, 1)
		shard.sessionScopes[scope.sessionExternalID] = scopes
	}
	scopes[scope] = struct{}{}
}

func hasTestPreviewState(c *workerPreviewConverter, scope previewScope) bool {
	shard := c.shardFor(scope.sessionExternalID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	return shard.states.Contains(scope)
}

func testPreviewStateCount(c *workerPreviewConverter) int {
	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		total += c.shards[i].states.Len()
		c.shards[i].mu.Unlock()
	}
	return total
}

func addTestSeenEvent(c *workerPreviewConverter, key seenStreamEventKey, at time.Time) {
	shard := c.shardFor(key.sessionExternalID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	shard.seen.Add(key, at)
	seenKeys := shard.sessionSeen[key.sessionExternalID]
	if seenKeys == nil {
		seenKeys = make(map[seenStreamEventKey]struct{}, 1)
		shard.sessionSeen[key.sessionExternalID] = seenKeys
	}
	seenKeys[key] = struct{}{}
}

func hasTestSeenEvent(c *workerPreviewConverter, key seenStreamEventKey) bool {
	shard := c.shardFor(key.sessionExternalID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	return shard.seen.Contains(key)
}

func testSeenEventCount(c *workerPreviewConverter) int {
	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		total += c.shards[i].seen.Len()
		c.shards[i].mu.Unlock()
	}
	return total
}

func TestStreamConnectionResetDropsOrphanDelta(t *testing.T) {
	connection := newStreamConnection("thread-test", true, map[string]struct{}{"agent.message": {}})
	block := previewBlock{eventID: "event-test", eventType: "agent.message"}
	start := sessionStreamEvent{
		ExternalID:    block.eventID,
		PrimaryThread: true,
		EventType:     previewEventStart,
		Payload:       eventStartPayload(block),
	}
	if _, accepted := connection.event(sessionEventDelivery{event: start}); !accepted {
		t.Fatal("preview start was not accepted")
	}
	connection.event(streamResetDelivery{})
	delta := sessionStreamEvent{
		ExternalID:    block.eventID,
		PrimaryThread: true,
		EventType:     previewEventDelta,
		Payload:       eventDeltaPayload(block.eventID, previewDeltaContent{Type: "text", Text: "orphan"}),
	}
	if _, accepted := connection.event(sessionEventDelivery{event: delta}); accepted {
		t.Fatal("orphan delta was accepted after reset")
	}
}

func TestStreamConnectionRequestEndRetiresOnlyItsPreviews(t *testing.T) {
	connection := newStreamConnection("thread-test", true, map[string]struct{}{"agent.message": {}})
	preview := func(eventType, id string) bool {
		block := previewBlock{eventID: id, eventType: "agent.message"}
		payload := eventStartPayload(block)
		if eventType == previewEventDelta {
			payload = eventDeltaPayload(id, previewDeltaContent{Type: "text", Text: "text"})
		}
		_, accepted := connection.event(sessionEventDelivery{event: sessionStreamEvent{ExternalID: id, PrimaryThread: true, EventType: eventType, Payload: payload}})
		return accepted
	}
	if !preview(previewEventStart, "running") {
		t.Fatal("overlapping preview start was not accepted")
	}
	end := sessionStreamEvent{ExternalID: "end", PrimaryThread: true, EventType: "span.model_request_end", Payload: json.RawMessage(`{"event_ids":["late"]}`)}
	if _, accepted := connection.event(sessionEventDelivery{event: end}); !accepted {
		t.Fatal("request end was not accepted")
	}
	if !preview(previewEventDelta, "running") {
		t.Fatal("end retired another request's preview")
	}
	if preview(previewEventStart, "late") || preview(previewEventDelta, "late") {
		t.Fatal("preview reopened after its request ended")
	}
}

func TestStreamConnectionAcceptsLegacyDeltaWithoutPreviewID(t *testing.T) {
	connection := newStreamConnection("thread-test", true, map[string]struct{}{"agent.message": {}})
	event := sessionStreamEvent{
		ExternalID:    "legacy-event-test",
		PrimaryThread: true,
		EventType:     previewEventDelta,
		Payload:       json.RawMessage(`{"type":"event_delta","delta":{"text":"legacy"}}`),
	}
	if _, accepted := connection.event(sessionEventDelivery{event: event}); !accepted {
		t.Fatal("legacy stream delta without preview ID was not accepted")
	}
	recorder := httptest.NewRecorder()
	writeSSE(recorder, sessionStreamEvent{ExternalID: "sevt_previous", EventType: "agent.thinking", Payload: json.RawMessage(`{"type":"agent.thinking","id":"sevt_previous"}`)}, "thread-test")
	writeSSE(recorder, event, "thread-test")
	if !strings.Contains(recorder.Body.String(), "\n\nid:\nevent: event_delta\n") {
		t.Fatalf("legacy delta must clear the previous SSE frame ID: %s", recorder.Body.String())
	}
}

func TestRequestedStreamDeltaTypesValidatesValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/events/stream?event_deltas%5B%5D=agent.message&event_deltas%5B%5D=other", nil)
	if _, err := requestedStreamDeltaTypes(req); err == nil {
		t.Fatal("requestedStreamDeltaTypes() error = nil, want invalid type error")
	}

	values := ""
	for i := 0; i < 101; i++ {
		values += "&event_deltas%5B%5D=agent.message"
	}
	req = httptest.NewRequest("GET", "/events/stream?"+values[1:], nil)
	if _, err := requestedStreamDeltaTypes(req); err == nil {
		t.Fatal("requestedStreamDeltaTypes() error = nil, want value limit error")
	}
}

func previewTestBatch() codeSessionStreamFanout {
	return codeSessionStreamFanout{
		WorkspaceUUID:     "workspace-test",
		SessionExternalID: "session-test",
		CodeSessionID:     "cse_test",
		WorkerEpoch:       1,
	}
}

func convertPreviewTestPayloads(converter *workerPreviewConverter, message codeSessionStreamFanout, payloads []json.RawMessage) []sessionStreamEvent {
	events := make([]sessionStreamEvent, 0, len(payloads))
	for _, payload := range payloads {
		message.Payload = payload
		if event, emit := converter.convert(message); emit {
			events = append(events, event)
		}
	}
	return events
}

func newFanoutTestHandler(bus sessionfanout.EventBus) *Handler {
	handler := &Handler{
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		streams:  newStreamHub(),
		eventBus: bus,
		previews: newWorkerPreviewConverter(),
	}
	bus.Register(handler.receiveFanout, handler.resetFanout)
	return handler
}

func collectConnectionEvents(t *testing.T, connection *streamConnection, ch <-chan streamDelivery, deliveryCount int) []sessionStreamEvent {
	t.Helper()
	events := make([]sessionStreamEvent, 0, deliveryCount)
	for range deliveryCount {
		if event, accepted := connection.event(awaitStreamDelivery(t, ch)); accepted {
			events = append(events, event)
		}
	}
	return events
}

func awaitStreamDelivery(t *testing.T, ch <-chan streamDelivery) streamDelivery {
	t.Helper()
	select {
	case delivery := <-ch:
		return delivery
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream delivery")
		return nil
	}
}

func assertPreviewStart(t *testing.T, raw json.RawMessage, eventType, eventID string) {
	t.Helper()
	var payload struct {
		Type  string `json:"type"`
		Event struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode event_start: %v", err)
	}
	if payload.Type != "event_start" || payload.Event.Type != eventType || payload.Event.ID != eventID {
		t.Fatalf("event_start = %#v, want type=%q id=%q", payload, eventType, eventID)
	}
}

func assertPreviewDelta(t *testing.T, raw json.RawMessage, eventID, text string) {
	t.Helper()
	var payload struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
		Delta   struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode event_delta: %v", err)
	}
	if payload.Type != "event_delta" || payload.EventID != eventID || payload.Delta.Type != "content_delta" || payload.Delta.Index != 0 || payload.Delta.Content.Type != "text" || payload.Delta.Content.Text != text {
		t.Fatalf("event_delta = %#v, want id=%q text=%q", payload, eventID, text)
	}
}
