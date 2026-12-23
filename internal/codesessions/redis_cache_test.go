package codesessions

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func newTestRedisClient(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return mr, client
}

func TestRedisSandboxToolHeartbeatCacheLifecycle(t *testing.T) {
	mr, client := newTestRedisClient(t)
	cache := NewRedisSandboxToolHeartbeatCache(client)
	ctx := context.Background()
	sandboxID := "sbx_1"
	now := time.Now().UTC()
	cache.now = func() time.Time { return now }

	call := db.SandboxToolCall{
		UUID:             "call_1",
		OrganizationUUID: "org_1",
		WorkspaceUUID:    "ws_1",
		CodeSessionUUID:  "cs_1",
		SandboxUUID:      &sandboxID,
		Attempt:          2,
		State:            "running",
		DeadlineAt:       now.Add(60 * time.Second),
	}
	scope := db.SandboxToolCallScope{
		OrganizationUUID: "org_1",
		WorkspaceUUID:    "ws_1",
		SandboxUUID:      sandboxID,
	}

	if _, ok := cache.Get(ctx, scope, "call_1", 2); ok {
		t.Fatalf("expected cache miss before Put")
	}

	cache.Put(ctx, call)
	got, ok := cache.Get(ctx, scope, "call_1", 2)
	if !ok || got.UUID != "call_1" || got.State != "running" {
		t.Fatalf("Get() = (%+v, %t), want hit", got, ok)
	}

	wrongSandbox := scope
	wrongSandbox.SandboxUUID = "sbx_other"
	if _, ok := cache.Get(ctx, wrongSandbox, "call_1", 2); ok {
		t.Fatalf("expected miss for mismatched sandbox")
	}

	cache.Invalidate(ctx, "org_1", "ws_1", "call_1", 2)
	if _, ok := cache.Get(ctx, scope, "call_1", 2); ok {
		t.Fatalf("expected miss after Invalidate")
	}

	cache.Put(ctx, call)
	mr.FastForward(11 * time.Second)
	if _, ok := cache.Get(ctx, scope, "call_1", 2); ok {
		t.Fatalf("expected miss after TTL expiry")
	}

	nearDeadline := call
	nearDeadline.DeadlineAt = now.Add(time.Second)
	cache.Put(ctx, nearDeadline)
	if _, ok := cache.Get(ctx, scope, "call_1", 2); ok {
		t.Fatalf("expected near-deadline call not to be cached")
	}
}

func TestRedisCodeSessionAndSessionMetaCaches(t *testing.T) {
	mr, client := newTestRedisClient(t)
	ctx := context.Background()

	codeCache := NewRedisCodeSessionCache(client)
	code := db.CodeSession{
		UUID:              "cs_1",
		ExternalID:        "cs_ext_1",
		OrganizationUUID:  "org_1",
		WorkspaceUUID:     "ws_1",
		SessionUUID:       "ses_1",
		SessionExternalID: "ses_ext_1",
	}
	codeCache.Put(ctx, code)
	gotCode, ok := codeCache.Get(ctx, "org_1", "ws_1", "cs_1")
	if !ok || gotCode.ExternalID != "cs_ext_1" {
		t.Fatalf("codeCache.Get() = (%+v, %t), want hit", gotCode, ok)
	}
	codeCache.Invalidate(ctx, "org_1", "ws_1", "cs_1")
	if _, ok := codeCache.Get(ctx, "org_1", "ws_1", "cs_1"); ok {
		t.Fatalf("expected miss after codeCache.Invalidate")
	}

	sessionCache := NewRedisSessionMetaCache(client)
	session := db.Session{
		UUID:             "ses_1",
		ExternalID:       "ses_ext_1",
		OrganizationUUID: "org_1",
		WorkspaceUUID:    "ws_1",
		AgentExternalID:  "agent_1",
	}
	sessionCache.Put(ctx, session)
	gotSession, ok := sessionCache.Get(ctx, "ws_1", "ses_1")
	if !ok || gotSession.AgentExternalID != "agent_1" {
		t.Fatalf("sessionCache.Get() = (%+v, %t), want hit", gotSession, ok)
	}
	mr.FastForward(16 * time.Second)
	if _, ok := sessionCache.Get(ctx, "ws_1", "ses_1"); ok {
		t.Fatalf("expected miss after sessionCache TTL")
	}
}
