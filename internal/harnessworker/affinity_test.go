package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type memoryAffinityStore struct {
	mu      sync.Mutex
	entries map[string]AffinityEntry
	getErr  error
	setErr  error
	gets    atomic.Int64
	sets    atomic.Int64
}

func newMemoryAffinityStore() *memoryAffinityStore {
	return &memoryAffinityStore{entries: make(map[string]AffinityEntry)}
}

func (s *memoryAffinityStore) Get(_ context.Context, sessionUUID string) (AffinityEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets.Add(1)
	if s.getErr != nil {
		return AffinityEntry{}, false, s.getErr
	}
	entry, ok := s.entries[sessionUUID]
	return entry, ok, nil
}

func (s *memoryAffinityStore) Set(_ context.Context, sessionUUID string, entry AffinityEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sets.Add(1)
	if s.setErr != nil {
		return s.setErr
	}
	s.entries[sessionUUID] = entry
	return nil
}

func (s *memoryAffinityStore) setWriteError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setErr = err
}

func TestAffinityWriteCacheThrottlesOnlyDirectAndRetriesFailures(t *testing.T) {
	store := newMemoryAffinityStore()
	now := time.Now().UTC()
	worker := New(nil, nil, slog.New(slog.DiscardHandler)).
		WithWorkerID("worker-a").
		WithIncarnation("inc-a").
		WithAffinityStore(store).
		WithClock(func() time.Time { return now })

	session := uuid.NewString()
	subThread := uuid.NewString()

	worker.recordSessionAffinity(session, subThread, false)
	time.Sleep(20 * time.Millisecond)
	if store.sets.Load() != 0 {
		t.Fatalf("subagent thread should not update session affinity, got %d writes", store.sets.Load())
	}

	store.setWriteError(errors.New("transient redis error"))
	worker.recordSessionAffinity(session, session, true)
	waitForAffinitySets(t, store, 1)

	store.setWriteError(nil)
	worker.recordSessionAffinity(session, session, true)
	waitForAffinitySets(t, store, 2)

	for step := 1; step <= 10; step++ {
		now = now.Add(time.Second)
		worker.recordSessionAffinity(session, session, true)
	}
	time.Sleep(20 * time.Millisecond)
	if store.sets.Load() != 2 {
		t.Fatalf("direct refreshes within 5m should be throttled, got %d writes", store.sets.Load())
	}

	worker.recordSessionAffinity(session, session, false)
	waitForAffinitySets(t, store, 3)

	now = now.Add(5 * time.Minute)
	worker.recordSessionAffinity(session, session, true)
	waitForAffinitySets(t, store, 4)
}

