package sessions

import (
	"bufio"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSEPreviewFramesPreservePersistedLastEventID(t *testing.T) {
	recorder := httptest.NewRecorder()
	frames := []sessionStreamEvent{
		{
			ExternalID: "sevt_persisted_user_1",
			EventType:  "user.message",
			Payload:    json.RawMessage(`{"id":"sevt_persisted_user_1","type":"user.message"}`),
		},
		{
			ExternalID: "sevt_unpersisted_msg_1",
			EventType:  previewEventStart,
			Payload:    json.RawMessage(`{"type":"event_start","event":{"id":"sevt_unpersisted_msg_1","type":"agent.message"}}`),
		},
		{
			ExternalID: "sevt_unpersisted_msg_1",
			EventType:  previewEventDelta,
			Payload:    json.RawMessage(`{"type":"event_delta","event_id":"sevt_unpersisted_msg_1","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"hel"}}}`),
		},
		{
			ExternalID: "sevt_unpersisted_msg_1",
			EventType:  previewEventDelta,
			Payload:    json.RawMessage(`{"type":"event_delta","event_id":"sevt_unpersisted_msg_1","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"lo"}}}`),
		},
	}
	for _, event := range frames {
		writeSSE(recorder, event, "sthr_primary")
	}

	lastEventID := ""
	previewCount := 0
	var currentEvent string
	scanner := bufio.NewScanner(strings.NewReader(recorder.Body.String()))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id:") {
			lastEventID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		}
		if strings.HasPrefix(line, "event: ") {
			currentEvent = strings.TrimPrefix(line, "event: ")
		}
		if line == "" && currentEvent != "" {
			if currentEvent == previewEventStart || currentEvent == previewEventDelta {
				previewCount++
				if lastEventID != "sevt_persisted_user_1" {
					t.Fatalf("after %s, EventSource lastEventId = %q, want persisted sevt_persisted_user_1", currentEvent, lastEventID)
				}
			}
			currentEvent = ""
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if previewCount != 3 {
		t.Fatalf("preview frame count = %d, want 3", previewCount)
	}
	if lastEventID != "sevt_persisted_user_1" {
		t.Fatalf("final lastEventId after preview stream = %q, want sevt_persisted_user_1", lastEventID)
	}
}
