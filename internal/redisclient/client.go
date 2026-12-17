package redisclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"
)

func New(redisURL string) (*redis.Client, error) {
	if strings.TrimSpace(redisURL) == "" {
		return nil, errors.New("redis.url is required")
	}
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis.url: %w", err)
	}
	// Honor caller deadlines, including the bounded observational Tunnel reads/writes.
	options.ContextTimeoutEnabled = true
	return redis.NewClient(options), nil
}

func Open(ctx context.Context, redisURL string) (*redis.Client, error) {
	client, err := New(redisURL)
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("connect redis: %w", err)
	}
	return client, nil
}
