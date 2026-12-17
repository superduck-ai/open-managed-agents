package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

func TestDrainCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		work, stop := deliveryContext(parent, time.Second)
		defer stop()
		cancel()
		synctest.Wait()
		if work.Err() != nil {
			t.Fatal("admitted work immediately canceled")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(work.Err(), context.Canceled) || !errors.Is(context.Cause(work), codesessions.ErrHarnessDrainTimeout) {
			t.Fatalf("drain ended with %v", work.Err())
		}
	})
}
func TestDrainFinishesAdmittedDelivery(t *testing.T) {
	q := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	admission, stop := context.WithCancel(ctx)
	defer stop()
	w := New(nil, q, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(1).WithDrainTimeout(time.Second)
	sid := uuid.NewString()
	for range 2 {
		if _, err := q.js.Publish(ctx, turnSubject(sid, sid), []byte("work")); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.consume(admission, time.Second, func(work context.Context, _ int, msg jetstream.Msg, _ []byte) {
			stop()
			if err := msg.DoubleAck(work); err != nil {
				t.Error(err)
			}
		})
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("drain did not finish")
	}
	info, err := q.turns.Info(ctx)
	if err != nil || info.NumPending != 1 || info.NumAckPending != 0 {
		t.Fatalf("consumer state %+v, %v", info, err)
	}
}

type recoveryTestMessage struct {
	jetstream.Msg
	meta jetstream.MsgMetadata
	err  error
}

func (m recoveryTestMessage) Metadata() (*jetstream.MsgMetadata, error) { return &m.meta, nil }
func (m recoveryTestMessage) DoubleAck(context.Context) error           { return m.err }

func TestRecoveryTelemetry(t *testing.T) {
	reader := telemetrytest.MetricReader(t)
	now := time.Now()
	msg := recoveryTestMessage{meta: jetstream.MsgMetadata{Timestamp: now.Add(-30 * time.Second), NumDelivered: 3}}
	ctx := t.Context()
	msg.err = context.Canceled
	if err := observeDelivery(ctx, msg, true, func() time.Time { return now }).DoubleAck(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, ok := telemetrytest.Collect(t, reader)["oma.harness.redelivery.ack_age"]; ok {
		t.Fatal("failed ack recorded as recovery")
	}
	msg.err = nil
	if err := observeDelivery(ctx, msg, true, func() time.Time { return now }).DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	msg.meta.NumDelivered = 1
	if err := observeDelivery(ctx, msg, false, func() time.Time { return now }).DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	attrs := map[string]string{"oma.harness.queue": "resume", "oma.harness.attempt": "3+"}
	data := telemetrytest.Collect(t, reader)
	telemetrytest.AssertSingle(t, data, "oma.harness.redeliveries", 2, attrs)
	telemetrytest.AssertSingle(t, data, "oma.harness.redelivery.ack_age", 30, attrs)
}

func TestDrainPreservesEarlierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		work, stop := deliveryContext(parent, time.Minute)
		defer stop()
		cancel()
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(work.Err(), context.DeadlineExceeded) {
			t.Fatalf("deadline lost during drain: %v", work.Err())
		}
	})
}

func TestDrainDisabled(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	work, stop := deliveryContext(parent, 0)
	defer stop()
	cancel()
	if !errors.Is(work.Err(), context.Canceled) {
		t.Fatal("work not canceled immediately")
	}
}
