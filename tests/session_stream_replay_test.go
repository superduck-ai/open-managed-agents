//go:build integration || e2e || e2b_integration

package tests

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"uuid"
)

func TestSessionStreamReplay(t *testing.T) {
	app := newPayloadIntegrationApp(t, newFakeStore("stream-replay"))
	code, epoch := newPayloadIntegrationSession(t, app)
	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"system.message","id":"replay_cursor","uuid":"replay_cursor","content":[]}`))
	history := listSessionEvents(t, app, code.SessionExternalID, "", defaultTestKey)
	var cursor struct {
		ID string `json:"id"`
	}
	if len(history.Data) == 0 {
		t.Fatal("missing initial history")
	}
	if err := json.Unmarshal(history.Data[len(history.Data)-1], &cursor); err != nil {
		t.Fatal(err)
	}
	stored, err := app.db.GetSessionEvent(t.Context(), code.WorkspaceUUID, code.SessionExternalID, cursor.ID)
	if err != nil {
		t.Fatal(err)
	}
	open := func(sessionID, cursorID string) *http.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, app.baseURL+"/v1/sessions/"+sessionID+"/events/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", defaultTestKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
		req.Header.Set("Last-Event-ID", cursorID)
		response, err := app.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}
	t.Run("invalid cursor", func(t *testing.T) {
		response := open(code.SessionExternalID, "missing")
		if response.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d", response.StatusCode)
		}
	})
	t.Run("another session cursor", func(t *testing.T) {
		agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"other"}`)
		env := createEnvironment(t, app, `{"name":"other"}`)
		other := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		response := open(other.ID, cursor.ID)
		if response.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d", response.StatusCode)
		}
	})
	pending := stored
	pending.UUID = uuid.NewV4().String()
	pending.ExternalID = "queued_replay_input"
	pending.EventType = "user.message"
	pending.CreatedAt = stored.ProcessedAt.Add(time.Microsecond)
	pending.ProcessedAt = time.Time{}
	pending.Payload = json.RawMessage(`{"id":"queued_replay_input","type":"user.message","processed_at":null,"content":[]}`)
	if _, err := app.db.AppendSessionEventsIfAbsent(t.Context(), code.WorkspaceUUID, code.SessionExternalID, []db.SessionEvent{pending}); err != nil {
		t.Fatal(err)
	}
	var records []db.SessionEvent
	for i := range 1002 {
		id := fmt.Sprintf("replay_%04d", i)
		record := stored
		record.UUID = uuid.NewV4().String()
		record.ExternalID = id
		record.ProcessedAt = stored.ProcessedAt.Add(time.Duration(i+1) * time.Millisecond)
		record.Payload = json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"system.message","content":[]}`, id))
		records = append(records, record)
	}
	if _, err := app.db.AppendSessionEventsIfAbsent(t.Context(), code.WorkspaceUUID, code.SessionExternalID, records); err != nil {
		t.Fatal(err)
	}
	response := open(code.SessionExternalID, cursor.ID)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", response.StatusCode, readAll(t, response.Body))
	}
	scanner := bufio.NewScanner(response.Body)
	count := 0
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		if event.ID != records[count].ExternalID {
			t.Fatalf("event %d = %q, want %q", count, event.ID, records[count].ExternalID)
		}
		count++
		if count == len(records) {
			return
		}
	}
	t.Fatalf("replay ended at %d: %v", count, scanner.Err())
}

func TestSessionStreamPreviewDisconnectReconnectLastEventID(t *testing.T) {
	app := newPayloadIntegrationApp(t, newFakeStore("stream-preview-reconnect"))
	code, epoch := newPayloadIntegrationSession(t, app)
	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"system.message","id":"preview_anchor","uuid":"preview_anchor","content":[]}`))
	history := listSessionEvents(t, app, code.SessionExternalID, "", defaultTestKey)
	if len(history.Data) == 0 {
		t.Fatal("missing anchor history")
	}
	var anchor struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(history.Data[len(history.Data)-1], &anchor); err != nil {
		t.Fatal(err)
	}

	streamCtx, cancelStream := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelStream()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, app.baseURL+"/v1/sessions/"+code.SessionExternalID+"/events/stream?event_deltas[]=agent.message", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", defaultTestKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	req.Header.Set("Last-Event-ID", anchor.ID)
	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial stream status = %d: %s", resp.StatusCode, readAll(t, resp.Body))
	}

	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"session.status_running","id":"run_before_preview","uuid":"run_before_preview"}`))
	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"system.message","id":"live_persisted_before_preview","uuid":"live_persisted_before_preview","content":[]}`))
	postCodeSessionWorkerEvents(t, app, code.ExternalID, `{"worker_epoch":`+epoch+`,"events":[`+
		`{"ephemeral":true,"payload":{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_reconnect"}},"session_id":"`+code.ExternalID+`","uuid":"u1"}},`+
		`{"ephemeral":true,"payload":{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"session_id":"`+code.ExternalID+`","uuid":"u2"}},`+
		`{"ephemeral":true,"payload":{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hel"}},"session_id":"`+code.ExternalID+`","uuid":"u3"}},`+
		`{"ephemeral":true,"payload":{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}},"session_id":"`+code.ExternalID+`","uuid":"u4"}}`+
		`]}`)

	lastEventID := anchor.ID
	deltasSeen := 0
	var currentEvent string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id:") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "id:"))
			lastEventID = value
		}
		if strings.HasPrefix(line, "event: ") {
			currentEvent = strings.TrimPrefix(line, "event: ")
		}
		if line == "" && currentEvent != "" {
			if currentEvent == "event_start" || currentEvent == "event_delta" {
				if currentEvent == "event_delta" {
					deltasSeen++
				}
				if deltasSeen >= 2 {
					break
				}
			}
			currentEvent = ""
		}
	}
	_ = resp.Body.Close()
	if deltasSeen < 2 {
		t.Fatalf("expected at least 2 preview deltas before disconnect, got %d (err=%v)", deltasSeen, scanner.Err())
	}
	if lastEventID == "" || lastEventID == anchor.ID {
		t.Fatalf("lastEventID = %q, expected persisted live_persisted_before_preview ID", lastEventID)
	}

	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"assistant","uuid":"final_after_disconnect","message":{"id":"msg_reconnect","role":"assistant","content":[{"type":"text","text":"hello"}]}}`))
	postCodeSessionWorkerEvents(t, app, code.ExternalID, internalPayloadRequest(epoch, `{"type":"result","subtype":"success","uuid":"idle_after_disconnect"}`))

	reconnectCtx, cancelReconnect := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelReconnect()
	reconnectReq, err := http.NewRequestWithContext(reconnectCtx, http.MethodGet, app.baseURL+"/v1/sessions/"+code.SessionExternalID+"/events/stream?event_deltas[]=agent.message", nil)
	if err != nil {
		t.Fatal(err)
	}
	reconnectReq.Header.Set("X-Api-Key", defaultTestKey)
	reconnectReq.Header.Set("anthropic-version", "2023-06-01")
	reconnectReq.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	reconnectReq.Header.Set("Last-Event-ID", lastEventID)
	reconnectResp, err := app.client.Do(reconnectReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reconnectResp.Body.Close() }()
	if reconnectResp.StatusCode != http.StatusOK {
		t.Fatalf("reconnect after preview disconnect returned status %d, want 200: %s", reconnectResp.StatusCode, readAll(t, reconnectResp.Body))
	}

	sawMessage := false
	sawIdle := false
	reconnectScanner := bufio.NewScanner(reconnectResp.Body)
	for reconnectScanner.Scan() {
		line := reconnectScanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var evt struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt); err != nil {
			continue
		}
		if evt.Type == "agent.message" {
			sawMessage = true
		}
		if evt.Type == "session.status_idle" {
			sawIdle = true
			if sawMessage {
				return
			}
		}
	}
	t.Fatalf("reconnect stream did not deliver final events: sawMessage=%t sawIdle=%t err=%v", sawMessage, sawIdle, reconnectScanner.Err())
}
