package e2bruntime

import (
	"sync"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
)

type cachedSandboxHandle struct {
	sandbox   *e2b.Sandbox
	expiresAt time.Time
}

type sandboxHandleCache struct {
	mu        sync.Mutex
	nextToken uint64
	entries   map[string]cachedSandboxHandle
	inflight  map[string]map[uint64]struct{}
}

func (c *sandboxHandleCache) beginConnect(sandboxID string) uint64 {
	c.mu.Lock()
	c.nextToken++
	token := c.nextToken
	if c.inflight == nil {
		c.inflight = make(map[string]map[uint64]struct{})
	}
	if c.inflight[sandboxID] == nil {
		c.inflight[sandboxID] = make(map[uint64]struct{})
	}
	c.inflight[sandboxID][token] = struct{}{}
	c.mu.Unlock()
	return token
}

func (c *sandboxHandleCache) cancelConnect(sandboxID string, token uint64) {
	if token == 0 {
		return
	}
	c.mu.Lock()
	c.removeInflightLocked(sandboxID, token)
	c.mu.Unlock()
}

func (c *sandboxHandleCache) finishConnect(sandboxID string, token uint64, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	tokens := c.inflight[sandboxID]
	_, active := tokens[token]
	c.removeInflightLocked(sandboxID, token)
	if !active || sandboxID == "" || sandbox == nil || ttl <= 0 {
		return false
	}
	c.putLocked(sandboxID, sandbox, ttl, now)
	return true
}

func (c *sandboxHandleCache) removeInflightLocked(sandboxID string, token uint64) {
	tokens := c.inflight[sandboxID]
	if tokens == nil {
		return
	}
	delete(tokens, token)
	if len(tokens) == 0 {
		delete(c.inflight, sandboxID)
	}
}

func (c *sandboxHandleCache) get(sandboxID string, now time.Time) (*e2b.Sandbox, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sandboxID]
	if !ok || !entry.expiresAt.After(now) {
		delete(c.entries, sandboxID)
		return nil, false
	}
	return entry.sandbox, true
}

func (c *sandboxHandleCache) put(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) {
	if sandboxID == "" || sandbox == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(sandboxID, sandbox, ttl, now)
}

func (c *sandboxHandleCache) refresh(sandboxID string, expected *e2b.Sandbox, ttl time.Duration, now time.Time) bool {
	if sandboxID == "" || expected == nil || ttl <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sandboxID]
	if !ok || entry.sandbox != expected {
		return false
	}
	c.entries[sandboxID] = cachedSandboxHandle{sandbox: expected, expiresAt: now.Add(ttl)}
	return true
}

func (c *sandboxHandleCache) putLocked(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) {
	if c.entries == nil {
		c.entries = make(map[string]cachedSandboxHandle)
	}
	for id, item := range c.entries {
		if !item.expiresAt.After(now) {
			delete(c.entries, id)
		}
	}
	c.entries[sandboxID] = cachedSandboxHandle{sandbox: sandbox, expiresAt: now.Add(ttl)}
}

func (c *sandboxHandleCache) evict(sandboxID string) {
	c.mu.Lock()
	delete(c.entries, sandboxID)
	delete(c.inflight, sandboxID)
	c.mu.Unlock()
}
