package portgateway

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

const wakeLeaseKeyPrefix = "oma:session_port:wake:"

type WakeCoordinator interface {
	TryAcquire(ctx context.Context, sandboxID, holder string, ttl time.Duration) (bool, error)
	Renew(ctx context.Context, sandboxID, holder string, ttl time.Duration) (bool, error)
	Release(ctx context.Context, sandboxID, holder string) error
}

type RedisWakeCoordinator struct {
	client *redis.Client
}

func NewRedisWakeCoordinator(client *redis.Client) *RedisWakeCoordinator {
	if client == nil {
		return nil
	}
	return &RedisWakeCoordinator{client: client}
}

var renewWakeLeaseScript = redis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) end return 0`)

var releaseWakeLeaseScript = redis.NewScript(`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end return 0`)

func wakeLeaseKey(sandboxID string) string {
	return wakeLeaseKeyPrefix + sandboxID
}

func (c *RedisWakeCoordinator) TryAcquire(ctx context.Context, sandboxID, holder string, ttl time.Duration) (bool, error) {
	return c.client.SetNX(ctx, wakeLeaseKey(sandboxID), holder, ttl).Result()
}

func (c *RedisWakeCoordinator) Renew(ctx context.Context, sandboxID, holder string, ttl time.Duration) (bool, error) {
	return renewWakeLeaseScript.Run(ctx, c.client, []string{wakeLeaseKey(sandboxID)}, holder, ttl.Milliseconds()).Bool()
}

func (c *RedisWakeCoordinator) Release(ctx context.Context, sandboxID, holder string) error {
	return releaseWakeLeaseScript.Run(ctx, c.client, []string{wakeLeaseKey(sandboxID)}, holder).Err()
}
