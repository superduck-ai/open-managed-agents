package auth

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	keyLastUsedAPIPrefix       = "oma:key:last_used:api:"
	keyLastUsedEnvPrefix       = "oma:key:last_used:env:"
	keyLastUsedTTL             = 30 * 24 * time.Hour
	keyLastUsedThrottleWindow  = time.Second
	keyLastUsedThrottleMaxSize = 4096
	keyLastUsedIOTimeout       = 200 * time.Millisecond
)

type KeyLastUsedStore interface {
	TouchAPIKey(ctx context.Context, keyUUID string, at time.Time)
	TouchEnvironmentKey(ctx context.Context, keyUUID string, at time.Time)
	GetAPIKeysLastUsed(ctx context.Context, keyUUIDs []string) (map[string]time.Time, error)
}

type RedisKeyLastUsedStore struct {
	client   *redis.Client
	ttl      time.Duration
	throttle time.Duration
	mu       sync.Mutex
	recent   map[string]time.Time
}

func NewRedisKeyLastUsedStore(client *redis.Client) *RedisKeyLastUsedStore {
	if client == nil {
		return nil
	}
	return &RedisKeyLastUsedStore{
		client:   client,
		ttl:      keyLastUsedTTL,
		throttle: keyLastUsedThrottleWindow,
		recent:   make(map[string]time.Time),
	}
}

func (s *RedisKeyLastUsedStore) TouchAPIKey(ctx context.Context, keyUUID string, at time.Time) {
	s.touch(ctx, keyLastUsedAPIPrefix, keyUUID, at)
}

func (s *RedisKeyLastUsedStore) TouchEnvironmentKey(ctx context.Context, keyUUID string, at time.Time) {
	s.touch(ctx, keyLastUsedEnvPrefix, keyUUID, at)
}

func (s *RedisKeyLastUsedStore) touch(ctx context.Context, prefix, keyUUID string, at time.Time) {
	if s == nil || s.client == nil || keyUUID == "" {
		return
	}
	now := at.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	redisKey := prefix + keyUUID
	if !s.shouldWrite(redisKey, now) {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, keyLastUsedIOTimeout)
	defer cancel()
	_ = s.client.Set(writeCtx, redisKey, strconv.FormatInt(now.UnixNano(), 10), s.ttl).Err()
}

func (s *RedisKeyLastUsedStore) shouldWrite(redisKey string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.recent[redisKey]; ok && now.Sub(prev) < s.throttle {
		return false
	}
	if len(s.recent) >= keyLastUsedThrottleMaxSize {
		clear(s.recent)
	}
	s.recent[redisKey] = now
	return true
}

func (s *RedisKeyLastUsedStore) GetAPIKeysLastUsed(ctx context.Context, keyUUIDs []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	if s == nil || s.client == nil || len(keyUUIDs) == 0 {
		return out, nil
	}
	redisKeys := make([]string, 0, len(keyUUIDs))
	validUUIDs := make([]string, 0, len(keyUUIDs))
	for _, id := range keyUUIDs {
		if id == "" {
			continue
		}
		redisKeys = append(redisKeys, keyLastUsedAPIPrefix+id)
		validUUIDs = append(validUUIDs, id)
	}
	if len(redisKeys) == 0 {
		return out, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, keyLastUsedIOTimeout)
	defer cancel()
	values, err := s.client.MGet(readCtx, redisKeys...).Result()
	if err != nil {
		return out, err
	}
	for i, raw := range values {
		if i >= len(validUUIDs) || raw == nil {
			continue
		}
		text, ok := raw.(string)
		if !ok {
			continue
		}
		nanos, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil || nanos <= 0 {
			continue
		}
		out[validUUIDs[i]] = time.Unix(0, nanos).UTC()
	}
	return out, nil
}