func waitForAffinitySets(t *testing.T, store *memoryAffinityStore, want int64) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for store.sets.Load() < want {
		select {
		case <-deadline:
			t.Fatalf("affinity set count = %d, want %d", store.sets.Load(), want)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestDirectDispatchAcceptedBypassesGlobalQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	worker := New(nil, queue, slog.New(slog.DiscardHandler)).
		WithWorkerID("worker-1").
		WithIncarnation("inc-1").
		WithAffinityStore(store)

	received := make(chan deliveryEnvelope, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.consume(ctx, time.Second, func(_ context.Context, _ int, msg jetstream.Msg, payload []byte) {
			if msg != nil {
				t.Error("expected direct delivery with nil JetStream msg")
				return
			}
			env, err := decodeDelivery(payload)
			if err != nil {
				t.Error(err)
				return
			}
			received <- env
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ref := testDeliveryRef()
	if err := store.Set(ctx, ref.SessionUUID, AffinityEntry{
		WorkerID:    "worker-1",
		Incarnation: "inc-1",
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	waitForDirectSubscriber(t, ctx, queue, "worker-1", "inc-1")

	sender := queue.InputSender(db.Session{
		UUID:             ref.SessionUUID,
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
	}).(natsInputSender)
	directAccepted, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.UserMessage{Text: "hello direct"},
	}, ref.UUID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !directAccepted {
		t.Fatal("expected direct dispatch to be accepted")
	}

	select {
	case env := <-received:
		if env.Turn.UUID != ref.UUID || env.Input == nil || env.Input.Text != "hello direct" {
			t.Fatalf("unexpected direct envelope: %+v", env)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for direct delivery")
	}

	observer, err := queue.js.Consumer(ctx, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := observer.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumPending != 0 || info.NumAckPending != 0 {
		t.Fatalf("global queue should remain empty on direct accept: pending=%d ackPending=%d", info.NumPending, info.NumAckPending)
	}
}

func TestDirectDispatchBusyFallsBackToGlobalQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	worker := New(nil, queue, slog.New(slog.DiscardHandler)).
		WithMaxConcurrentDeliveries(1).
		WithWorkerID("worker-busy").
		WithIncarnation("inc-busy")

	started := make(chan struct{}, 1)
	globalReceived := make(chan deliveryEnvelope, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.consume(ctx, time.Second, func(c context.Context, _ int, msg jetstream.Msg, _ []byte) {
			if msg == nil {
				started <- struct{}{}
				<-release
				return
			}
			env, err := decodeDelivery(msg.Data())
			if err != nil {
				t.Error(err)
				return
			}
			if err := msg.DoubleAck(c); err != nil {
				t.Error(err)
			}
			globalReceived <- env
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ref := testDeliveryRef()
	_ = store.Set(ctx, ref.SessionUUID, AffinityEntry{WorkerID: "worker-busy", Incarnation: "inc-busy"})
	waitForDirectSubscriber(t, ctx, queue, "worker-busy", "inc-busy")

	sender := queue.InputSender(db.Session{
		UUID:             ref.SessionUUID,
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
	}).(natsInputSender)

	accepted1, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.UserMessage{Text: "occupy slot"},
	}, ref.UUID, true)
	if err != nil || !accepted1 {
		t.Fatalf("first direct dispatch failed: accepted=%t err=%v", accepted1, err)
	}
	<-started

	secondTurn := uuid.NewString()
	accepted2, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.UserMessage{Text: "overflow to global"},
	}, secondTurn, true)
	if err != nil {
		t.Fatal(err)
	}
	if accepted2 {
		t.Fatal("saturated worker should return busy and fall back to global queue")
	}

	close(release)
	select {
	case got := <-globalReceived:
		if got.Turn.UUID != secondTurn {
			t.Fatalf("global queue fallback turn = %s, want %s", got.Turn.UUID, secondTurn)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for global fallback delivery")
	}
}

func TestDirectDispatchOfflineOrFailOpenFallsBackToGlobalQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	ref := testDeliveryRef()
	_ = store.Set(ctx, ref.SessionUUID, AffinityEntry{WorkerID: "dead-worker", Incarnation: "dead-inc"})

	sender := queue.InputSender(db.Session{
		UUID:             ref.SessionUUID,
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
	}).(natsInputSender)

	accepted, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.UserMessage{Text: "offline fallback"},
	}, ref.UUID, true)
	if err != nil || accepted {
		t.Fatalf("offline worker should fall back to global queue: accepted=%t err=%v", accepted, err)
	}
	got, _ := takeTestDeliveryFrom(t, queue.turns, ref.UUID)
	if got.Turn.UUID != ref.UUID {
		t.Fatalf("got turn = %s, want %s", got.Turn.UUID, ref.UUID)
	}

	store.getErr = errors.New("redis unavailable")
	failOpenTurn := uuid.NewString()
	accepted, err = sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.UserMessage{Text: "redis fail open"},
	}, failOpenTurn, true)
	if err != nil || accepted {
		t.Fatalf("affinity store error should fail open to global queue: accepted=%t err=%v", accepted, err)
	}
	got, _ = takeTestDeliveryFrom(t, queue.turns, failOpenTurn)
	if got.Turn.UUID != failOpenTurn {
		t.Fatalf("got fail-open turn = %s, want %s", got.Turn.UUID, failOpenTurn)
	}
}

func TestDirectResumeEnforcesTurnsQuota(t *testing.T) {
	t.Run("four", func(t *testing.T) { checkDirectResumeQuota(t, 4, 3, false) })
	t.Run("mixed", func(t *testing.T) { checkDirectResumeQuota(t, 4, 3, true) })
	t.Run("five", func(t *testing.T) { checkDirectResumeQuota(t, 5, 4, false) })
	t.Run("mixed64", func(t *testing.T) { checkDirectResumeQuota(t, 64, 51, true) })
}

func checkDirectResumeQuota(t *testing.T, limit, resumeLimit int, globalFirst bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	worker := New(nil, queue, slog.New(slog.DiscardHandler)).
		WithMaxConcurrentDeliveries(limit).
		WithWorkerID("worker-quota").
		WithIncarnation("inc-quota")

	startedResumes := make(chan struct{}, limit)
	startedTurn := make(chan struct{}, limit)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.consume(ctx, time.Second, func(_ context.Context, _ int, msg jetstream.Msg, payload []byte) {
			if msg != nil {
				payload = msg.Data()
			}
			env, err := decodeDelivery(payload)
			if err != nil {
				t.Error(err)
				return
			}
			if env.resumeKind() != "" {
				startedResumes <- struct{}{}
				<-release
				return
			}
			startedTurn <- struct{}{}
			<-release
		})
	}()
	t.Cleanup(func() {
		close(release)
		cancel()
		<-done
	})

	ref := testDeliveryRef()
	_ = store.Set(ctx, ref.SessionUUID, AffinityEntry{WorkerID: "worker-quota", Incarnation: "inc-quota"})
	waitForDirectSubscriber(t, ctx, queue, "worker-quota", "inc-quota")

	sender := queue.InputSender(db.Session{
		UUID:             ref.SessionUUID,
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
	}).(natsInputSender)

	for i := range resumeLimit {
		direct := i != 0 || !globalFirst
		accepted, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(ref.SessionUUID),
			Content: cloudharness.ToolResultReady{},
		}, uuid.NewString(), direct)
		if err != nil || accepted != direct {
			t.Fatalf("direct=%t accepted=%t err=%v", direct, accepted, err)
		}
		select {
		case <-startedResumes:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	overflowResume, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(ref.SessionUUID),
		Content: cloudharness.ToolResultReady{},
	}, uuid.NewString(), true)
	if err != nil {
		t.Fatal(err)
	}
	if overflowResume {
		t.Fatal("excess concurrent direct resume should be rejected to preserve 20% turns quota")
	}

	for i := range limit - resumeLimit {
		direct := i%2 == 0
		turnAccepted, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(ref.SessionUUID),
			Content: cloudharness.UserMessage{Text: "reserved turn slot"},
		}, uuid.NewString(), direct)
		if err != nil || turnAccepted != direct {
			t.Fatalf("turn %d direct=%t accepted=%t err=%v", i, direct, turnAccepted, err)
		}
		select {
		case <-startedTurn:
		case <-startedResumes:
			t.Fatal("overflow resume used a reserved turn slot")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if len(worker.deliverySlots) != limit || len(worker.resumesSlots) != resumeLimit {
		t.Fatalf("active=%d resumes=%d", len(worker.deliverySlots), len(worker.resumesSlots))
	}
}

