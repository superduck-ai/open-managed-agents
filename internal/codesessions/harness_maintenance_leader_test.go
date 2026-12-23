package codesessions

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
)

func newLeaderTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	return mr, client
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestHarnessTurnMaintenanceSingleLeaderHandoverAndFastPath(t *testing.T) {
	mr, client := newLeaderTestRedis(t)
	logger := slog.New(slog.DiscardHandler)

	serviceA := &Service{
		harnessWake:              make(chan struct{}, 1),
		harnessTurnWake:          make(chan struct{}, 1),
		harnessToolExecuteWake:   make(chan struct{}, 1),
		harnessMaintenanceLeader: harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{OwnerID: "a", TTL: 3 * time.Second, IOTimeout: 150 * time.Millisecond}),
	}
	serviceB := &Service{
		harnessWake:              make(chan struct{}, 1),
		harnessTurnWake:          make(chan struct{}, 1),
		harnessToolExecuteWake:   make(chan struct{}, 1),
		harnessMaintenanceLeader: harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{OwnerID: "b", TTL: 3 * time.Second, IOTimeout: 150 * time.Millisecond}),
	}
	handlerA := &Handler{service: serviceA, logger: logger}
	handlerB := &Handler{service: serviceB, logger: logger}

	var readyA, turnA atomic.Int64
	var readyB, turnB atomic.Int64

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(t.Context())
	defer cancelB()

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		handlerA.runHarnessTurnMaintenanceLoop(ctxA, 20*time.Millisecond, nil, func(context.Context) error {
			readyA.Add(1)
			return nil
		}, func(context.Context) error {
			turnA.Add(1)
			return nil
		})
	}()

	waitUntil(t, time.Second, func() bool {
		return readyA.Load() > 0 && turnA.Load() > 0
	}, "expected leader A to scan")

	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		handlerB.runHarnessTurnMaintenanceLoop(ctxB, 20*time.Millisecond, nil, func(context.Context) error {
			readyB.Add(1)
			return nil
		}, func(context.Context) error {
			turnB.Add(1)
			return nil
		})
	}()

	time.Sleep(80 * time.Millisecond)
	if readyB.Load() != 0 || turnB.Load() != 0 {
		t.Fatalf("expected follower B to skip ticker scans while A holds leader, ready=%d turn=%d", readyB.Load(), turnB.Load())
	}

	serviceB.TriggerHarnessWake()
	serviceB.TriggerHarnessTurnDispatch()
	waitUntil(t, time.Second, func() bool {
		return readyB.Load() == 1 && turnB.Load() == 1
	}, "expected follower B fast-path wakes to run immediately")

	cancelA()
	<-doneA
	waitUntil(t, time.Second, func() bool {
		return readyB.Load() > 1 && turnB.Load() > 1
	}, "expected B to take over after A exits")

	mr.Close()
	beforeReady := readyB.Load()
	beforeTurn := turnB.Load()
	waitUntil(t, time.Second, func() bool {
		return readyB.Load() > beforeReady && turnB.Load() > beforeTurn
	}, "expected B to fall back to local polling when redis closes")

	cancelB()
	<-doneB
}

func TestHarnessToolWorkerMaintenanceOwnsOnlyToolMaintenanceAndFallsBack(t *testing.T) {
	mr, client := newLeaderTestRedis(t)
	logger := slog.New(slog.DiscardHandler)
	ctx := t.Context()

	toolElectorA := harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{OwnerID: "tool-worker-a", TTL: 3 * time.Second})
	toolHandlerA := &Handler{
		service: &Service{harnessMaintenanceLeader: toolElectorA},
		logger:  logger,
	}
	toolHandlerA.runToolWorkerMaintenanceTick(ctx)

	serverElector := harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{OwnerID: "server", TTL: 3 * time.Second})
	if ok, err := serverElector.TryLead(ctx, harnesslease.RoleResumeOutbox); err != nil || !ok {
		t.Fatalf("server should acquire resume_outbox without contention from tool worker, got (%v, %v)", ok, err)
	}
	if ok, err := serverElector.TryLead(ctx, harnesslease.RoleToolExecuteOutbox); err != nil || !ok {
		t.Fatalf("server should acquire tool_execute_outbox without contention from tool worker, got (%v, %v)", ok, err)
	}

	toolElectorB := harnesslease.NewLeaderElector(client, harnesslease.LeaderOptions{OwnerID: "tool-worker-b", TTL: 3 * time.Second})
	toolHandlerB := &Handler{
		service: &Service{harnessMaintenanceLeader: toolElectorB},
		logger:  logger,
	}
	if toolHandlerB.tryLeadHarnessMaintenance(ctx, harnesslease.RoleToolMaintenance) {
		t.Fatal("tool worker B should not lead tool_maintenance while tool worker A holds it")
	}

	toolElectorA.Release(ctx, harnesslease.RoleToolMaintenance)
	if !toolHandlerB.tryLeadHarnessMaintenance(ctx, harnesslease.RoleToolMaintenance) {
		t.Fatal("tool worker B should take over tool_maintenance after tool worker A releases")
	}

	mr.Close()
	if !toolHandlerB.tryLeadHarnessMaintenance(ctx, harnesslease.RoleToolMaintenance) {
		t.Fatal("tool worker should fall back to polling when redis is unavailable")
	}
}
