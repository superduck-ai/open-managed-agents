package harnesslease

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return mr, client
}

func TestMemberRoundTripAndValidation(t *testing.T) {
	spec := Spec{
		WorkspaceUUID: "ws-1",
		SessionUUID:   "sess-1",
		ThreadUUID:    "",
		TurnUUID:      "turn-1",
		TokenHash:     "hash-1",
	}
	encoded, err := spec.EncodeMember()
	if err != nil {
		t.Fatalf("encode member: %v", err)
	}
	parsed, err := ParseMember(encoded)
	if err != nil {
		t.Fatalf("parse member: %v", err)
	}
	if parsed.ThreadUUID != spec.SessionUUID {
		t.Fatalf("thread = %q, want %q", parsed.ThreadUUID, spec.SessionUUID)
	}
	if parsed.WorkspaceUUID != "ws-1" || parsed.TurnUUID != "turn-1" || parsed.TokenHash != "hash-1" {
		t.Fatalf("unexpected parsed spec: %+v", parsed)
	}
	if _, err := (Spec{WorkspaceUUID: "ws|bad", SessionUUID: "s", ThreadUUID: "t", TurnUUID: "u", TokenHash: "h"}).EncodeMember(); !errors.Is(err, ErrInvalidMember) {
		t.Fatalf("expected ErrInvalidMember for separator, got %v", err)
	}
	if _, err := ParseMember("a|b|c"); !errors.Is(err, ErrInvalidMember) {
		t.Fatalf("expected ErrInvalidMember for short member, got %v", err)
	}
	if _, err := ParseMember("a|b||d|e"); !errors.Is(err, ErrInvalidMember) {
		t.Fatalf("expected ErrInvalidMember for empty field, got %v", err)
	}
}

