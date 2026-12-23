package codesessions

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	redisSandboxToolHeartbeatPrefix = "oma:sandbox_tool:hb:"
	redisSandboxToolHeartbeatTTL    = 10 * time.Second
	redisSandboxToolDeadlineMargin  = 2 * time.Second
	redisCodeSessionCachePrefix     = "oma:code_session:v1:"
	redisCodeSessionCacheTTL        = 30 * time.Second
	redisSessionMetaCachePrefix     = "oma:session_meta:v1:"
	redisSessionMetaCacheTTL        = 15 * time.Second
	redisCacheIOTimeout             = 200 * time.Millisecond
)

type SandboxToolHeartbeatCache interface {
	Get(ctx context.Context, scope db.SandboxToolCallScope, callUUID string, attempt int) (db.SandboxToolCall, bool)
	Put(ctx context.Context, call db.SandboxToolCall)
	Invalidate(ctx context.Context, orgUUID, workspaceUUID, callUUID string, attempt int)
}

type CodeSessionCache interface {
	Get(ctx context.Context, orgUUID, workspaceUUID, codeSessionUUID string) (db.CodeSession, bool)
	Put(ctx context.Context, code db.CodeSession)
	Invalidate(ctx context.Context, orgUUID, workspaceUUID, codeSessionUUID string)
}

type SessionMetaCache interface {
	Get(ctx context.Context, workspaceUUID, sessionUUID string) (db.Session, bool)
	Put(ctx context.Context, session db.Session)
	Invalidate(ctx context.Context, workspaceUUID, sessionUUID string)
}

type RedisSandboxToolHeartbeatCache struct {
	client *redis.Client
	ttl    time.Duration
	now    func() time.Time
}

func NewRedisSandboxToolHeartbeatCache(client *redis.Client) *RedisSandboxToolHeartbeatCache {
	if client == nil {
		return nil
	}
	return &RedisSandboxToolHeartbeatCache{
		client: client,
		ttl:    redisSandboxToolHeartbeatTTL,
		now:    time.Now,
	}
}

func sandboxToolHeartbeatKey(orgUUID, workspaceUUID, callUUID string, attempt int) string {
	return fmt.Sprintf("%s%s:%s:%s:%d", redisSandboxToolHeartbeatPrefix, orgUUID, workspaceUUID, callUUID, attempt)
}

func (c *RedisSandboxToolHeartbeatCache) Get(ctx context.Context, scope db.SandboxToolCallScope, callUUID string, attempt int) (db.SandboxToolCall, bool) {
	if c == nil || c.client == nil || scope.SandboxUUID == "" || callUUID == "" || attempt < 1 {
		return db.SandboxToolCall{}, false
	}
	readCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	raw, err := c.client.Get(readCtx, sandboxToolHeartbeatKey(scope.OrganizationUUID, scope.WorkspaceUUID, callUUID, attempt)).Bytes()
	if err != nil || len(raw) == 0 {
		return db.SandboxToolCall{}, false
	}
	var call db.SandboxToolCall
	if err := json.Unmarshal(raw, &call); err != nil {
		return db.SandboxToolCall{}, false
	}
	if call.State != "running" || call.Attempt != attempt || call.SandboxUUID == nil || *call.SandboxUUID != scope.SandboxUUID {
		return db.SandboxToolCall{}, false
	}
	now := c.now().UTC()
	if !call.DeadlineAt.After(now.Add(redisSandboxToolDeadlineMargin)) {
		return db.SandboxToolCall{}, false
	}
	return call, true
}

func (c *RedisSandboxToolHeartbeatCache) Put(ctx context.Context, call db.SandboxToolCall) {
	if c == nil || c.client == nil || call.UUID == "" || call.Attempt < 1 || call.State != "running" || call.SandboxUUID == nil {
		return
	}
	remaining := call.DeadlineAt.Sub(c.now().UTC()) - redisSandboxToolDeadlineMargin
	if remaining <= 0 {
		return
	}
	ttl := min(c.ttl, remaining)
	raw, err := json.Marshal(call)
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Set(writeCtx, sandboxToolHeartbeatKey(call.OrganizationUUID, call.WorkspaceUUID, call.UUID, call.Attempt), raw, ttl).Err()
}

