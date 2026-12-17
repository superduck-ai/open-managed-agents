package harnessworker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestInteractiveResumeBypassesRecoveryBacklogAndPreservesRecoveryProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	queue := harnessTestQueue(t)
	store := newMemoryAffinityStore()
	queue.WithAffinityStore(store)

	worker := New(nil, queue, nil).
		WithWorkerID("worker-fair").
		WithIncarnation("inc-fair").
		WithMaxConcurrentDeliveries(5).
		WithAffinityStore(store)

	const recoveryBacklog = 24
	const interactiveCount = 8

	session := db.Session{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}
	sender := queue.InputSender(session).(natsInputSender)

	recoveryIDs := make(map[string]bool, recoveryBacklog)
	for range recoveryBacklog {
		id := uuid.NewString()
		recoveryIDs[id] = true
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: cloudharness.TurnRecovery{},
		}, id); err != nil {
			t.Fatal(err)
		}
	}

	firstWaveGate := make(chan struct{})
	firstWaveReady := make(chan struct{})
	var firstWaveCount atomic.Int32

	var mu sync.Mutex
	var completionOrder []string
	allDone := make(chan struct{})

	serveCtx, stopServe := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		worker.consume(serveCtx, time.Second, func(workCtx context.Context, _ int, msg jetstream.Msg, payload []byte) {
			raw := payload
			if msg != nil {
				raw = msg.Data()
			}
			env, err := decodeDelivery(raw)
			if err != nil {
				t.Error(err)
				return
			}
			if !env.interactiveResume() && firstWaveCount.Add(1) <= 4 {
				if firstWaveCount.Load() == 4 {
					close(firstWaveReady)
				}
				<-firstWaveGate
			} else if !env.interactiveResume() {
				time.Sleep(15 * time.Millisecond)
			} else {
				time.Sleep(2 * time.Millisecond)
			}
			if msg != nil {
				_ = msg.DoubleAck(workCtx)
			}
			mu.Lock()
			completionOrder = append(completionOrder, env.Kind+":"+env.Turn.UUID)
			if len(completionOrder) == recoveryBacklog+interactiveCount {
				close(allDone)
			}
			mu.Unlock()
		})
	}()
	defer func() {
		stopServe()
		<-stopped
	}()

	select {
	case <-firstWaveReady:
	case <-ctx.Done():
		t.Fatal("initial 4 recovery slots did not saturate")
	}

	interactiveInputs := []cloudharness.Input{
		cloudharness.ChoiceResponse{},
		cloudharness.ToolResultReady{},
		cloudharness.SubagentResultReady{},
		cloudharness.BudgetResumed{},
	}
	for i := range interactiveCount {
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(session.UUID),
			Content: interactiveInputs[i%len(interactiveInputs)],
		}, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}

	waitForConsumerPending := func(c jetstream.Consumer, want uint64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			info, err := c.Info(ctx)
			if err == nil && info.NumPending+uint64(info.NumAckPending) >= want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("consumer did not observe %d pending messages", want)
	}
	waitForConsumerPending(queue.continuations, interactiveCount)

	close(firstWaveGate)

	select {
	case <-allDone:
	case <-ctx.Done():
		t.Fatal("timed out draining mixed interactive and recovery resumes")
	}

	mu.Lock()
	defer mu.Unlock()
	lastInteractiveIndex := -1
	for i, entry := range completionOrder {
		if entry[:len(turnRecoveryKind)] != turnRecoveryKind {
			lastInteractiveIndex = i
		}
	}
	if lastInteractiveIndex < 0 {
		t.Fatal("no interactive continuations completed")
	}
	if lastInteractiveIndex >= 16 {
		t.Fatalf("interactive continuations suffered head-of-line blocking behind recovery backlog: last interactive finished at %d/%d", lastInteractiveIndex, len(completionOrder))
	}
}

