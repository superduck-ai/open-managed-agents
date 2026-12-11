package harnessworker

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func testSandboxProvision() db.HarnessSandboxProvision {
	return db.HarnessSandboxProvision{
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		SessionUUID:      uuid.NewString(),
		CodeSessionUUID:  uuid.NewString(),
		Generation:       1,
		Attempt:          0,
	}
}

func waitForSandboxProvisionStreamEmpty(t *testing.T, queue *Queue) {
	t.Helper()
	stream, err := queue.js.Stream(t.Context(), SandboxProvisionStreamName)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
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
		t.Fatalf("expected empty sandbox provision stream, got msgs=%d", info.State.Msgs)
	}
}

func TestSandboxProvisionPublishValidationAndDedup(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)

	invalid := testSandboxProvision()
	invalid.Generation = 0
	if err := queue.PublishSandboxProvision(ctx, invalid); err == nil {
		t.Fatal("expected error for generation 0")
	}

	valid := testSandboxProvision()
	for range 2 {
		if err := queue.PublishSandboxProvision(ctx, valid); err != nil {
			t.Fatal(err)
		}
	}
	validNextAttempt := valid
	validNextAttempt.Attempt = 1
	if err := queue.PublishSandboxProvision(ctx, validNextAttempt); err != nil {
		t.Fatal(err)
	}

	stream, err := queue.js.Stream(ctx, SandboxProvisionStreamName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 2 {
		t.Fatalf("stream msgs = %d, want 2 (attempt 0 deduplicated + attempt 1)", info.State.Msgs)
	}

	msg, err := fetchConsumer(ctx, queue.sandboxProvision, time.Second)
	if err != nil || msg == nil {
		t.Fatalf("fetch sandbox provision: present=%t err=%v", msg != nil, err)
	}
	wantID := sandboxProvisionMessageID(valid.CodeSessionUUID, valid.Generation, valid.Attempt)
	if gotID := msg.Headers().Get(jetstream.MsgIDHeader); gotID != wantID {
		t.Fatalf("message ID = %q, want %q", gotID, wantID)
	}
	if err := queue.PurgeSession(ctx, valid.SessionUUID); err != nil {
		t.Fatal(err)
	}
	waitForSandboxProvisionStreamEmpty(t, queue)
}

func TestSandboxProvisionConsumerAckNowTermAndNak(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := harnessTestQueue(t)

	if _, err := queue.js.Publish(ctx, sandboxProvisionSubject(uuid.NewString(), uuid.NewString()), []byte(`{"bad":true}`)); err != nil {
		t.Fatal(err)
	}
	valid := testSandboxProvision()
	if err := queue.PublishSandboxProvision(ctx, valid); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	done := make(chan struct{})
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		queue.ConsumeSandboxProvisions(ctx, 2, slog.New(slog.DiscardHandler), func(_ context.Context, got db.HarnessSandboxProvision, ackNow func()) {
			if got.CodeSessionUUID != valid.CodeSessionUUID {
				ackNow()
				return
			}
			if attempts.Add(1) == 1 {
				return
			}
			ackNow()
			close(done)
		})
	}()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatalf("sandbox provision consumer did not retry and ack (attempts=%d)", attempts.Load())
	}
	waitForSandboxProvisionStreamEmpty(t, queue)
	cancel()
	<-loopDone
}