func (c *RedisSandboxToolHeartbeatCache) Invalidate(ctx context.Context, orgUUID, workspaceUUID, callUUID string, attempt int) {
	if c == nil || c.client == nil || callUUID == "" || attempt < 1 {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Del(writeCtx, sandboxToolHeartbeatKey(orgUUID, workspaceUUID, callUUID, attempt)).Err()
}

type RedisCodeSessionCache struct {
	client *redis.Client
	ttl    time.Duration
}

func NewRedisCodeSessionCache(client *redis.Client) *RedisCodeSessionCache {
	if client == nil {
		return nil
	}
	return &RedisCodeSessionCache{
		client: client,
		ttl:    redisCodeSessionCacheTTL,
	}
}

func codeSessionCacheKey(orgUUID, workspaceUUID, codeSessionUUID string) string {
	return redisCodeSessionCachePrefix + orgUUID + ":" + workspaceUUID + ":" + codeSessionUUID
}

func (c *RedisCodeSessionCache) Get(ctx context.Context, orgUUID, workspaceUUID, codeSessionUUID string) (db.CodeSession, bool) {
	if c == nil || c.client == nil || orgUUID == "" || workspaceUUID == "" || codeSessionUUID == "" {
		return db.CodeSession{}, false
	}
	readCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	raw, err := c.client.Get(readCtx, codeSessionCacheKey(orgUUID, workspaceUUID, codeSessionUUID)).Bytes()
	if err != nil || len(raw) == 0 {
		return db.CodeSession{}, false
	}
	var code db.CodeSession
	if err := json.Unmarshal(raw, &code); err != nil || code.UUID != codeSessionUUID {
		return db.CodeSession{}, false
	}
	return code, true
}

func (c *RedisCodeSessionCache) Put(ctx context.Context, code db.CodeSession) {
	if c == nil || c.client == nil || code.UUID == "" || code.OrganizationUUID == "" || code.WorkspaceUUID == "" {
		return
	}
	raw, err := json.Marshal(code)
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Set(writeCtx, codeSessionCacheKey(code.OrganizationUUID, code.WorkspaceUUID, code.UUID), raw, c.ttl).Err()
}

func (c *RedisCodeSessionCache) Invalidate(ctx context.Context, orgUUID, workspaceUUID, codeSessionUUID string) {
	if c == nil || c.client == nil || orgUUID == "" || workspaceUUID == "" || codeSessionUUID == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Del(writeCtx, codeSessionCacheKey(orgUUID, workspaceUUID, codeSessionUUID)).Err()
}

type RedisSessionMetaCache struct {
	client *redis.Client
	ttl    time.Duration
}

func NewRedisSessionMetaCache(client *redis.Client) *RedisSessionMetaCache {
	if client == nil {
		return nil
	}
	return &RedisSessionMetaCache{
		client: client,
		ttl:    redisSessionMetaCacheTTL,
	}
}

func sessionMetaCacheKey(workspaceUUID, sessionUUID string) string {
	return redisSessionMetaCachePrefix + workspaceUUID + ":" + sessionUUID
}

func (c *RedisSessionMetaCache) Get(ctx context.Context, workspaceUUID, sessionUUID string) (db.Session, bool) {
	if c == nil || c.client == nil || workspaceUUID == "" || sessionUUID == "" {
		return db.Session{}, false
	}
	readCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	raw, err := c.client.Get(readCtx, sessionMetaCacheKey(workspaceUUID, sessionUUID)).Bytes()
	if err != nil || len(raw) == 0 {
		return db.Session{}, false
	}
	var session db.Session
	if err := json.Unmarshal(raw, &session); err != nil || session.UUID != sessionUUID {
		return db.Session{}, false
	}
	return session, true
}

func (c *RedisSessionMetaCache) Put(ctx context.Context, session db.Session) {
	if c == nil || c.client == nil || session.UUID == "" || session.WorkspaceUUID == "" {
		return
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Set(writeCtx, sessionMetaCacheKey(session.WorkspaceUUID, session.UUID), raw, c.ttl).Err()
}

func (c *RedisSessionMetaCache) Invalidate(ctx context.Context, workspaceUUID, sessionUUID string) {
	if c == nil || c.client == nil || workspaceUUID == "" || sessionUUID == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, redisCacheIOTimeout)
	defer cancel()
	_ = c.client.Del(writeCtx, sessionMetaCacheKey(workspaceUUID, sessionUUID)).Err()
}
