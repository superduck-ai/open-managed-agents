package main

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func TestWorkerRedisRejectsConfigurationAndCancellation(t *testing.T) {
	server := miniredis.RunT(t)
	server.RequireAuth("correct")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx       context.Context
		url, want string
	}{
		{t.Context(), "", "required"},
		{t.Context(), "http://localhost", "parse redis.url"},
		{t.Context(), "redis://:bad@" + server.Addr() + "?max_retries=-1", "WRONGPASS"},
		{ctx, "redis://" + server.Addr(), "context canceled"},
	} {
		c, err := openWorkerRedis(tc.ctx, tc.url, slog.New(slog.DiscardHandler))
		if c != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected %q, got %v", tc.want, err)
		}
	}
}

func TestWorkerRedisUnresponsiveStartup(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client, err := openWorkerRedis(ctx, "redis://"+listener.Addr().String(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if ctx.Err() != nil {
		t.Fatal("startup waited for parent deadline")
	}
}

func TestWorkerRedisReconnectsAfterOfflineStartup(t *testing.T) {
	server := miniredis.RunT(t)
	url := "redis://" + server.Addr() + "?max_retries=-1"
	server.Close()
	client, err := openWorkerRedis(t.Context(), url, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = server.Restart(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		if err = client.Ping(ctx).Err(); err == nil {
			return
		}
		if ctx.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
