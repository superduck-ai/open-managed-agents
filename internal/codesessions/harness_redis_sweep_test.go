package codesessions

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
)

func TestRedisSweeperSkipsWhenNotLeaderAndCleansInvalidMembers(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	holder := harnesslease.NewSweeper(client, harnesslease.SweeperOptions{
		Key:       "test:sweep:leases",
		LeaderKey: "test:sweep:leader",
		LeaderID:  "holder",
		LeaderTTL: 5 * time.Second,
	})
	follower := harnesslease.NewSweeper(client, harnesslease.SweeperOptions{
		Key:       "test:sweep:leases",
		LeaderKey: "test:sweep:leader",
		LeaderID:  "follower",
		LeaderTTL: 5 * time.Second,
	})

	isLeader, err := holder.AcquireOrRenewLeader(context.Background())
	if err != nil || !isLeader {
		t.Fatalf("holder leader = %v, err = %v", isLeader, err)
	}
	if err := client.ZAdd(context.Background(), "test:sweep:leases", redis.Z{
		Score:  float64(time.Now().Add(-time.Second).UnixMilli()),
		Member: "bad-member",
	}).Err(); err != nil {
		t.Fatalf("seed invalid member: %v", err)
	}

	h := &Handler{service: &Service{db: &db.DB{}}}
	lastOrphan := time.Now()
	called := false
	h.runRedisSweepTick(context.Background(), follower, &lastOrphan, func() { called = true })
	if called {
		t.Fatal("follower should not trigger onRecovered")
	}
	count, err := client.ZCard(context.Background(), "test:sweep:leases").Result()
	if err != nil || count != 1 {
		t.Fatalf("follower should not sweep invalid member, count=%d err=%v", count, err)
	}

	h.runRedisSweepTick(context.Background(), holder, &lastOrphan, func() { called = true })
	if count, err = client.ZCard(context.Background(), "test:sweep:leases").Result(); err != nil || count != 0 {
		t.Fatalf("holder should remove invalid member, count=%d err=%v", count, err)
	}
}
