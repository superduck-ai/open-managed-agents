package harnessworker

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func testToolEvent() db.HarnessToolEvent {
	sessionUUID := uuid.NewString()
	return db.HarnessToolEvent{
		Kind:             db.HarnessToolEventKindTerminal,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		SessionUUID:      sessionUUID,
		ThreadUUID:       sessionUUID,
		CodeSessionUUID:  uuid.NewString(),
		CallUUID:         uuid.NewString(),
		ToolUUID:         uuid.NewString(),
		ToolName:         "bash",
		Attempt:          1,
		State:            "succeeded",
		ResultBytes:      128,
		ResultSHA256:     "abc123",
		OccurredAt:       time.Now().UTC().Truncate(time.Microsecond),
	}
}

func TestHarnessToolEventsStreamCapturesTerminalAndBypassesDelta(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	event := testToolEvent()

	deltaReceived := make(chan string, 1)
	deltaSubject := toolEventSubject(event.SessionUUID, event.ThreadUUID, event.CallUUID, "delta")
	sub, err := queue.conn.Subscribe(deltaSubject, func(msg *nats.Msg) {
		deltaReceived <- string(msg.Data)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := queue.conn.Flush(); err != nil {
		t.Fatal(err)
	}

	if err := queue.conn.Publish(deltaSubject, []byte(`{"chunk":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	if err := queue.conn.Flush(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-deltaReceived:
		if got != `{"chunk":"hello"}` {
			t.Fatalf("delta payload = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("core NATS delta subscriber did not receive message")
	}

	stream, err := queue.js.Stream(ctx, ToolEventsStreamName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 0 {
		t.Fatalf("delta message entered stream: msgs=%d", info.State.Msgs)
	}

	for range 2 {
		if err := queue.PublishToolEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	info, err = stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("expected deduplicated terminal event in stream, got msgs=%d", info.State.Msgs)
	}

	message, err := fetchConsumer(ctx, queue.toolEvents, time.Second)
	if err != nil || message == nil {
		t.Fatalf("fetch tool event: message=%t err=%v", message != nil, err)
	}
	wantSubject := toolEventSubject(event.SessionUUID, event.ThreadUUID, event.CallUUID, db.HarnessToolEventKindTerminal)
	if message.Subject() != wantSubject {
		t.Fatalf("subject = %q, want %q", message.Subject(), wantSubject)
	}
	wantID := toolEventMessageID(event.CallUUID, db.HarnessToolEventKindTerminal)
	if gotID := message.Headers().Get(jetstream.MsgIDHeader); gotID != wantID {
		t.Fatalf("message ID = %q, want %q", gotID, wantID)
	}
	decoded, err := decodeToolEvent(message.Data())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.event() != event {
		t.Fatalf("decoded = %+v, want %+v", decoded.event(), event)
	}
	if err := message.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if extra, err := fetchConsumer(ctx, queue.toolEvents, 100*time.Millisecond); err != nil || extra != nil {
		t.Fatalf("unexpected duplicate message: present=%t err=%v", extra != nil, err)
	}
}

func TestHarnessToolEventsPurgeSessionAndThread(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	rootEvent := testToolEvent()
	childEvent := testToolEvent()
	childEvent.SessionUUID = rootEvent.SessionUUID
	childEvent.ThreadUUID = uuid.NewString()
	otherSessionEvent := testToolEvent()

	for _, event := range []db.HarnessToolEvent{rootEvent, childEvent, otherSessionEvent} {
		if err := queue.PublishToolEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.PurgeThread(ctx, rootEvent.SessionUUID, childEvent.ThreadUUID); err != nil {
		t.Fatal(err)
	}
	if err := queue.PurgeSession(ctx, otherSessionEvent.SessionUUID); err != nil {
		t.Fatal(err)
	}

	message, err := fetchConsumer(ctx, queue.toolEvents, time.Second)
	if err != nil || message == nil {
		t.Fatalf("remaining root tool event missing: present=%t err=%v", message != nil, err)
	}
	decoded, err := decodeToolEvent(message.Data())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.CallUUID != rootEvent.CallUUID {
		t.Fatalf("remaining call = %q, want %q", decoded.CallUUID, rootEvent.CallUUID)
	}
	if err := message.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if extra, err := fetchConsumer(ctx, queue.toolEvents, 100*time.Millisecond); err != nil || extra != nil {
		t.Fatalf("purged tool event remained: present=%t err=%v", extra != nil, err)
	}
}

func TestHarnessToolEventsConsumeRetriesThenAcksAndDropsInvalid(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := harnessTestQueue(t)
	event := testToolEvent()

	badSubject := toolEventSubject(event.SessionUUID, event.ThreadUUID, uuid.NewString(), db.HarnessToolEventKindTerminal)
	if _, err := queue.js.Publish(ctx, badSubject, []byte(`{"version":99}`)); err != nil {
		t.Fatal(err)
	}
	if err := queue.PublishToolEvent(ctx, event); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	settled := make(chan db.HarnessToolEvent, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		queue.ConsumeToolEvents(ctx, slog.New(slog.DiscardHandler), func(_ context.Context, got db.HarnessToolEvent) codesessions.HarnessToolEventDecision {
			if attempts.Add(1) == 1 {
				return codesessions.HarnessToolEventDecision{Retry: true, Delay: 50 * time.Millisecond}
			}
			settled <- got
			return codesessions.HarnessToolEventDecision{}
		})
	}()

	select {
	case got := <-settled:
		if got.CallUUID != event.CallUUID || attempts.Load() < 2 {
			t.Fatalf("got=%+v attempts=%d", got, attempts.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("tool event did not redeliver and settle, attempts=%d", attempts.Load())
	}

	stream, err := queue.js.Stream(ctx, ToolEventsStreamName)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		info, err := stream.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.State.Msgs == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stream still has %d unacked messages", info.State.Msgs)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ConsumeToolEvents did not exit on context cancel")
	}
}

func TestHarnessToolEventValidation(t *testing.T) {
	valid := testToolEvent()
	payload, err := json.Marshal(toolEventEnvelope{
		Version: toolEventVersion, Kind: "delta", OrganizationUUID: valid.OrganizationUUID,
		WorkspaceUUID: valid.WorkspaceUUID, SessionUUID: valid.SessionUUID, ThreadUUID: valid.ThreadUUID,
		CodeSessionUUID: valid.CodeSessionUUID, CallUUID: valid.CallUUID, ToolUUID: valid.ToolUUID, State: "running",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeToolEvent(payload); err == nil {
		t.Fatal("delta kind was accepted by durable tool event decoder")
	}

	queue := harnessTestQueue(t)
	oversized := valid
	oversized.ResultSHA256 = strings.Repeat("a", maxToolEventMessageSize)
	if err := queue.PublishToolEvent(t.Context(), oversized); err == nil {
		t.Fatal("oversized tool event payload was accepted by stream")
	}
}