func TestResumeQuotaArbiterPreventsStarvationAndLeaksUnderContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, nil).WithMaxConcurrentDeliveries(6)
		for range 4 {
			if !w.tryAcquireResumeQuota(w.continuationsSlots) {
				t.Fatal("expected initial interactive quota acquire")
			}
		}
		if w.tryAcquireResumeQuota(w.resumesSlots) || w.tryAcquireResumeQuota(w.continuationsSlots) {
			t.Fatal("expected resume quota saturation at 4/6 slots")
		}

		ctx := t.Context()
		grants := make(chan string, 12)
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				if w.acquireResumeQuota(ctx, w.continuationsSlots, false) {
					grants <- "interactive"
				}
			})
		}
		for range 2 {
			wg.Go(func() {
				if w.acquireResumeQuota(ctx, w.resumesSlots, false) {
					grants <- "recovery"
				}
			})
		}
		synctest.Wait()

		activeInteractive := 4
		activeRecovery := 0
		seenInteractive := 0
		seenRecovery := 0
		for range 8 {
			if activeRecovery > 0 {
				w.releaseResumeQuota(w.resumesSlots)
				activeRecovery--
			} else {
				w.releaseResumeQuota(w.continuationsSlots)
				activeInteractive--
			}
			synctest.Wait()
			kind := <-grants
			if kind == "interactive" {
				seenInteractive++
				activeInteractive++
			} else {
				seenRecovery++
				activeRecovery++
			}
		}
		wg.Wait()
		if seenInteractive != 6 || seenRecovery != 2 {
			t.Fatalf("unexpected grants interactive=%d recovery=%d", seenInteractive, seenRecovery)
		}
		for range activeInteractive {
			w.releaseResumeQuota(w.continuationsSlots)
		}
		for range activeRecovery {
			w.releaseResumeQuota(w.resumesSlots)
		}
		if len(w.resumesSlots) != 0 {
			t.Fatalf("leaked %d resume quota permits", len(w.resumesSlots))
		}
	})
}

func TestResumeQuotaArbiterExpandsRecoveryToFullCapacityAfterInteractiveCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, nil).WithMaxConcurrentDeliveries(6)
		if !w.tryAcquireResumeQuota(w.continuationsSlots) {
			t.Fatal("expected initial interactive acquire")
		}
		if !w.tryAcquireResumeQuota(w.resumesSlots) {
			t.Fatal("expected recovery floor acquire while interactive hot")
		}
		if w.tryAcquireResumeQuota(w.resumesSlots) {
			t.Fatal("expected second recovery acquire capped while interactive hot")
		}

		ctx := t.Context()
		granted := make(chan struct{}, 3)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if w.acquireResumeQuota(ctx, w.resumesSlots, false) {
					granted <- struct{}{}
				}
			})
		}
		synctest.Wait()
		if len(granted) != 0 {
			t.Fatalf("expected 0 extra recovery grants while interactive active, got %d", len(granted))
		}

		w.releaseResumeQuota(w.continuationsSlots)
		time.Sleep(interactiveHotWindow / 2)
		synctest.Wait()
		if len(granted) != 0 {
			t.Fatalf("expected 0 extra recovery grants before hot window expiry, got %d", len(granted))
		}

		time.Sleep(interactiveHotWindow)
		synctest.Wait()
		wg.Wait()
		if len(granted) != 3 {
			t.Fatalf("expected all 3 queued recovery grants after cooldown, got %d", len(granted))
		}
		if len(w.resumesSlots) != 4 {
			t.Fatalf("expected full 4/4 recovery utilization after cooldown, got %d", len(w.resumesSlots))
		}
		for range 4 {
			w.releaseResumeQuota(w.resumesSlots)
		}
		if len(w.resumesSlots) != 0 {
			t.Fatalf("leaked %d resume quota permits", len(w.resumesSlots))
		}
	})
}

func TestResumeQuotaArbiterConcurrentCancelAndPeekRace(t *testing.T) {
	w := New(nil, nil, nil).WithMaxConcurrentDeliveries(8)
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			quota := w.resumesSlots
			if i%2 == 0 {
				quota = w.continuationsSlots
			}
			for j := range 80 {
				reqCtx, cancel := context.WithTimeout(t.Context(), time.Duration((j%5)+1)*200*time.Microsecond)
				if j%4 == 0 {
					_ = w.acquireResumeQuota(reqCtx, quota, true)
				} else if j%4 == 1 {
					if w.tryAcquireResumeQuota(quota) {
						time.Sleep(100 * time.Microsecond)
						w.releaseResumeQuota(quota)
					}
				} else if w.acquireResumeQuota(reqCtx, quota, false) {
					time.Sleep(150 * time.Microsecond)
					w.releaseResumeQuota(quota)
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if len(w.resumesSlots) != 0 {
		t.Fatalf("leaked %d resume slots after concurrent cancellation stress", len(w.resumesSlots))
	}
}