func TestTrackerAcquireRenewReleaseAndEvict(t *testing.T) {
	_, client := newTestRedis(t)
	tracker := NewTracker(client, TrackerOptions{
		Key:           "test:leases",
		TTL:           4 * time.Second,
		RenewInterval: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	specA := Spec{WorkspaceUUID: "w", SessionUUID: "s1", ThreadUUID: "s1", TurnUUID: "t1", TokenHash: "h1"}
	specB := Spec{WorkspaceUUID: "w", SessionUUID: "s2", ThreadUUID: "s2", TurnUUID: "t2", TokenHash: "h2"}
	handleA, err := tracker.Acquire(ctx, specA)
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	handleB, err := tracker.Acquire(ctx, specB)
	if err != nil {
		t.Fatalf("acquire B: %v", err)
	}
	defer handleA.Release()
	defer handleB.Release()

	memberA, _ := specA.EncodeMember()
	memberB, _ := specB.EncodeMember()
	scoreBefore, err := client.ZScore(ctx, "test:leases", memberA).Result()
	if err != nil {
		t.Fatalf("zscore A before: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	tracker.renewOnce(ctx)
	scoreAfter, err := client.ZScore(ctx, "test:leases", memberA).Result()
	if err != nil {
		t.Fatalf("zscore A after: %v", err)
	}
	if scoreAfter <= scoreBefore {
		t.Fatalf("expected renewed score > %f, got %f", scoreBefore, scoreAfter)
	}
	if handleA.Context().Err() != nil || handleB.Context().Err() != nil {
		t.Fatal("expected handles to remain active after renewal")
	}

	if err := client.ZRem(ctx, "test:leases", memberB).Err(); err != nil {
		t.Fatalf("evict B: %v", err)
	}
	tracker.renewOnce(ctx)
	if handleB.Context().Err() == nil {
		t.Fatal("expected evicted handle B context to be cancelled")
	}
	if handleA.Context().Err() != nil {
		t.Fatal("expected non-evicted handle A to remain active")
	}
	if _, err := client.ZScore(ctx, "test:leases", memberB).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("expected evicted B not to be resurrected, got err=%v", err)
	}

	handleA.Release()
	handleA.Release()
	if _, err := client.ZScore(ctx, "test:leases", memberA).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("expected released A removed from zset, got err=%v", err)
	}
}

func TestTrackerToleratesTransientErrorsThenCancels(t *testing.T) {
	mr, client := newTestRedis(t)
	tracker := NewTracker(client, TrackerOptions{
		Key:           "test:leases",
		TTL:           9 * time.Second,
		RenewInterval: 3 * time.Second,
		IOTimeout:     200 * time.Millisecond,
	})
	spec := Spec{WorkspaceUUID: "w", SessionUUID: "s", ThreadUUID: "s", TurnUUID: "t", TokenHash: "h"}
	handle, err := tracker.Acquire(context.Background(), spec)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer handle.Release()
	mr.Close()

	tracker.renewOnce(context.Background())
	if handle.Context().Err() != nil {
		t.Fatal("expected handle to tolerate first transient renewal failure")
	}
	tracker.renewOnce(context.Background())
	if handle.Context().Err() == nil {
		t.Fatal("expected handle to cancel after reaching maxFailures")
	}
}

func TestSweeperLeaderSweepAndCheckAlive(t *testing.T) {
	_, client := newTestRedis(t)
	ctx := context.Background()
	sweeperA := NewSweeper(client, SweeperOptions{
		Key:       "test:leases",
		LeaderKey: "test:leader",
		LeaderID:  "a",
		LeaderTTL: 5 * time.Second,
	})
	sweeperB := NewSweeper(client, SweeperOptions{
		Key:       "test:leases",
		LeaderKey: "test:leader",
		LeaderID:  "b",
		LeaderTTL: 5 * time.Second,
	})

	leaderA, err := sweeperA.AcquireOrRenewLeader(ctx)
	if err != nil || !leaderA {
		t.Fatalf("sweeperA leader = %v, err = %v", leaderA, err)
	}
	leaderB, err := sweeperB.AcquireOrRenewLeader(ctx)
	if err != nil || leaderB {
		t.Fatalf("sweeperB should not acquire while A holds: %v, err = %v", leaderB, err)
	}
	leaderA, err = sweeperA.AcquireOrRenewLeader(ctx)
	if err != nil || !leaderA {
		t.Fatalf("sweeperA renew = %v, err = %v", leaderA, err)
	}
	sweeperA.ReleaseLeader(ctx)
	leaderB, err = sweeperB.AcquireOrRenewLeader(ctx)
	if err != nil || !leaderB {
		t.Fatalf("sweeperB should acquire after A releases: %v, err = %v", leaderB, err)
	}

	expiredSpec := Spec{WorkspaceUUID: "w", SessionUUID: "s1", ThreadUUID: "s1", TurnUUID: "t1", TokenHash: "h1"}
	liveSpec := Spec{WorkspaceUUID: "w", SessionUUID: "s2", ThreadUUID: "s2", TurnUUID: "t2", TokenHash: "h2"}
	missingSpec := Spec{WorkspaceUUID: "w", SessionUUID: "s3", ThreadUUID: "s3", TurnUUID: "t3", TokenHash: "h3"}
	expiredMember, _ := expiredSpec.EncodeMember()
	liveMember, _ := liveSpec.EncodeMember()
	missingMember, _ := missingSpec.EncodeMember()
	if err := client.ZAdd(ctx, "test:leases",
		redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: expiredMember},
		redis.Z{Score: float64(time.Now().Add(time.Minute).UnixMilli()), Member: liveMember},
		redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "malformed"},
	).Err(); err != nil {
		t.Fatalf("seed zset: %v", err)
	}

	specs, invalid, err := sweeperB.SweepExpired(ctx, 10)
	if err != nil {
		t.Fatalf("sweep expired: %v", err)
	}
	if len(specs) != 1 || specs[0] != expiredSpec {
		t.Fatalf("unexpected expired specs: %+v", specs)
	}
	if len(invalid) != 1 || invalid[0] != "malformed" {
		t.Fatalf("unexpected invalid members: %+v", invalid)
	}
	alive, err := sweeperB.CheckAlive(ctx, []Spec{expiredSpec, liveSpec, missingSpec})
	if err != nil {
		t.Fatalf("check alive: %v", err)
	}
	if !alive[expiredMember] || !alive[liveMember] || alive[missingMember] {
		t.Fatalf("unexpected alive map: %+v", alive)
	}
	if err := sweeperB.RemoveSpec(ctx, expiredSpec); err != nil {
		t.Fatalf("remove expired spec: %v", err)
	}
	if err := sweeperB.Remove(ctx, "malformed"); err != nil {
		t.Fatalf("remove malformed: %v", err)
	}
}
