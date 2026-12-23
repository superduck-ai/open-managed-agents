package harnessworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
)

func TestWatchRedisLeaseEvictionCancelsContext(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	tracker := harnesslease.NewTracker(client, harnesslease.TrackerOptions{
		Key:           "test:worker:leases",
		TTL:           5 * time.Second,
		RenewInterval: 25 * time.Millisecond,
	})
	trackCtx, stopTrack := context.WithCancel(context.Background())
	trackDone := make(chan struct{})
	go func() {
		defer close(trackDone)
		tracker.Run(trackCtx)
	}()
	defer func() {
		stopTrack()
		<-trackDone
	}()

	spec := harnesslease.Spec{
		WorkspaceUUID: "ws-1",
		SessionUUID:   "sess-1",
		ThreadUUID:    "sess-1",
		TurnUUID:      "turn-1",
		TokenHash:     "hash-1",
	}
	handle, err := tracker.Acquire(context.Background(), spec)
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	defer handle.Release()

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	worker := &Worker{}
	done := make(chan error, 1)
	go worker.watchRedisLease(runCtx, cancelRun, spec.TurnUUID, handle.Context(), nil, done)

	member, _ := spec.EncodeMember()
	if err := client.ZRem(context.Background(), "test:worker:leases", member).Err(); err != nil {
		t.Fatalf("evict member: %v", err)
	}

	select {
	case watchErr := <-done:
		if !errors.Is(watchErr, db.ErrWorkerEpochMismatch) {
			t.Fatalf("watch error = %v, want ErrWorkerEpochMismatch", watchErr)
		}
		if runCtx.Err() == nil {
			t.Fatal("expected runCtx cancelled after Redis eviction")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Redis lease eviction to cancel runCtx")
	}
}

type failingProgressMessage struct {
	jetstream.Msg
	err error
}

func (m *failingProgressMessage) InProgress() error {
	return m.err
}

func TestWatchRedisLeaseReturnsOnNormalCancel(t *testing.T) {
	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	defer leaseCancel()
	runCtx, cancelRun := context.WithCancel(context.Background())
	worker := &Worker{}
	done := make(chan error, 1)
	go worker.watchRedisLease(runCtx, cancelRun, "turn-2", leaseCtx, &failingProgressMessage{}, done)
	cancelRun()
	select {
	case watchErr := <-done:
		if watchErr != nil {
			t.Fatalf("expected nil error on normal cancel, got %v", watchErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watchRedisLease exit")
	}
}
