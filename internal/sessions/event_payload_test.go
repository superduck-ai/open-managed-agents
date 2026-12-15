package sessions

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestSessionEventResponsePreservesThreadIdentity(t *testing.T) {
	for _, test := range []struct {
		name     string
		payload  string
		owner    *string
		threadID string
		want     string
	}{
		{name: "missing owner", payload: `{"type":"agent.message"}`},
		{name: "primary history", payload: `{"type":"agent.message"}`, owner: new("sthr_primary"), want: "sthr_primary"},
		{name: "child history", payload: `{"type":"agent.message"}`, owner: new("sthr_child"), want: "sthr_child"},
		{name: "thread route", payload: `{"type":"agent.message"}`, owner: new("sthr_child"), threadID: "sthr_child", want: "sthr_child"},
		{name: "cross posted child", payload: `{"type":"agent.tool_use","session_thread_id":"sthr_child"}`, owner: new("sthr_primary"), want: "sthr_child"},
		{name: "legacy thread field", payload: `{"type":"agent.message","thread_id":"sthr_child"}`, owner: new("sthr_primary")},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := db.SessionEvent{Payload: json.RawMessage(test.payload), ThreadExternalID: test.owner, ProcessedAt: time.Now().UTC()}
			var payload struct {
				ThreadID string `json:"session_thread_id"`
			}
			if err := json.Unmarshal(sessionEventPayloadForResponse(event, test.threadID, false), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.ThreadID != test.want {
				t.Fatalf("thread = %q, want %q", payload.ThreadID, test.want)
			}
		})
	}
}

func TestEventResponseHidesStoredThinkingContent(t *testing.T) {
	processedAt := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	stored := json.RawMessage(`{"type":"agent.thinking","id":"sevt_old","content":[{"type":"thinking","thinking":"legacy private"}],"message":{"content":[]}}`)
	var thinking map[string]any
	if err := json.Unmarshal(eventPayloadForResponse(stored, processedAt, "", time.Time{}), &thinking); err != nil {
		t.Fatal(err)
	}
	if _, ok := thinking["content"]; ok || thinking["message"] != nil || thinking["id"] != "sevt_old" || thinking["processed_at"] == nil {
		t.Fatalf("thinking response = %v", thinking)
	}
	message := json.RawMessage(`{"type":"agent.message","id":"sevt_text","content":[{"type":"text","text":"kept"}],"processed_at":"2026-10-19T00:00:00Z"}`)
	if got := eventPayloadForResponse(message, processedAt, "", time.Time{}); string(got) != string(message) {
		t.Fatalf("agent.message response changed: %s", got)
	}
}

func TestThreadMessageResponseUsesStoredOwnerAndPreservesPeer(t *testing.T) {
	for _, eventType := range []string{"agent.thread_message_sent", "agent.thread_message_received"} {
		for _, owner := range []string{"primary", "child"} {
			payload := json.RawMessage(`{"id":"event","type":"` + eventType + `","session_thread_id":"wrong","to_session_thread_id":"peer","from_session_thread_id":"peer","original_event_id":"original","content":[{"type":"text","text":"literal"}]}`)
			source := db.SessionEvent{Payload: payload, ThreadExternalID: &owner}
			var got map[string]any
			if err := json.Unmarshal(sessionEventPayloadForResponse(source, "", false), &got); err != nil {
				t.Fatal(err)
			}
			if got["session_thread_id"] != owner || got["to_session_thread_id"] != "peer" || got["from_session_thread_id"] != "peer" || got["id"] != "event" || got["original_event_id"] != "original" {
				t.Fatalf("owner or peer changed incorrectly: %#v", got)
			}
			if string(source.Payload) != string(payload) {
				t.Fatal("stored event was mutated")
			}
		}
	}
}

func TestHarnessInputUsesSameReceivedTimeInHistoryAndStream(t *testing.T) {
	receivedAt := time.Date(2026, 11, 24, 9, 14, 45, 123456000, time.UTC)
	event := db.SessionEvent{
		ExternalID: "sevt_input", EventType: "user.message", CreatedAt: receivedAt, ProcessedAt: receivedAt.Add(8 * time.Second),
		Payload: json.RawMessage(`{"id":"sevt_input","type":"user.message","received_at":"client-value"}`),
	}
	history := sessionEventPayloadForResponse(event, "thread", true)
	wire, err := json.Marshal(sessionStreamEventFrom(event))
	if err != nil {
		t.Fatal(err)
	}
	var streamEvent sessionStreamEvent
	if err := json.Unmarshal(wire, &streamEvent); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	writeSSE(recorder, streamEvent, "thread", true)
	if !strings.Contains(recorder.Body.String(), "data: "+string(history)+"\n\n") {
		t.Fatalf("stream and history disagree: %s vs %s", recorder.Body.String(), history)
	}
	var payload struct {
		ReceivedAt  string `json:"received_at"`
		ProcessedAt string `json:"processed_at"`
	}
	if err := json.Unmarshal(history, &payload); err != nil || payload.ReceivedAt != formatEventTime(receivedAt) ||
		payload.ProcessedAt != formatEventTime(event.ProcessedAt) {
		t.Fatalf("wrong received or processed timestamp: %+v, %v", payload, err)
	}
}

