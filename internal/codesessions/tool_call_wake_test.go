package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func startTestToolCallWakeNATS(t *testing.T) string {
	t.Helper()
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	return server.ClientURL()
}

func newTestToolCallWakePair(t *testing.T) (*Handler, *nats.Conn) {
	t.Helper()
	clientURL := startTestToolCallWakeNATS(t)
	listener, err := nats.Connect(clientURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	publisher, err := nats.Connect(clientURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(publisher.Close)
	return &Handler{toolCallNotifications: listener, logger: slog.New(slog.DiscardHandler)}, publisher
}

func TestToolCallNotificationFailureLogsStructuredIdentity(t *testing.T) {
	connection, err := nats.Connect(startTestToolCallWakeNATS(t))
	if err != nil {
		t.Fatal(err)
	}
	connection.Close()
	var output bytes.Buffer
	handler := &Handler{toolCallNotifications: connection, logger: slog.New(slog.NewJSONHandler(&output, nil))}
	handler.notifyToolCall(db.SandboxToolCall{UUID: "call-uuid", CodeSessionUUID: "code-uuid", State: "succeeded"})
	var record struct {
		Level    string `json:"level"`
		Message  string `json:"msg"`
		CallUUID string `json:"call_uuid"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.Level != "WARN" || record.Message != "tool call notification failed" || record.CallUUID != "call-uuid" || record.Error != nats.ErrConnectionClosed.Error() {
		t.Fatalf("unexpected record: %+v", record)
	}
}

func TestToolCallWakeReceivesPublishImmediatelyAfterSubscribe(t *testing.T) {
	handler, publisher := newTestToolCallWakePair(t)
	for range 50 {
		next, closeWait := handler.toolCallWake(t.Context(), []string{"oma.cs.wake.calls"}, 2*time.Second)
		if err := publisher.Publish("oma.cs.wake.calls", nil); err != nil {
			t.Fatal(err)
		}
		if err := publisher.Flush(); err != nil {
			t.Fatal(err)
		}
		woke := next()
		closeWait()
		if !woke {
			t.Fatal("wake published right after subscribing was lost")
		}
	}
}

func TestToolCallNotificationsTargetOnlyInterestedWaiters(t *testing.T) {
	connection, err := nats.Connect(startTestToolCallWakeNATS(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connection.Close)
	messages := make(chan string, 8)
	subscription, err := connection.Subscribe("oma.>", func(message *nats.Msg) { messages <- message.Subject })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	if err := connection.Flush(); err != nil {
		t.Fatal(err)
	}
	handler := &Handler{toolCallNotifications: connection, logger: slog.New(slog.DiscardHandler)}
	for _, state := range []string{"dispatched", "running", "cancel_requested", "finalizing", "pending", "succeeded"} {
		handler.notifyToolCall(db.SandboxToolCall{UUID: "call", CodeSessionUUID: "code", State: state})
	}
	if err := connection.Flush(); err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for len(subjects) < 2 {
		select {
		case subject := <-messages:
			subjects = append(subjects, subject)
		case <-time.After(time.Second):
			t.Fatalf("subjects=%v", subjects)
		}
	}
	select {
	case subject := <-messages:
		t.Fatalf("unexpected notification %s", subject)
	case <-time.After(100 * time.Millisecond):
	}
	if subjects[0] != "oma.cs.code.calls" || subjects[1] != "oma.tc.call.done" {
		t.Fatalf("subjects=%v", subjects)
	}
}

func TestToolCallWakeAbortsImmediatelyOnSandboxPause(t *testing.T) {
	handler, publisher := newTestToolCallWakePair(t)
	next, closeWait, subscribed := handler.toolCallWakeWithOptions(t.Context(), toolCallWakeOptions{
		wakeSubjects:  []string{"oma.cs.wake.calls"},
		abortSubjects: []string{"oma.sbx.sbx-1.paused"},
		wait:          5 * time.Second,
	})
	defer closeWait()
	if !subscribed {
		t.Fatal("subscribed = false, want true")
	}
	if err := publisher.Publish("oma.sbx.sbx-1.paused", nil); err != nil {
		t.Fatal(err)
	}
	if err := publisher.Flush(); err != nil {
		t.Fatal(err)
	}
	woke, aborted := next()
	if woke || !aborted {
		t.Fatalf("next() = (woke=%t, aborted=%t), want (false, true)", woke, aborted)
	}
}

func TestToolCallWakeFlushesSubscriptionBeforeOnSubscribed(t *testing.T) {
	handler, publisher := newTestToolCallWakePair(t)
	for range 50 {
		sawSubscribed := false
		next, closeWait, subscribed := handler.toolCallWakeWithOptions(t.Context(), toolCallWakeOptions{
			wakeSubjects: []string{"oma.cs.flush.calls"},
			wait:         2 * time.Second,
			onSubscribed: func(ok bool) {
				sawSubscribed = ok
				if err := publisher.Publish("oma.cs.flush.calls", nil); err != nil {
					t.Errorf("publish wake: %v", err)
					return
				}
				if err := publisher.Flush(); err != nil {
					t.Errorf("flush wake: %v", err)
				}
			},
		})
		woke, aborted := next()
		closeWait()
		if !subscribed || !sawSubscribed || !woke || aborted {
			t.Fatalf("subscribed=%t sawSubscribed=%t next=(woke=%t, aborted=%t), want all ready", subscribed, sawSubscribed, woke, aborted)
		}
	}
}

func TestToolCallClaimsFallBackToBoundedRechecksOnDisconnectedListener(t *testing.T) {
	disconnected, err := nats.Connect(startTestToolCallWakeNATS(t))
	if err != nil {
		t.Fatal(err)
	}
	disconnected.Close()

	firstCheckDone := make(chan struct{})
	var callAvailable atomic.Bool
	var claimCalls atomic.Int32
	var touchCalls atomic.Int32

	handler := &Handler{
		toolCallNotifications: disconnected,
		toolCallFallbackPoll:  15 * time.Millisecond,
		logger:                slog.New(slog.DiscardHandler),
		errorAdapter:          httpapi.NewErrorAdapter(slog.New(slog.DiscardHandler)),
		service:               &Service{},
		authenticateSandboxClaimFunc: func(context.Context, string) (SessionCredentialClaims, db.SandboxClaimAuthResult, error) {
			return SessionCredentialClaims{
				OrganizationUUID: "org-1",
				WorkspaceUUID:    "ws-1",
				SessionID:        "cse_1",
				SandboxUUID:      "sbx-1",
			}, db.SandboxClaimAuthResult{
				CodeSessionUUID: "cs-uuid-1",
				SandboxState:    "creating",
			}, nil
		},
		touchSandboxToolCallReadyFunc: func(context.Context, db.SandboxToolCallScope) error {
			touchCalls.Add(1)
			return nil
		},
		claimSandboxToolCallsFunc: func(context.Context, db.SandboxToolCallScope, int) ([]db.SandboxToolCall, error) {
			attempt := claimCalls.Add(1)
			if attempt == 1 {
				close(firstCheckDone)
				return nil, db.ErrToolCallSandboxPreparing
			}
			if !callAvailable.Load() {
				return nil, db.ErrToolCallSandboxPreparing
			}
			return []db.SandboxToolCall{{
				UUID:       "call-uuid-1",
				ExternalID: "call_1",
				Attempt:    1,
				ToolName:   "bash",
				Input:      []byte(`{"command":"echo ok"}`),
				State:      "dispatched",
				DeadlineAt: time.Now().UTC().Add(time.Minute),
			}}, nil
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/code/sandbox/tool-calls/claims?block_ms=25000&max=1", nil)
	req.Header.Set("X-Api-Key", "sandbox-token")
	recorder := httptest.NewRecorder()

	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		handler.handleToolCallClaims(recorder, req)
	}()

	select {
	case <-firstCheckDone:
	case <-time.After(time.Second):
		t.Fatal("disconnected listener did not execute initial claim check")
	}
	time.Sleep(25 * time.Millisecond)
	callAvailable.Store(true)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("claim handler stalled instead of falling back to bounded DB rechecks")
	}

	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("claim fallback took %s, want bounded recheck", elapsed)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", recorder.Code, recorder.Body.String())
	}
	if touchCalls.Load() != 1 {
		t.Fatalf("synchronous ready touch calls = %d, want 1", touchCalls.Load())
	}
	if claimCalls.Load() < 2 {
		t.Fatalf("claim calls = %d, want >= 2", claimCalls.Load())
	}
	var payload struct {
		Calls []toolCallResponse `json:"calls"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode claims response: %v", err)
	}
	if len(payload.Calls) != 1 || payload.Calls[0].CallID != "call_1" {
		t.Fatalf("claims = %+v, want call_1", payload.Calls)
	}
}
