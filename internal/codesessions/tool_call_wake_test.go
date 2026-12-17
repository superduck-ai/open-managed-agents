package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestToolCallNotificationFailureLogsStructuredIdentity(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	connection, err := nats.Connect(server.ClientURL())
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
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	listener, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	publisher, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(publisher.Close)
	handler := &Handler{toolCallNotifications: listener}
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
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	connection, err := nats.Connect(server.ClientURL())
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

func TestNotifyToolCallTriggersHarnessWakeOnlyForTerminalStates(t *testing.T) {
	service := &Service{harnessWake: make(chan struct{}, 1)}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}
	for _, state := range []string{"pending", "dispatched", "running", "cancel_requested", "finalizing"} {
		handler.notifyToolCall(db.SandboxToolCall{UUID: "call", CodeSessionUUID: "code", State: state})
		select {
		case <-service.harnessWake:
			t.Fatalf("non-terminal state %q triggered harness wake", state)
		default:
		}
	}
	for _, state := range []string{"succeeded", "failed", "cancelled", "expired", "lost"} {
		handler.notifyToolCall(db.SandboxToolCall{UUID: "call", CodeSessionUUID: "code", State: state})
		handler.notifyToolCall(db.SandboxToolCall{UUID: "call-2", CodeSessionUUID: "code", State: state})
		select {
		case <-service.harnessWake:
		default:
			t.Fatalf("terminal state %q did not trigger harness wake", state)
		}
	}
}

func TestRunHarnessTurnMaintenanceWakesImmediatelyOnToolCompletionAndTurnSettlement(t *testing.T) {
	service := &Service{harnessWake: make(chan struct{}, 1), harnessTurnWake: make(chan struct{}, 1)}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{}, 2)
	dispatchable := make(chan struct{}, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.runHarnessTurnMaintenance(ctx, time.Hour, func(context.Context) error {
			ready <- struct{}{}
			return nil
		}, func(context.Context) error {
			dispatchable <- struct{}{}
			return nil
		})
	}()
	handler.notifyToolCall(db.SandboxToolCall{UUID: "call", CodeSessionUUID: "code", State: "succeeded"})
	select {
	case <-ready:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("harness maintenance did not wake immediately after tool completion")
	}
	select {
	case <-dispatchable:
		t.Fatal("tool completion wake unexpectedly scanned dispatchable turns")
	default:
	}
	service.TriggerHarnessTurnDispatch()
	select {
	case <-dispatchable:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("harness maintenance did not wake immediately after turn settlement")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("harness maintenance did not exit after cancellation")
	}
}

func TestOutboxGateCoalescesConcurrentTriggers(t *testing.T) {
	var gate outboxGate
	entered := make(chan int32, 4)
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	var runs atomic.Int32

	run := func() {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		n := runs.Add(1)
		entered <- n
		if n == 1 {
			<-release
		}
		active.Add(-1)
	}

	gate.trigger(run)
	select {
	case n := <-entered:
		if n != 1 {
			t.Fatalf("first run = %d, want 1", n)
		}
	case <-time.After(time.Second):
		t.Fatal("first run did not start")
	}

	for range 10 {
		gate.trigger(run)
	}
	close(release)

	select {
	case n := <-entered:
		if n != 2 {
			t.Fatalf("coalesced rerun = %d, want 2", n)
		}
	case <-time.After(time.Second):
		t.Fatal("pending trigger did not rerun after active scan completed")
	}

	select {
	case n := <-entered:
		t.Fatalf("unexpected extra run %d", n)
	case <-time.After(50 * time.Millisecond):
	}

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent runs = %d, want 1", got)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("total runs = %d, want 2", got)
	}

	gate.trigger(run)
	select {
	case n := <-entered:
		if n != 3 {
			t.Fatalf("subsequent run = %d, want 3", n)
		}
	case <-time.After(time.Second):
		t.Fatal("gate did not accept trigger after returning to idle")
	}
}

func TestRunHarnessTurnMaintenanceSweeperNotBlockedBySlowPublication(t *testing.T) {
	service := &Service{
		harnessWake:     make(chan struct{}, 1),
		harnessTurnWake: make(chan struct{}, 1),
	}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dispatchStarted := make(chan struct{}, 1)
	releaseDispatch := make(chan struct{})
	var dispatchBlockOnce atomic.Bool
	dispatchBlockOnce.Store(true)

	readyCalled := make(chan struct{}, 16)
	swept := make(chan int32, 16)
	var sweepCount atomic.Int32
	done := make(chan struct{})

	go func() {
		defer close(done)
		handler.runHarnessTurnMaintenanceLoop(ctx, 15*time.Millisecond, func(context.Context) (int, error) {
			n := sweepCount.Add(1)
			swept <- n
			if n == 2 {
				return 1, nil
			}
			return 0, nil
		}, func(context.Context) error {
			select {
			case readyCalled <- struct{}{}:
			default:
			}
			return nil
		}, func(context.Context) error {
			if dispatchBlockOnce.CompareAndSwap(true, false) {
				select {
				case dispatchStarted <- struct{}{}:
				default:
				}
				<-releaseDispatch
			}
			return nil
		})
	}()

	service.TriggerHarnessTurnDispatch()
	select {
	case <-dispatchStarted:
	case <-time.After(time.Second):
		t.Fatal("publication did not start")
	}

	deadline := time.After(time.Second)
	for sweepCount.Load() < 3 {
		select {
		case <-swept:
		case <-deadline:
			t.Fatalf("sweeper blocked by slow publication: sweeps=%d", sweepCount.Load())
		}
	}

	close(releaseDispatch)
	select {
	case <-readyCalled:
	case <-time.After(time.Second):
		t.Fatal("publishReady was not called after recovery wake")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("harness maintenance did not exit after cancellation")
	}
}