func TestSessionUpdatedEventPreservesMicrosecondProcessedAt(t *testing.T) {
	event, err := (&Handler{}).sessionUpdatedEvent(db.Session{
		UUID: "session-uuid", ExternalID: "sesn_test", OrganizationUUID: "org-uuid", WorkspaceUUID: "ws-uuid",
	}, map[string]any{"title": "Generated Title"})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ProcessedAt string `json:"processed_at"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ProcessedAt != formatEventTime(event.ProcessedAt) {
		t.Fatalf("payload processed_at = %q, want %q", payload.ProcessedAt, formatEventTime(event.ProcessedAt))
	}
}

func TestStreamDeltaStripsInternalCodeSessionID(t *testing.T) {
	t.Parallel()

	handler := &Handler{}
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	session := db.Session{
		UUID:             "sess-uuid-1",
		ExternalID:       "sesn_public_1",
		OrganizationUUID: "org-uuid-1",
		WorkspaceUUID:    "ws-uuid-1",
	}

	t.Run("strips top-level and nested internal session_id", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{"type":"event_start","id":"sevt_start_1","session_id":"cse_internal_secret","owner_session_thread_id":"sthr_primary","event":{"type":"agent.message","id":"sevt_preview_1","session_id":"cse_internal_secret"}}`)
		event, err := handler.streamDeltaEventFromCodeSessionPayload(context.Background(), session, "cse_internal_secret", raw, now)
		if err != nil {
			t.Fatalf("streamDeltaEventFromCodeSessionPayload: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(event.Payload, &got); err != nil {
			t.Fatalf("unmarshal delta payload: %v", err)
		}
		if _, exists := got["session_id"]; exists {
			t.Fatalf("delta payload leaked top-level session_id: %s", string(event.Payload))
		}
		if nested, ok := got["event"].(map[string]any); !ok {
			t.Fatalf("delta payload missing nested event: %s", string(event.Payload))
		} else if _, exists := nested["session_id"]; exists {
			t.Fatalf("delta payload leaked nested event.session_id: %s", string(event.Payload))
		}
		if strings.Contains(string(event.Payload), "cse_") {
			t.Fatalf("delta payload leaked internal code session id: %s", string(event.Payload))
		}
	})

	t.Run("preserves non-internal session_id", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{"type":"event_delta","id":"sevt_delta_1","session_id":"sesn_public_1","owner_session_thread_id":"sthr_primary","delta":{"type":"content_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}}`)
		event, err := handler.streamDeltaEventFromCodeSessionPayload(context.Background(), session, "cse_internal_secret", raw, now)
		if err != nil {
			t.Fatalf("streamDeltaEventFromCodeSessionPayload: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(event.Payload, &got); err != nil {
			t.Fatalf("unmarshal delta payload: %v", err)
		}
		if got["session_id"] != "sesn_public_1" {
			t.Fatalf("delta payload session_id = %v, want sesn_public_1", got["session_id"])
		}
	})
}

func TestPersistedCodeSessionEventsStripInternalCodeSessionID(t *testing.T) {
	t.Parallel()

	handler := &Handler{}
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	session := db.Session{
		UUID:             "sess-uuid-1",
		ExternalID:       "sesn_public_1",
		OrganizationUUID: "org-uuid-1",
		WorkspaceUUID:    "ws-uuid-1",
	}

	t.Run("strips top-level and nested internal session_id", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{"type":"agent.message","id":"sevt_msg_1","session_id":"cse_internal_secret","event":{"session_id":"cse_internal_secret"},"content":[{"type":"text","text":"hello"}]}`)
		events, err := handler.sessionEventsFromCodeSessionPayload(context.Background(), session, "cse_internal_secret", raw, now)
		if err != nil {
			t.Fatalf("sessionEventsFromCodeSessionPayload: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("events len = %d, want 1", len(events))
		}
		var stored map[string]any
		if err := json.Unmarshal(events[0].Payload, &stored); err != nil {
			t.Fatalf("unmarshal stored payload: %v", err)
		}
		if _, exists := stored["session_id"]; exists {
			t.Fatalf("stored payload leaked session_id: %s", string(events[0].Payload))
		}
		if nested, ok := stored["event"].(map[string]any); ok {
			if _, exists := nested["session_id"]; exists {
				t.Fatalf("stored payload leaked nested event.session_id: %s", string(events[0].Payload))
			}
		}
		if strings.Contains(string(events[0].Payload), "cse_") {
			t.Fatalf("stored payload leaked internal code session id: %s", string(events[0].Payload))
		}
		responsePayload := sessionEventPayloadForResponse(events[0], "", false)
		if strings.Contains(string(responsePayload), "session_id") || strings.Contains(string(responsePayload), "cse_") {
			t.Fatalf("history response payload leaked internal code session id: %s", string(responsePayload))
		}
	})

	t.Run("preserves non-internal session_id", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{"type":"agent.message","id":"sevt_msg_2","session_id":"sesn_public_1","content":[{"type":"text","text":"hello"}]}`)
		events, err := handler.sessionEventsFromCodeSessionPayload(context.Background(), session, "cse_internal_secret", raw, now)
		if err != nil {
			t.Fatalf("sessionEventsFromCodeSessionPayload: %v", err)
		}
		var stored map[string]any
		if err := json.Unmarshal(events[0].Payload, &stored); err != nil {
			t.Fatalf("unmarshal stored payload: %v", err)
		}
		if stored["session_id"] != "sesn_public_1" {
			t.Fatalf("stored payload session_id = %v, want sesn_public_1", stored["session_id"])
		}
	})
}
