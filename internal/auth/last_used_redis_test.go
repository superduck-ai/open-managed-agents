package auth

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisKeyLastUsedStore(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	store := NewRedisKeyLastUsedStore(client)
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	store.TouchAPIKey(t.Context(), "api-key-1", base)
	store.TouchAPIKey(t.Context(), "api-key-1", base.Add(200*time.Millisecond))
	store.TouchEnvironmentKey(t.Context(), "env-key-1", base)

	got, err := store.GetAPIKeysLastUsed(t.Context(), []string{"api-key-1", "api-key-missing", ""})
	if err != nil {
		t.Fatalf("GetAPIKeysLastUsed: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1", len(got))
	}
	if !got["api-key-1"].Equal(base) {
		t.Fatalf("api-key-1 = %v, want throttled %v", got["api-key-1"], base)
	}

	later := base.Add(2 * time.Second)
	store.TouchAPIKey(t.Context(), "api-key-1", later)
	got, err = store.GetAPIKeysLastUsed(t.Context(), []string{"api-key-1"})
	if err != nil {
		t.Fatalf("GetAPIKeysLastUsed after throttle: %v", err)
	}
	if !got["api-key-1"].Equal(later) {
		t.Fatalf("api-key-1 = %v, want %v", got["api-key-1"], later)
	}

	if !mr.Exists(keyLastUsedEnvPrefix + "env-key-1") {
		t.Fatalf("expected env key last_used_at to be stored in redis")
	}
	if ttl := mr.TTL(keyLastUsedAPIPrefix + "api-key-1"); ttl <= 0 {
		t.Fatalf("expected positive TTL, got %v", ttl)
	}
}

func TestRedisKeyLastUsedStoreNilAndDegraded(t *testing.T) {
	var nilStore *RedisKeyLastUsedStore
	nilStore.TouchAPIKey(context.Background(), "k1", time.Now())
	nilStore.TouchEnvironmentKey(context.Background(), "e1", time.Now())
	got, err := nilStore.GetAPIKeysLastUsed(context.Background(), []string{"k1"})
	if err != nil || len(got) != 0 {
		t.Fatalf("nil store returned got=%v err=%v", got, err)
	}

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()
	store := NewRedisKeyLastUsedStore(client)
	mr.Close()

	store.TouchAPIKey(context.Background(), "k1", time.Now())
	got, err = store.GetAPIKeysLastUsed(context.Background(), []string{"k1"})
	if err == nil || len(got) != 0 {
		t.Fatalf("expected error on closed redis, got=%v err=%v", got, err)
	}
}
