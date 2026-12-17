package harnessworker

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestQuintCounterexampleResumeFairnessReservedResumeNotDisplacedByTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(5)
		for range 5 {
			w.deliverySlots <- struct{}{}
		}
		ctx := t.Context()
		order := make(chan string, 8)

		go func() {
			if w.reserveDelivery(ctx, &waitingDeliveryMessage{}, w.continuationsSlots) {
				order <- "resume"
			}
		}()
		synctest.Wait()

		for range 4 {
			go func() {
				if w.reserveDelivery(ctx, &waitingDeliveryMessage{}, nil) {
					order <- "turn"
				}
			}()
		}
		synctest.Wait()

		<-w.deliverySlots
		synctest.Wait()

		select {
		case got := <-order:
			if got != "resume" {
				t.Fatalf("reserved resume displaced by turn: first granted %q", got)
			}
		default:
			t.Fatal("reserved resume was not woken on first freed delivery slot")
		}

		for range 4 {
			<-w.deliverySlots
		}
		synctest.Wait()
		for range 4 {
			if got := <-order; got != "turn" {
				t.Fatalf("unexpected non-turn grant %q", got)
			}
		}
		w.releaseDelivery(w.continuationsSlots)
		for range 4 {
			w.releaseDelivery(nil)
		}
		if len(w.deliverySlots) != 0 || len(w.resumesSlots) != 0 {
			t.Fatalf("leaked slots: delivery=%d resume=%d", len(w.deliverySlots), len(w.resumesSlots))
		}
	})
}

func TestQuintCounterexampleResumeFairnessDirectYieldsToWaitingGlobalResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(5)
		for range 4 {
			if !w.tryAcquireResumeQuota(w.continuationsSlots) {
				t.Fatal("expected initial continuation quota")
			}
		}
		if w.tryAcquireResumeQuota(w.resumesSlots) {
			t.Fatal("expected recovery quota blocked at saturation")
		}

		ctx := t.Context()
		globalGranted := make(chan string, 2)
		var wg sync.WaitGroup
		wg.Go(func() {
			if w.acquireResumeQuota(ctx, w.continuationsSlots, false) {
				globalGranted <- "interactive"
			}
		})
		wg.Go(func() {
			if w.acquireResumeQuota(ctx, w.resumesSlots, false) {
				globalGranted <- "recovery"
			}
		})
		synctest.Wait()

		w.releaseResumeQuota(w.continuationsSlots)
		if w.tryAcquireResumeQuota(w.continuationsSlots) {
			t.Fatal("direct continuation overtook waiting global continuation")
		}
		if w.tryAcquireResumeQuota(w.resumesSlots) {
			t.Fatal("direct recovery overtook waiting global resumes")
		}
		synctest.Wait()

		if got := <-globalGranted; got != "interactive" {
			t.Fatalf("expected queued global interactive resume before recovery, got %q", got)
		}

		w.releaseResumeQuota(w.continuationsSlots)
		synctest.Wait()
		if got := <-globalGranted; got != "recovery" {
			t.Fatalf("expected queued global recovery resume after interactive grant, got %q", got)
		}
		wg.Wait()

		for range 4 {
			w.releaseResumeQuota(w.continuationsSlots)
		}
		w.releaseResumeQuota(w.resumesSlots)
		if len(w.resumesSlots) != 0 {
			t.Fatalf("leaked %d resume slots", len(w.resumesSlots))
		}
		if !w.tryAcquireResumeQuota(w.continuationsSlots) {
			t.Fatal("direct resume failed after global queues emptied")
		}
		w.releaseResumeQuota(w.continuationsSlots)
	})
}

