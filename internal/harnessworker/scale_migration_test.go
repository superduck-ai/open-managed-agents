package harnessworker

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestJetStreamConsumerMaxAckPendingSupportsOverThousandInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	for _, entry := range []struct {
		name     string
		consumer jetstream.Consumer
	}{
		{TurnsConsumerName, queue.turns},
		{ResumesConsumerName, queue.resumes},
		{ContinuationsConsumerName, queue.continuations},
	} {
		info, err := entry.consumer.Info(ctx)
		if err != nil {
			t.Fatalf("%s info: %v", entry.name, err)
		}
		if info.Config.MaxWaiting != globalConsumerMaxWaiting {
			t.Fatalf("%s MaxWaiting = %d, want %d", entry.name, info.Config.MaxWaiting, globalConsumerMaxWaiting)
		}
		if info.Config.MaxAckPending != globalConsumerMaxAckPending {
			t.Fatalf("%s MaxAckPending = %d, want %d", entry.name, info.Config.MaxAckPending, globalConsumerMaxAckPending)
		}
	}

	const totalMessages = 1150
	const workerCount = 20
	const perWorkerCap = 64

	session := db.Session{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}
	sender := queue.InputSender(session)
	for i := range totalMessages {
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.UserMessage{Text: fmt.Sprintf("msg-%d", i)},
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}

	gate := make(chan struct{})
	var inFlight atomic.Int64
	var peakInFlight atomic.Int64
	var acked atomic.Int64
	allHeld := make(chan struct{})
	var allHeldOnce sync.Once
	allDone := make(chan struct{})
	var allDoneOnce sync.Once

	serveCtx, stopWorkers := context.WithCancel(ctx)
	var workersWG sync.WaitGroup
	defer func() {
		stopWorkers()
		workersWG.Wait()
	}()

	for i := range workerCount {
		conn, err := nats.Connect(queue.conn.ConnectedUrl())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		wq, err := Bind(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		w := New(nil, wq, nil).
			WithWorkerID(fmt.Sprintf("scale-cap-%d", i)).
			WithIncarnation(uuid.NewString()).
			WithMaxConcurrentDeliveries(perWorkerCap)
		workersWG.Go(func() {
			w.consume(serveCtx, time.Second, func(workCtx context.Context, _ int, msg jetstream.Msg, _ []byte) {
				cur := inFlight.Add(1)
				for {
					prev := peakInFlight.Load()
					if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur == totalMessages {
					allHeldOnce.Do(func() { close(allHeld) })
				}
				<-gate
				inFlight.Add(-1)
				if msg != nil {
					_ = msg.DoubleAck(workCtx)
				}
				if acked.Add(1) == totalMessages {
					allDoneOnce.Do(func() { close(allDone) })
				}
			})
		})
	}

	select {
	case <-allHeld:
	case <-ctx.Done():
		close(gate)
		t.Fatalf("timed out waiting for %d simultaneous in-flight deliveries, peak=%d", totalMessages, peakInFlight.Load())
	}
	if peak := peakInFlight.Load(); peak < totalMessages {
		close(gate)
		t.Fatalf("peak in-flight = %d, want %d", peak, totalMessages)
	}
	close(gate)

	select {
	case <-allDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for acks: acked=%d", acked.Load())
	}

	info, err := queue.turns.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumPending != 0 || info.NumAckPending != 0 {
		t.Fatalf("turns consumer not drained: pending=%d ack_pending=%d", info.NumPending, info.NumAckPending)
	}
}

func TestLargeScale256WorkerPullFanOutAndScaleChurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	url := queue.conn.ConnectedUrl()

	type workerHandle struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	var handledBy sync.Map
	var handledTurns atomic.Int64
	var handledConts atomic.Int64

	spawnWorker := func(idx int) workerHandle {
		conn, err := nats.Connect(url, nats.Name(fmt.Sprintf("fanout-%d", idx)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		wq, err := Bind(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		workerID := fmt.Sprintf("w-%d", idx)
		w := New(nil, wq, nil).
			WithWorkerID(workerID).
			WithIncarnation(uuid.NewString()).
			WithMaxConcurrentDeliveries(8)
		wCtx, wCancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.consume(wCtx, time.Second, func(workCtx context.Context, _ int, msg jetstream.Msg, _ []byte) {
				if msg != nil {
					env, err := decodeDelivery(msg.Data())
					if err == nil {
						if env.Kind == userInputKind {
							handledTurns.Add(1)
						} else {
							handledConts.Add(1)
						}
					}
					_ = msg.DoubleAck(workCtx)
				}
				handledBy.Store(workerID, true)
			})
		}()
		return workerHandle{cancel: wCancel, done: done}
	}

	const initialWorkers = 64
	const peakWorkers = 256
	const remainingWorkers = 32

	handles := make([]workerHandle, peakWorkers)
	for i := range initialWorkers {
		handles[i] = spawnWorker(i)
	}
	for i := initialWorkers; i < peakWorkers; i++ {
		handles[i] = spawnWorker(i)
	}
	defer func() {
		for _, h := range handles {
			if h.cancel != nil {
				h.cancel()
			}
		}
		for _, h := range handles {
			if h.done != nil {
				<-h.done
			}
		}
	}()

	time.Sleep(150 * time.Millisecond)
	turnsInfo, err := queue.turns.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if turnsInfo.NumWaiting > peakWorkers {
		t.Fatalf("unexpected NumWaiting=%d on turns consumer", turnsInfo.NumWaiting)
	}

	session := db.Session{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}
	sender := queue.InputSender(session)
	const waveOne = 320
	for i := range waveOne {
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.UserMessage{Text: fmt.Sprintf("w1-%d", i)},
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.ToolResultReady{},
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}

	waitForAtomic := func(wantTurns, wantConts int64) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if handledTurns.Load() == wantTurns && handledConts.Load() == wantConts {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for deliveries: turns=%d/%d conts=%d/%d", handledTurns.Load(), wantTurns, handledConts.Load(), wantConts)
	}
	waitForAtomic(waveOne, waveOne)

	for i := remainingWorkers; i < peakWorkers; i++ {
		handles[i].cancel()
	}
	const waveTwo = 128
	for i := range waveTwo {
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.UserMessage{Text: fmt.Sprintf("w2-%d", i)},
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.ChoiceResponse{},
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	for i := remainingWorkers; i < peakWorkers; i++ {
		<-handles[i].done
		handles[i] = workerHandle{}
	}

	waitForAtomic(waveOne+waveTwo, waveOne+waveTwo)

	uniqueWorkers := 0
	handledBy.Range(func(_, _ any) bool {
		uniqueWorkers++
		return true
	})
	if uniqueWorkers < 32 {
		t.Fatalf("expected wide fan-out participation across workers, got %d unique workers", uniqueWorkers)
	}
	for _, c := range []jetstream.Consumer{queue.turns, queue.continuations, queue.resumes} {
		ci, err := c.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ci.NumPending != 0 || ci.NumAckPending != 0 {
			t.Fatalf("consumer %s not drained: pending=%d ack_pending=%d", ci.Name, ci.NumPending, ci.NumAckPending)
		}
	}
}

type gatingAffinityStore struct {
	inner     *memoryAffinityStore
	target    string
	started   chan struct{}
	release   chan struct{}
	once      sync.Once
	seenCalls atomic.Int64
}

func (g *gatingAffinityStore) Get(ctx context.Context, sessionUUID string) (AffinityEntry, bool, error) {
	return g.inner.Get(ctx, sessionUUID)
}

func (g *gatingAffinityStore) Set(ctx context.Context, sessionUUID string, entry AffinityEntry) error {
	if entry.WorkerID == g.target {
		g.seenCalls.Add(1)
		g.once.Do(func() { close(g.started) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.release:
		}
	}
	return g.inner.Set(ctx, sessionUUID, entry)
}

func TestDrainingWorkerDoesNotClobberMigratedAffinity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	inner := newMemoryAffinityStore()
	gated := &gatingAffinityStore{
		inner:   inner,
		target:  "w1",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	w1 := New(nil, nil, nil).
		WithWorkerID("w1").
		WithIncarnation("inc-1").
		WithAffinityStore(gated)
	w2 := New(nil, nil, nil).
		WithWorkerID("w2").
		WithIncarnation("inc-2").
		WithAffinityStore(inner)

	drainCtx, stopW1 := context.WithCancel(ctx)
	w1Done := make(chan struct{})
	go func() {
		defer close(w1Done)
		w1.consume(drainCtx, 200*time.Millisecond, func(context.Context, int, jetstream.Msg, []byte) {})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		w1.affinityState.mu.Lock()
		ready := w1.affinityState.writeCtx != nil
		w1.affinityState.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("w1 lifecycle did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}

	sessionUUID := uuid.NewString()
	w1.recordSessionAffinity(sessionUUID, sessionUUID, false)
	<-gated.started

	stopW1()
	deadline = time.Now().Add(2 * time.Second)
	for !w1.affinityState.isDraining() {
		if time.Now().After(deadline) {
			t.Fatal("w1 did not transition to draining state")
		}
		time.Sleep(time.Millisecond)
	}
	w1.recordSessionAffinity(sessionUUID, sessionUUID, false)
	<-w1Done

	migrated := AffinityEntry{WorkerID: "w2", Incarnation: "inc-2", UpdatedAt: time.Now().UTC()}
	w2.recordSessionAffinity(sessionUUID, sessionUUID, false)
	waitForAffinitySets(t, inner, 1)

	close(gated.release)
	w1.recordSessionAffinity(sessionUUID, sessionUUID, false)
	time.Sleep(25 * time.Millisecond)

	got, found, err := inner.Get(ctx, sessionUUID)
	if err != nil || !found {
		t.Fatalf("expected affinity entry, found=%t err=%v", found, err)
	}
	if got.WorkerID != migrated.WorkerID || got.Incarnation != migrated.Incarnation {
		t.Fatalf("draining worker clobbered migrated affinity: got %+v, want %+v", got, migrated)
	}
	if gated.seenCalls.Load() != 1 {
		t.Fatalf("expected draining recordSessionAffinity to be suppressed, got %d store calls", gated.seenCalls.Load())
	}
}

func TestAffinityWriteCacheBoundedUnderHighChurn(t *testing.T) {
	cache := newAffinityWriteCache(5 * time.Minute)
	now := time.Now()
	for i := range 10000 {
		cache.markWritten(fmt.Sprintf("session-%d", i), now.Add(time.Duration(i)*time.Millisecond))
	}
	if got := len(cache.written); got > affinityWriteCacheMaxEntries {
		t.Fatalf("affinity write cache grew beyond bound: %d > %d", got, affinityWriteCacheMaxEntries)
	}
}

func TestScaleOutOverflowAndScaleInAffinityMigrationEmbedded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	url := queue.conn.ConnectedUrl()
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	const perWorkerCap = 6
	const warmSessions = 36
	const coldSessions = 36
	const totalSessions = warmSessions + coldSessions

	type proc struct {
		id     string
		inc    string
		cancel context.CancelFunc
		done   chan struct{}
	}

	var mu sync.Mutex
	counts := make(map[string]int)
	var completions [totalSessions]chan string
	for i := range completions {
		completions[i] = make(chan string, 8)
	}
	var phaseGate atomic.Pointer[chan struct{}]

	sessions := make([]db.Session, totalSessions)
	idxBySession := make(map[string]int, totalSessions)
	for i := range sessions {
		s := db.Session{
			UUID:             uuid.NewString(),
			OrganizationUUID: uuid.NewString(),
			WorkspaceUUID:    uuid.NewString(),
		}
		sessions[i] = s
		idxBySession[s.UUID] = i
	}

	startWorker := func(workerID string) *proc {
		conn, err := nats.Connect(url, nats.Name(workerID))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		wq, err := Bind(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		wq.WithAffinityStore(store)
		inc := uuid.NewString()
		w := New(nil, wq, nil).
			WithWorkerID(workerID).
			WithIncarnation(inc).
			WithAffinityStore(store).
			WithMaxConcurrentDeliveries(perWorkerCap)
		wCtx, wCancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.consume(wCtx, time.Second, func(workCtx context.Context, _ int, msg jetstream.Msg, payload []byte) {
				raw := payload
				if msg != nil {
					raw = msg.Data()
				}
				env, err := decodeDelivery(raw)
				if err != nil {
					t.Error(err)
					return
				}
				if gatePtr := phaseGate.Load(); gatePtr != nil {
					<-*gatePtr
				}
				w.recordSessionAffinity(env.Turn.SessionUUID, env.Turn.SessionUUID, msg == nil)
				route := "global"
				if msg == nil {
					route = "direct"
				} else {
					_ = msg.DoubleAck(workCtx)
				}
				mu.Lock()
				counts[workerID]++
				mu.Unlock()
				idx := idxBySession[env.Turn.SessionUUID]
				completions[idx] <- workerID + ":" + route
			})
		}()
		p := &proc{id: workerID, inc: inc, cancel: wCancel, done: done}
		return p
	}

	procs := make(map[string]*proc)
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("w%d", i)
		procs[id] = startWorker(id)
	}
	defer func() {
		for _, p := range procs {
			p.cancel()
		}
		for _, p := range procs {
			<-p.done
		}
	}()

	time.Sleep(100 * time.Millisecond)

	sendRange := func(from, to int, label string, allowDirect bool) {
		for i := from; i < to; i++ {
			s := sessions[i]
			sender := queue.InputSender(s).(natsInputSender)
			if _, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
				GroupID: cloudharness.ThreadID(s.UUID),
				Content: cloudharness.UserMessage{Text: label},
			}, uuid.NewString(), allowDirect); err != nil {
				t.Fatal(err)
			}
		}
	}
	waitRange := func(from, to int) []string {
		res := make([]string, to-from)
		for i := from; i < to; i++ {
			select {
			case v := <-completions[i]:
				res[i-from] = v
			case <-ctx.Done():
				t.Fatalf("timed out waiting for session %d completion", i)
			}
		}
		return res
	}

	sendRange(0, warmSessions, "round1", true)
	waitRange(0, warmSessions)
	time.Sleep(60 * time.Millisecond)
	sendRange(0, warmSessions, "round2", true)
	r2 := waitRange(0, warmSessions)
	directR2 := 0
	for _, item := range r2 {
		if len(item) >= 7 && item[len(item)-7:] == ":direct" {
			directR2++
		}
	}
	if directR2 == 0 {
		t.Fatalf("expected warm direct hits on initial 3 workers, got %v", r2)
	}

	for i := 4; i <= 12; i++ {
		id := fmt.Sprintf("w%d", i)
		procs[id] = startWorker(id)
	}
	time.Sleep(150 * time.Millisecond)

	burstGate := make(chan struct{})
	phaseGate.Store(&burstGate)
	sendRange(0, totalSessions, "scale-out-burst", true)
	time.Sleep(150 * time.Millisecond)
	close(burstGate)
	phaseGate.Store(nil)
	waitRange(0, totalSessions)
	time.Sleep(100 * time.Millisecond)

	scaledToNew := 0
	for i := range totalSessions {
		entry, ok, _ := store.Get(ctx, sessions[i].UUID)
		if !ok {
			t.Fatalf("missing affinity for session %d", i)
		}
		if entry.WorkerID != "w1" && entry.WorkerID != "w2" && entry.WorkerID != "w3" {
			scaledToNew++
		}
	}
	if scaledToNew == 0 {
		t.Fatalf("expected overflow and new sessions to migrate onto w4..w12, counts=%v", counts)
	}

	for i := 4; i <= 12; i++ {
		id := fmt.Sprintf("w%d", i)
		procs[id].cancel()
		<-procs[id].done
		delete(procs, id)
	}

	sendRange(0, totalSessions, "scale-in-r1", true)
	waitRange(0, totalSessions)
	time.Sleep(100 * time.Millisecond)

	sendRange(0, totalSessions, "scale-in-r2", true)
	finalResults := waitRange(0, totalSessions)
	directAfterScaleIn := 0
	for _, item := range finalResults {
		if len(item) >= 7 && item[len(item)-7:] == ":direct" {
			directAfterScaleIn++
		}
	}
	if directAfterScaleIn < totalSessions/2 {
		t.Fatalf("expected warm direct affinity restored after scale-in, got %d/%d", directAfterScaleIn, totalSessions)
	}

	for i := range totalSessions {
		entry, ok, _ := store.Get(ctx, sessions[i].UUID)
		if !ok || (entry.WorkerID != "w1" && entry.WorkerID != "w2" && entry.WorkerID != "w3") {
			t.Fatalf("session %d left pointing to scaled-in worker: %+v (ok=%t)", i, entry, ok)
		}
		if entry.Incarnation != procs[entry.WorkerID].inc {
			t.Fatalf("session %d has stale incarnation %q, want %q", i, entry.Incarnation, procs[entry.WorkerID].inc)
		}
	}
}
