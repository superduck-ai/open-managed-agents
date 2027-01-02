package sessions

import (
	"bytes"
	"encoding/json"
	"time"
)

var (
	previewStartBytes = []byte(`"event_start"`)
	previewDeltaBytes = []byte(`"event_delta"`)
)

func messageStreamPreview(batch codeSessionStreamFanout) (sessionStreamEvent, bool) {
	if !bytes.Contains(batch.Payload, previewStartBytes) && !bytes.Contains(batch.Payload, previewDeltaBytes) {
		return sessionStreamEvent{}, false
	}
	var payload struct {
		Type     string `json:"type"`
		EventID  string `json:"event_id"`
		ThreadID string `json:"session_thread_id"`
		Event    struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"event"`
		Delta struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Content struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"delta"`
	}
	if json.Unmarshal(batch.Payload, &payload) != nil {
		return sessionStreamEvent{}, false
	}
	id := payload.EventID
	previewType := ""
	switch payload.Type {
	case previewEventStart:
		if payload.Event.Type != "agent.message" && payload.Event.Type != "agent.thinking" {
			return sessionStreamEvent{}, false
		}
		id = payload.Event.ID
		previewType = payload.Event.Type
	case previewEventDelta:
		if payload.Delta.Type != "content_delta" || payload.Delta.Index != 0 || payload.Delta.Content.Type != "text" {
			return sessionStreamEvent{}, false
		}
	default:
		return sessionStreamEvent{}, false
	}
	if id == "" || batch.WorkspaceUUID == "" || batch.SessionExternalID == "" || batch.WorkerEpoch <= 0 {
		return sessionStreamEvent{}, false
	}
	event := sessionStreamEvent{
		ExternalID:        id,
		WorkspaceUUID:     batch.WorkspaceUUID,
		SessionExternalID: batch.SessionExternalID,
		PrimaryThread:     payload.ThreadID == "",
		EventType:         payload.Type,
		Payload:           batch.Payload,
		ProcessedAt:       time.Now().UTC(),
		previewParsed:     true,
		previewType:       previewType,
		previewID:         id,
	}
	if payload.ThreadID != "" {
		event.ThreadExternalID = &payload.ThreadID
	}
	return event, true
}