func TestQuintCounterexampleResumeFairnessInteractiveFloodPreservesRecoveryFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(12)
		if cap(w.resumesSlots) != 9 {
			t.Fatalf("resumesCap(12) = %d, want 9", cap(w.resumesSlots))
		}
		floor := w.resumeArbiter.recoveryFloor()
		if floor < 1 {
			t.Fatalf("unexpected recovery floor %d", floor)
		}

		for range 9 {
			if !w.tryAcquireResumeQuota(w.continuationsSlots) {
				t.Fatal("expected initial interactive fill")
			}
		}

		ctx := t.Context()
		recoveryGranted := make(chan int, 4)
		interactiveGranted := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for i := range 3 {
			idx := i
			wg.Go(func() {
				if w.acquireResumeQuota(ctx, w.resumesSlots, false) {
					recoveryGranted <- idx
				}
			})
		}
		for range 12 {
			wg.Go(func() {
				if w.acquireResumeQuota(ctx, w.continuationsSlots, false) {
					interactiveGranted <- struct{}{}
				}
			})
		}
		synctest.Wait()

		activeInteractive := 9
		activeRecovery := 0
		for range 15 {
			w.releaseResumeQuota(w.continuationsSlots)
			activeInteractive--
			synctest.Wait()
			select {
			case <-recoveryGranted:
				activeRecovery++
			default:
			}
			select {
			case <-interactiveGranted:
				activeInteractive++
			default:
			}
		}
		for activeRecovery+activeInteractive < 15 && (len(recoveryGranted) > 0 || len(interactiveGranted) > 0) {
			select {
			case <-recoveryGranted:
				activeRecovery++
			case <-interactiveGranted:
				activeInteractive++
			}
		}
		if activeRecovery < floor {
			t.Fatalf("recovery starved under interactive flood: granted %d < floor %d", activeRecovery, floor)
		}

		for activeRecovery > 0 {
			w.releaseResumeQuota(w.resumesSlots)
			activeRecovery--
			synctest.Wait()
			select {
			case <-recoveryGranted:
				activeRecovery++
			case <-interactiveGranted:
				activeInteractive++
			default:
			}
		}
		for activeInteractive > 0 {
			w.releaseResumeQuota(w.continuationsSlots)
			activeInteractive--
			synctest.Wait()
			for {
				progressed := false
				select {
				case <-recoveryGranted:
					activeRecovery++
					progressed = true
				case <-interactiveGranted:
					activeInteractive++
					progressed = true
				default:
				}
				if !progressed {
					break
				}
			}
			for activeRecovery > 0 {
				w.releaseResumeQuota(w.resumesSlots)
				activeRecovery--
			}
		}
		wg.Wait()
		if len(w.resumesSlots) != 0 {
			t.Fatalf("leaked %d resume slots after recovery floor test", len(w.resumesSlots))
		}
	})
}

func TestQuintCounterexampleResumeQuotaSmallLimitsAndCancelNoLeak(t *testing.T) {
	wSingle := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(1)
	if wSingle.resumesSlots != nil || !wSingle.tryAcquireResumeQuota(wSingle.resumesSlots) {
		t.Fatal("single-slot worker must allow resume without separate resume quota channel")
	}
	wSingle.releaseResumeQuota(wSingle.resumesSlots)

	wFour := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(4)
	if got := cap(wFour.resumesSlots); got != 3 {
		t.Fatalf("cap(resumesSlots) for limit=4 = %d, want 3", got)
	}
	for range 3 {
		if !wFour.tryAcquireResumeQuota(wFour.continuationsSlots) {
			t.Fatal("expected resume quota permit")
		}
	}
	if wFour.tryAcquireResumeQuota(wFour.resumesSlots) {
		t.Fatal("expected 4th resume rejected to preserve 1 turn slot")
	}
	for range 3 {
		wFour.releaseResumeQuota(wFour.continuationsSlots)
	}

	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(4)
		for range 4 {
			w.deliverySlots <- struct{}{}
		}
		cancelCtx, cancel := context.WithCancel(t.Context())
		done := make(chan bool, 1)
		go func() {
			done <- w.reserveDelivery(cancelCtx, &waitingDeliveryMessage{}, w.continuationsSlots)
		}()
		synctest.Wait()
		if len(w.resumesSlots) != 1 {
			t.Fatalf("expected waiting resume to hold 1 resume quota slot, got %d", len(w.resumesSlots))
		}
		cancel()
		synctest.Wait()
		if <-done {
			t.Fatal("canceled waiting resume must not report reserved")
		}
		if len(w.resumesSlots) != 0 {
			t.Fatalf("canceled resume waiting on deliverySlots leaked %d quota permit(s)", len(w.resumesSlots))
		}
		for range 4 {
			<-w.deliverySlots
		}
	})
}

