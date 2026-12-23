package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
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
	handler := &Handler{service: new(Service).WithToolCallNotifications(connection), logger: slog.New(slog.NewJSONHandler(&output, nil))}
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
	handler := &Handler{service: new(Service).WithToolCallNotifications(listener)}
	session := db.CodeSession{UUID: "code", SessionUUID: "session"}
	for _, subject := range []string{"oma.harness.control.v1.session.all", "oma.harness.control.v1.session.child"} {
		next, closeWait := handler.toolCallWake(t.Context(), claimSubjects(session, true), time.Second)
		if err := publisher.Publish(subject, nil); err != nil {
			t.Fatal(err)
		}
		if next() == nil {
			t.Fatalf("missed %s", subject)
		}
		closeWait()
	}
	next, closeWait := handler.toolCallWake(t.Context(), claimSubjects(session, true), time.Second)
	defer closeWait()
	service := new(Service).WithToolCallNotifications(publisher)
	watches := []db.SandboxCallAttempt{{UUID: "parent", Attempt: 1}, {UUID: "child", Attempt: 2}}
	var targets []db.SandboxCancellation
	for _, watch := range watches {
		targets = append(targets, db.SandboxCancellation{CodeSessionUUID: session.UUID, SandboxUUID: "box", SandboxCallStop: db.SandboxCallStop{SandboxCallAttempt: watch, Reason: "user"}})
	}
	service.PublishSandboxCancellations(t.Context(), append(targets, targets[0]))
	msg := next()
	if msg == nil || msg.Subject != "oma.cs.code.cancels" {
		t.Fatalf("missing cancellation notice")
	}
	got := matchingCancellations(msg.Data, "box", watches)
	if len(got) != 2 || got[0] != targets[0].SandboxCallStop || got[1] != targets[1].SandboxCallStop {
		t.Fatalf("unexpected stops %+v", got)
	}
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
		if woke == nil {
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
	handler := &Handler{service: new(Service).WithToolCallNotifications(connection), logger: slog.New(slog.DiscardHandler)}
	for _, state := range []string{"dispatched", "running", "cancel_requested", "finalizing", "pending", "succeeded"} {
		handler.notifyToolCall(db.SandboxToolCall{UUID: "call", CodeSessionUUID: "code", State: state})
	}
	if err := connection.Flush(); err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for len(subjects) < 3 {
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
	if subjects[0] != "oma.cs.code.calls" || subjects[1] != "oma.cs.code.calls" || subjects[2] != "oma.tc.call.done" {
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

func TestToolCallClaimCancellations(t *testing.T) {
	const id = "6b20b480-3dbf-43b3-ae92-879aae72f9a0"
	for _, bad := range []string{"invalid:1", id, id + ":0", id + ":-1", id + ":2147483648"} {
		if _, err := toolCallWatches(url.Values{"supports_cancellations": {"true"}, "watch": {bad}}); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	query := url.Values{"watch": {id + ":2"}}
	if watches, err := toolCallWatches(query); err != nil || len(watches) != 0 {
		t.Fatal("legacy claims opted in")
	}
	_, client := newTestRedisClient(t)
	cache := NewRedisSandboxToolHeartbeatCache(client)
	h := &Handler{sandboxToolHeartbeats: cache}
	scope := db.SandboxToolCallScope{OrganizationUUID: "org", WorkspaceUUID: "ws", SandboxUUID: "sandbox"}
	legacy, err := json.Marshal(h.claimResponse(t.Context(), scope, db.SandboxClaimBatch{}))
	if err != nil || string(legacy) != `{"calls":[]}` {
		t.Fatalf("legacy %s %v", legacy, err)
	}
	query.Set("supports_cancellations", "true")
	watches, err := toolCallWatches(query)
	if err != nil || len(watches) != 1 || watches[0].UUID != id || watches[0].Attempt != 2 {
		t.Fatalf("watches %v %v", watches, err)
	}
	cache.Put(t.Context(), db.SandboxToolCall{UUID: id, Attempt: 2, State: "running", OrganizationUUID: "org", WorkspaceUUID: "ws", SandboxUUID: &scope.SandboxUUID, DeadlineAt: time.Now().Add(time.Minute)})
	if _, ok := cache.Get(t.Context(), scope, id, 2); !ok {
		t.Fatal("missing cached heartbeat")
	}
	reply := h.claimResponse(t.Context(), scope, db.SandboxClaimBatch{Stops: []db.SandboxCallStop{{SandboxCallAttempt: watches[0], Reason: "user"}}})
	if len(reply.Cancellations) != 1 || reply.Cancellations[0] != (toolCallCancellation{CallUUID: id, Attempt: 2, Reason: "user"}) {
		t.Fatalf("reply %+v", reply)
	}
	if _, ok := cache.Get(t.Context(), scope, id, 2); ok {
		t.Fatal("cached running state survived cancellation")
	}
}

func TestMatchingCancellations(t *testing.T) {
	watches := []db.SandboxCallAttempt{{UUID: "call", Attempt: 2}}
	for _, data := range []string{
		"{",
		`{"version":2,"sandbox_uuid":"box","cancellations":[{"call_uuid":"call","attempt":2,"reason":"user"}]}`,
		`{"version":1,"sandbox_uuid":"other","cancellations":[{"call_uuid":"call","attempt":2,"reason":"user"}]}`,
		`{"version":1,"sandbox_uuid":"box","cancellations":[{"call_uuid":"call","attempt":1,"reason":"user"}]}`,
		`{"version":1,"sandbox_uuid":"box","cancellations":[{"call_uuid":"call","attempt":2,"reason":"invalid"}]}`,
	} {
		if got := matchingCancellations([]byte(data), "box", watches); len(got) != 0 {
			t.Fatalf("unexpected stops %+v", got)
		}
	}
}