func TestResumesQuotaPreservesTurnsCapacity(t *testing.T) {
	for _, tc := range []struct {
		limit      int
		wantResume int
	}{
		{2, 1},
		{3, 2},
		{4, 3},
		{5, 4},
		{6, 4},
		{32, 25},
		{64, 51},
		{128, 102},
	} {
		slots := newResumesQuotaSlots(tc.limit)
		if slots == nil || cap(slots) != tc.wantResume {
			t.Fatalf("resumes quota for %d = %d, want %d", tc.limit, cap(slots), tc.wantResume)
		}
	}
	if small := newResumesQuotaSlots(1); small != nil {
		t.Fatalf("single-slot worker should not apply separate resumes quota")
	}
}

func TestNextWorkPropagatesRecoveryInputUUID(t *testing.T) {
	initial := db.HarnessTurnDelivery{InputUUID: "input-a", TaskUUID: "task-a", Kind: db.HarnessModelTask}
	continued := nextWork(initial, db.HarnessTask{
		UUID:      "task-b",
		Kind:      db.HarnessTurnContinueTask,
		InputUUID: "input-b",
	})
	if continued.TaskUUID != "task-b" || continued.Kind != db.HarnessTurnContinueTask || continued.InputUUID != "input-b" {
		t.Fatalf("nextWork did not propagate recovery InputUUID: %+v", continued)
	}
	kept := nextWork(continued, db.HarnessTask{UUID: "task-c", Kind: db.HarnessCompactionContinueTask})
	if kept.InputUUID != "input-b" {
		t.Fatalf("nextWork cleared InputUUID when next task had empty InputUUID: %+v", kept)
	}
}

func waitForDirectSubscriber(t *testing.T, ctx context.Context, queue *Queue, _, _ string) {
	t.Helper()
	observer, err := queue.js.Consumer(ctx, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		info, err := observer.Info(ctx)
		if err == nil && info.NumWaiting >= 1 {
			return
		}
		select {
		case <-deadline:
			t.Fatal("worker did not finish subscribing direct dispatch and global pull")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