func TestQuintCounterexampleAffinityMigrationNewIncarnationNoResponders(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store).WithDirectDispatch(true)

	session := db.Session{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}

	w1Conn, err := nats.Connect(queue.conn.ConnectedUrl())
	if err != nil {
		t.Fatal(err)
	}
	defer w1Conn.Close()
	w1Queue, err := Bind(ctx, w1Conn)
	if err != nil {
		t.Fatal(err)
	}
	w1 := New(nil, w1Queue, slog.New(slog.DiscardHandler)).
		WithWorkerID("worker-mig").
		WithIncarnation("inc-1").
		WithMaxConcurrentDeliveries(4).
		WithAffinityStore(store)

	w1Ctx, stopW1 := context.WithCancel(ctx)
	w1Stopped := make(chan struct{})
	go func() {
		defer close(w1Stopped)
		w1.consume(w1Ctx, time.Second, func(context.Context, int, jetstream.Msg, []byte) {})
	}()
	if err := store.Set(ctx, session.UUID, AffinityEntry{WorkerID: "worker-mig", Incarnation: "inc-1"}); err != nil {
		t.Fatal(err)
	}
	stopW1()
	<-w1Stopped

	w2Conn, err := nats.Connect(queue.conn.ConnectedUrl())
	if err != nil {
		t.Fatal(err)
	}
	defer w2Conn.Close()
	w2Queue, err := Bind(ctx, w2Conn)
	if err != nil {
		t.Fatal(err)
	}
	w2 := New(nil, w2Queue, slog.New(slog.DiscardHandler)).
		WithWorkerID("worker-mig").
		WithIncarnation("inc-2").
		WithMaxConcurrentDeliveries(4).
		WithAffinityStore(store)

	var gotGlobal atomic.Int32
	var gotDirect atomic.Int32
	var total atomic.Int32
	fallbackDone := make(chan struct{})
	directDone := make(chan struct{})

	serveCtx, stopW2 := context.WithCancel(ctx)
	w2Stopped := make(chan struct{})
	go func() {
		defer close(w2Stopped)
		w2.consume(serveCtx, time.Second, func(workCtx context.Context, _ int, msg jetstream.Msg, payload []byte) {
			raw := payload
			isDirect := msg == nil
			if msg != nil {
				raw = msg.Data()
			}
			env, decErr := decodeDelivery(raw)
			if decErr != nil {
				t.Error(decErr)
				return
			}
			w2.recordSessionAffinity(env.Turn.SessionUUID, env.Turn.ThreadUUID, isDirect)
			if msg != nil {
				_ = msg.DoubleAck(workCtx)
				gotGlobal.Add(1)
				close(fallbackDone)
			} else {
				gotDirect.Add(1)
				close(directDone)
			}
			total.Add(1)
		})
	}()
	defer func() {
		stopW2()
		<-w2Stopped
	}()

	sender := queue.InputSender(session).(natsInputSender)
	direct1, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(session.UUID),
		Content: cloudharness.ToolResultReady{},
	}, uuid.NewString(), true)
	if err != nil {
		t.Fatal(err)
	}
	if direct1 {
		t.Fatal("stale incarnation direct dispatch must fail and fall back to global queue")
	}

	select {
	case <-fallbackDone:
	case <-ctx.Done():
		t.Fatal("timed out waiting for new incarnation to claim global fallback")
	}

	entry, found, err := store.Get(ctx, session.UUID)
	if err != nil || !found || entry.Incarnation != "inc-2" {
		t.Fatalf("expected affinity refreshed to inc-2, got found=%v entry=%+v err=%v", found, entry, err)
	}

	direct2, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(session.UUID),
		Content: cloudharness.ToolResultReady{},
	}, uuid.NewString(), true)
	if err != nil {
		t.Fatal(err)
	}
	if !direct2 {
		t.Fatal("expected refreshed incarnation direct dispatch to succeed")
	}

	select {
	case <-directDone:
	case <-ctx.Done():
		t.Fatal("timed out waiting for direct delivery to inc-2")
	}
	if gotGlobal.Load() != 1 || gotDirect.Load() != 1 || total.Load() != 2 {
		t.Fatalf("unexpected delivery counts global=%d direct=%d total=%d", gotGlobal.Load(), gotDirect.Load(), total.Load())
	}
}

