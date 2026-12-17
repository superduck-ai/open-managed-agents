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
	mu      sync.Mutex
	entries map[string]cachedSandboxHandle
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
	c.mu.Unlock()
}
