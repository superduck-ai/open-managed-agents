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
		next, closeWait, subscribed := handler.toolCallWake(t.Context(), toolCallWakeOptions{
			subject: "oma.cs.wake.calls",
			wait:    2 * time.Second,
		})
		if err := publisher.Publish("oma.cs.wake.calls", nil); err != nil {
			t.Fatal(err)
		}
		if err := publisher.Flush(); err != nil {
			t.Fatal(err)
		}
		woke := next(0)
		closeWait()
		if !subscribed || !woke {
			t.Fatalf("subscribed=%t woke=%t, want true/true", subscribed, woke)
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

func TestToolCallWakeFlushesSubscriptionBeforeOnSubscribed(t *testing.T) {
	handler, publisher := newTestToolCallWakePair(t)
	for range 50 {
		sawSubscribed := false
		next, closeWait, subscribed := handler.toolCallWake(t.Context(), toolCallWakeOptions{
			subject: "oma.cs.flush.calls",
			wait:    2 * time.Second,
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
		woke := next(0)
		closeWait()
		if !subscribed || !sawSubscribed || !woke {
			t.Fatalf("subscribed=%t sawSubscribed=%t woke=%t, want all true", subscribed, sawSubscribed, woke)
		}
	}
}

func TestToolCallClaimsFallbackAndPreparingRecheck(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disconnectNATS bool
		notifyCalls    bool
		wantTouchCalls int32
		wantReadyEvent bool
	}{
		{name: "disconnected_listener_falls_back_to_bounded_rechecks", disconnectNATS: true, wantTouchCalls: 1},
		{name: "wakes_immediately_on_calls_notification", notifyCalls: true, wantReadyEvent: true},
		{name: "bounded_jittered_recheck_without_calls_notification", wantReadyEvent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, peer := newTestToolCallWakePair(t)
			readyCh := make(chan struct{}, 1)
			if tc.wantReadyEvent {
				sub, err := peer.Subscribe("oma.sbx.sbx-1.ready", func(*nats.Msg) { readyCh <- struct{}{} })
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sub.Unsubscribe() })
				if err := peer.Flush(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.disconnectNATS {
				handler.toolCallNotifications.Close()
			}
			firstCheckDone := make(chan struct{})
			var readyToClaim atomic.Bool
			var claimCalls, touchCalls atomic.Int32
			handler.toolCallFallbackPoll = 15 * time.Millisecond
			handler.errorAdapter = httpapi.NewErrorAdapter(slog.New(slog.DiscardHandler))
			handler.service = &Service{}
			handler.authSandboxClaim = func(context.Context, string) (SessionCredentialClaims, db.SandboxClaimAuthResult, error) {
				return SessionCredentialClaims{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionID: "cse_1", SandboxUUID: "sbx-1"},
					db.SandboxClaimAuthResult{CodeSessionUUID: "cs-1", SandboxState: "creating"}, nil
			}
			handler.touchToolCallReady = func(context.Context, db.SandboxToolCallScope) error {
				touchCalls.Add(1)
				return nil
			}
			handler.claimToolCalls = func(context.Context, db.SandboxToolCallScope, int) ([]db.SandboxToolCall, error) {
				if claimCalls.Add(1) == 1 {
					close(firstCheckDone)
					return nil, db.ErrToolCallSandboxPreparing
				}
				if !readyToClaim.Load() {
					return nil, db.ErrToolCallSandboxPreparing
				}
				return []db.SandboxToolCall{{
					UUID: "call-uuid-1", ExternalID: "call_1", Attempt: 1, ToolName: "bash",
					Input: []byte(`{"command":"echo ok"}`), State: "dispatched", DeadlineAt: time.Now().UTC().Add(time.Minute),
				}}, nil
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

			if tc.wantReadyEvent {
				select {
				case <-readyCh:
				case <-time.After(time.Second):
					t.Fatal("creating claim did not publish sandbox ready event")
				}
			}
			select {
			case <-firstCheckDone:
			case <-time.After(time.Second):
				t.Fatal("initial claim check did not run")
			}
			readyToClaim.Store(true)
			if tc.notifyCalls {
				if err := peer.Publish("oma.cs.cs-1.calls", nil); err != nil {
					t.Fatal(err)
				}
				if err := peer.Flush(); err != nil {
					t.Fatal(err)
				}
			}

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("claim handler stalled on 25s long-poll window")
			}
			if elapsed := time.Since(started); elapsed >= 2*time.Second {
				t.Fatalf("claim took %s, want fast wakeup", elapsed)
			}
			if recorder.Code != http.StatusOK || !bytes.Contains(recorder.Body.Bytes(), []byte(`"call_1"`)) {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if touchCalls.Load() != tc.wantTouchCalls || claimCalls.Load() < 2 {
				t.Fatalf("touchCalls=%d (want %d) claimCalls=%d (want >=2)", touchCalls.Load(), tc.wantTouchCalls, claimCalls.Load())
			}
		})
	}
}