func TestQuintCounterexampleDeliveryRecoveryLostBeforeAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	url := queue.conn.ConnectedUrl()

	conn1, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn1.Close()
	q1, err := Bind(ctx, conn1)
	if err != nil {
		t.Fatal(err)
	}
	w1 := New(nil, q1, slog.New(slog.DiscardHandler)).
		WithWorkerID("drainer").
		WithIncarnation("inc-1").
		WithMaxConcurrentDeliveries(1).
		WithDrainTimeout(200 * time.Millisecond)

	conn2, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	q2, err := Bind(ctx, conn2)
	if err != nil {
		t.Fatal(err)
	}
	w2 := New(nil, q2, slog.New(slog.DiscardHandler)).
		WithWorkerID("survivor").
		WithIncarnation("inc-2").
		WithMaxConcurrentDeliveries(1)

	w1Busy := make(chan struct{})
	w1Release := make(chan struct{})
	w1Served := make(chan string, 2)
	w1Ctx, stopW1 := context.WithCancel(ctx)
	w1Stopped := make(chan struct{})
	go func() {
		defer close(w1Stopped)
		w1.consume(w1Ctx, 500*time.Millisecond, func(workCtx context.Context, _ int, msg jetstream.Msg, _ []byte) {
			env, _ := decodeDelivery(msg.Data())
			w1Served <- env.Turn.UUID
			close(w1Busy)
			<-w1Release
			_ = msg.DoubleAck(workCtx)
		})
	}()

	session := db.Session{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}
	sender := queue.InputSender(session)
	firstID := uuid.NewString()
	secondID := uuid.NewString()
	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(session.UUID),
		Content: cloudharness.UserMessage{Text: "first"},
	}, firstID); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w1Busy:
	case <-ctx.Done():
		t.Fatal("w1 did not claim first delivery")
	}

	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(session.UUID),
		Content: cloudharness.UserMessage{Text: "second"},
	}, secondID); err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	close(w1Release)
	stopW1()
	<-w1Stopped

	w2Served := make(chan string, 2)
	w2Ctx, stopW2 := context.WithCancel(ctx)
	w2Stopped := make(chan struct{})
	go func() {
		defer close(w2Stopped)
		w2.consume(w2Ctx, 500*time.Millisecond, func(workCtx context.Context, _ int, msg jetstream.Msg, _ []byte) {
			env, _ := decodeDelivery(msg.Data())
			_ = msg.DoubleAck(workCtx)
			w2Served <- env.Turn.UUID
		})
	}()
	defer func() {
		stopW2()
		<-w2Stopped
	}()

	recoverDeadline := time.NewTimer(3 * time.Second)
	defer recoverDeadline.Stop()
	select {
	case id := <-w2Served:
		if id != secondID {
			t.Fatalf("unexpected delivery recovered by survivor: %q, want %q", id, secondID)
		}
	case id := <-w1Served:
		if id == secondID {
			return
		}
		select {
		case id2 := <-w2Served:
			if id2 != secondID {
				t.Fatalf("unexpected second delivery %q", id2)
			}
		case <-recoverDeadline.C:
			t.Fatal("unstarted delivery was not immediately nak'd for fast survivor pickup")
		}
	case <-recoverDeadline.C:
		t.Fatal("unstarted delivery stalled instead of fast recovery before ack wait")
	}
}

func TestQuintCounterexampleWorkerFairnessStickyCannotOvertakeWaitingGlobal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(2)
		for range 2 {
			w.deliverySlots <- struct{}{}
		}
		ctx := t.Context()
		globalGranted := make(chan struct{}, 1)
		go func() {
			if w.reserveDelivery(ctx, &waitingDeliveryMessage{}, nil) {
				globalGranted <- struct{}{}
			}
		}()
		synctest.Wait()

		select {
		case w.deliverySlots <- struct{}{}:
			t.Fatal("direct dispatch stole slot while deliverySlots full with global waiter")
		default:
		}

		<-w.deliverySlots
		synctest.Wait()

		select {
		case <-globalGranted:
		default:
			t.Fatal("waiting global turn did not receive freed delivery slot")
		}

		w.releaseDelivery(nil)
		<-w.deliverySlots

		select {
		case w.deliverySlots <- struct{}{}:
			<-w.deliverySlots
		default:
			t.Fatal("direct dispatch failed after global waiter cleared and capacity freed")
		}
	})
}
