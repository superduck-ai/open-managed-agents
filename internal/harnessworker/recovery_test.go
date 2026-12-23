package harnessworker

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
)

func TestRecoverySchedule(t *testing.T) {
	var s recoverySchedule
	check := func(result db.RecoveryResult, err error, low, high time.Duration) {
		t.Helper()
		if d := s.delay(result, err); d < low || d > high {
			t.Fatalf("delay %s outside [%s,%s]", d, low, high)
		}
	}
	for _, sec := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
		check(db.RecoveryResult{Settled: 1, More: true}, context.DeadlineExceeded, sec*4/5, sec)
	}
	for _, ms := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond} {
		check(db.RecoveryResult{Busy: true}, nil, ms*4/5, ms)
	}
	check(db.RecoveryResult{Deferred: 1}, nil, 5*time.Second, 5*time.Second)
	for range 3 {
		check(db.RecoveryResult{Busy: true, More: true}, nil, 0, 0)
	}
	check(db.RecoveryResult{Busy: true, More: true}, nil, 40*time.Millisecond, 50*time.Millisecond)
	check(db.RecoveryResult{Settled: 3, Deferred: 1}, nil, 0, 0)
	check(db.RecoveryResult{Busy: true}, nil, 40*time.Millisecond, 50*time.Millisecond)
	check(db.RecoveryResult{}, context.DeadlineExceeded, 800*time.Millisecond, time.Second)
	check(db.RecoveryResult{}, nil, 5*time.Second, 5*time.Second)
}

func TestRecoveryIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int64
		var group sync.WaitGroup
		for range 32 {
			group.Go(func() {
				new(Worker).runTokenRecovery(ctx, func(context.Context, int) (db.RecoveryResult, error) {
					calls.Add(1)
					return db.RecoveryResult{}, nil
				})
			})
		}
		synctest.Wait()
		time.Sleep(time.Minute - time.Millisecond)
		synctest.Wait()
		cancel()
		group.Wait()
		if calls.Load() != 32*12 {
			t.Fatalf("idle scans=%d", calls.Load())
		}
	})
}

func TestRecoveryLeaderHandoverAndFallback(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	logger := slog.New(slog.DiscardHandler)
	workerA := &Worker{
		logger: logger,
		recoveryLeader: harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{
			OwnerID: "a",
			TTL:     harnesslease.DefaultTokenRecoveryLeaderTTL,
		}),
	}
	workerB := &Worker{
		logger: logger,
		recoveryLeader: harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{
			OwnerID: "b",
			TTL:     harnesslease.DefaultTokenRecoveryLeaderTTL,
		}),
	}

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(t.Context())
	defer cancelB()

	var callsA, callsB atomic.Int64
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		workerA.runTokenRecovery(ctxA, func(context.Context, int) (db.RecoveryResult, error) {
			callsA.Add(1)
			return db.RecoveryResult{}, nil
		})
	}()

	time.Sleep(50 * time.Millisecond)
	if callsA.Load() != 1 {
		t.Fatalf("expected worker A to lead and sweep once, got %d", callsA.Load())
	}

	if workerB.tryLeadTokenRecovery(ctxB) {
		t.Fatal("expected worker B not to lead while worker A holds token_recovery")
	}

	cancelA()
	<-doneA

	if !workerB.tryLeadTokenRecovery(ctxB) {
		t.Fatal("expected worker B to acquire token_recovery after worker A exits")
	}
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		workerB.runTokenRecovery(ctxB, func(context.Context, int) (db.RecoveryResult, error) {
			callsB.Add(1)
			return db.RecoveryResult{}, nil
		})
	}()
	time.Sleep(50 * time.Millisecond)
	if callsB.Load() != 1 {
		t.Fatalf("expected worker B to sweep after handover, got %d", callsB.Load())
	}
	cancelB()
	<-doneB

	mr.Close()
	if !workerB.tryLeadTokenRecovery(t.Context()) {
		t.Fatal("expected worker B to fall back to local sweeping when redis closes")
	}
}
