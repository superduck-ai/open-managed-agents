package harnessworker

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func testToolExecution(pool string) db.HarnessToolExecution {
	sessionUUID := uuid.NewString()
	return db.HarnessToolExecution{
		Turn: db.HarnessTurnRef{
			UUID:             uuid.NewString(),
			OrganizationUUID: uuid.NewString(),
			WorkspaceUUID:    uuid.NewString(),
			SessionUUID:      sessionUUID,
			ThreadUUID:       sessionUUID,
		},
		CodeSessionUUID: uuid.NewString(),
		ToolUUID:        uuid.NewString(),
		CallID:          "toolu_exec_1",
		ToolName:        "Bash",
		Pool:            pool,
	}
}

func TestHarnessToolExecuteStreamPoolFilterAndDedup(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	sandboxExec := testToolExecution(sessioncontract.HarnessToolPoolSandbox)
	mcpExec := testToolExecution(sessioncontract.HarnessToolPoolMCP)

	for range 2 {
		if err := queue.PublishToolExecute(ctx, sandboxExec); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.PublishToolExecute(ctx, mcpExec); err != nil {
		t.Fatal(err)
	}

	stream, err := queue.js.Stream(ctx, ToolExecuteStreamName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 2 {
		t.Fatalf("expected 2 deduplicated execute messages (sandbox + mcp), got %d", info.State.Msgs)
	}

	message, err := fetchConsumer(ctx, queue.toolExecuteSandbox, time.Second)
	if err != nil || message == nil {
		t.Fatalf("fetch sandbox tool execute: present=%t err=%v", message != nil, err)
	}
	wantSubject := toolExecuteSubject(sandboxExec.Pool, sandboxExec.Turn.SessionUUID, sandboxExec.Turn.ThreadUUID)
	if message.Subject() != wantSubject {
		t.Fatalf("subject = %q, want %q", message.Subject(), wantSubject)
	}
	wantID := toolExecuteMessageID(sandboxExec.ToolUUID)
	if gotID := message.Headers().Get(jetstream.MsgIDHeader); gotID != wantID {
		t.Fatalf("message ID = %q, want %q", gotID, wantID)
	}
	decoded, err := decodeToolExecute(message.Data())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.execution().ToolUUID != sandboxExec.ToolUUID || decoded.Pool != sessioncontract.HarnessToolPoolSandbox {
		t.Fatalf("decoded execution = %+v, want %+v", decoded.execution(), sandboxExec)
	}
	if err := message.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if extra, err := fetchConsumer(ctx, queue.toolExecuteSandbox, 100*time.Millisecond); err != nil || extra != nil {
		t.Fatalf("sandbox consumer received non-sandbox pool message: present=%t err=%v", extra != nil, err)
	}
}

func TestHarnessToolExecutePurgeSessionAndThread(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	rootExec := testToolExecution(sessioncontract.HarnessToolPoolSandbox)
	childExec := testToolExecution(sessioncontract.HarnessToolPoolSandbox)
	childExec.Turn.SessionUUID = rootExec.Turn.SessionUUID
	childExec.Turn.ThreadUUID = uuid.NewString()
	otherSessionExec := testToolExecution(sessioncontract.HarnessToolPoolSandbox)

	for _, item := range []db.HarnessToolExecution{rootExec, childExec, otherSessionExec} {
		if err := queue.PublishToolExecute(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.PurgeThread(ctx, rootExec.Turn.SessionUUID, childExec.Turn.ThreadUUID); err != nil {
		t.Fatal(err)
	}
	if err := queue.PurgeSession(ctx, otherSessionExec.Turn.SessionUUID); err != nil {
		t.Fatal(err)
	}

	message, err := fetchConsumer(ctx, queue.toolExecuteSandbox, time.Second)
	if err != nil || message == nil {
		t.Fatalf("remaining root execute missing: present=%t err=%v", message != nil, err)
	}
	decoded, err := decodeToolExecute(message.Data())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.ToolUUID != rootExec.ToolUUID {
		t.Fatalf("remaining tool = %q, want %q", decoded.ToolUUID, rootExec.ToolUUID)
	}
	if err := message.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if extra, err := fetchConsumer(ctx, queue.toolExecuteSandbox, 100*time.Millisecond); err != nil || extra != nil {
		t.Fatalf("purged execute message remained: present=%t err=%v", extra != nil, err)
	}
}

func TestHarnessToolExecuteConsumerAckRetryAndTerm(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := harnessTestQueue(t)
	exec := testToolExecution(sessioncontract.HarnessToolPoolSandbox)

	if _, err := queue.js.Publish(ctx, toolExecuteSubject(exec.Pool, exec.Turn.SessionUUID, exec.Turn.ThreadUUID), []byte(`{"bad":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := queue.PublishToolExecute(ctx, exec); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	done := make(chan struct{})
	go queue.ConsumeSandboxToolExecutions(ctx, slog.New(slog.DiscardHandler), func(_ context.Context, got db.HarnessToolExecution) codesessions.HarnessToolEventDecision {
		if got.ToolUUID != exec.ToolUUID {
			return codesessions.HarnessToolEventDecision{}
		}
		if attempts.Add(1) == 1 {
			return codesessions.HarnessToolEventDecision{Retry: true, Delay: 50 * time.Millisecond}
		}
		close(done)
		return codesessions.HarnessToolEventDecision{}
	})

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("sandbox tool execute consumer did not retry and ack (attempts=%d)", attempts.Load())
	}
	cancel()

	stream, err := queue.js.Stream(t.Context(), ToolExecuteStreamName)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		info, err := stream.Info(t.Context())
		if err == nil && info.State.Msgs == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	info, err := stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 0 {
		t.Fatalf("expected empty execute stream after term + double ack, got msgs=%d", info.State.Msgs)
	}
}

func TestHarnessToolBatchReadySignal(t *testing.T) {
	queue := harnessTestQueue(t)
	sessionUUID := uuid.NewString()
	threadUUID := uuid.NewString()
	messageID := "transition:" + threadUUID + ":1:0"

	received := make(chan struct{}, 1)
	sub, err := queue.conn.Subscribe(ToolBatchReadySubject(sessionUUID, threadUUID, messageID), func(*nats.Msg) {
		received <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := queue.conn.Flush(); err != nil {
		t.Fatal(err)
	}

	if err := queue.PublishToolBatchReady(sessionUUID, threadUUID, messageID); err != nil {
		t.Fatal(err)
	}
	if err := queue.conn.Flush(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("batch ready notification was not delivered")
	}
}
