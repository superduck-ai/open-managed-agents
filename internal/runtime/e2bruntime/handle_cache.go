package e2bruntime

import (
	"container/list"
	"sync"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
)

const defaultMaxCachedHandles = 4096

type cachedSandboxHandle struct {
	sandboxID string
	sandbox   *e2b.Sandbox
	expiresAt time.Time
}

type sandboxHandleCache struct {
	mu         sync.Mutex
	maxEntries int
	nextToken  uint64
	entries    map[string]*list.Element
	order      list.List
	inflight   map[string]map[uint64]struct{}
}

func (c *sandboxHandleCache) limitLocked() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultMaxCachedHandles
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

func (c *sandboxHandleCache) removeElemLocked(elem *list.Element) {
	entry := elem.Value.(cachedSandboxHandle)
	delete(c.entries, entry.sandboxID)
	c.order.Remove(elem)
}

func (c *sandboxHandleCache) pruneExpiredTailLocked(now time.Time) {
	for tail := c.order.Back(); tail != nil; tail = c.order.Back() {
		entry := tail.Value.(cachedSandboxHandle)
		if entry.expiresAt.After(now) {
			return
		}
		c.removeElemLocked(tail)
	}
}

func (c *sandboxHandleCache) get(sandboxID string, now time.Time) (*e2b.Sandbox, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredTailLocked(now)
	elem, ok := c.entries[sandboxID]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if !entry.expiresAt.After(now) {
		c.removeElemLocked(elem)
		return nil, false
	}
	c.order.MoveToFront(elem)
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
	elem, ok := c.entries[sandboxID]
	if !ok {
		c.pruneExpiredTailLocked(now)
		return false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if entry.sandbox != expected {
		c.pruneExpiredTailLocked(now)
		return false
	}
	entry.expiresAt = now.Add(ttl)
	elem.Value = entry
	c.order.MoveToFront(elem)
	c.pruneExpiredTailLocked(now)
	return true
}

func (c *sandboxHandleCache) putLocked(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) {
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	c.pruneExpiredTailLocked(now)
	entry := cachedSandboxHandle{
		sandboxID: sandboxID,
		sandbox:   sandbox,
		expiresAt: now.Add(ttl),
	}
	if elem, ok := c.entries[sandboxID]; ok {
		elem.Value = entry
		c.order.MoveToFront(elem)
		return
	}
	limit := c.limitLocked()
	for len(c.entries) >= limit {
		tail := c.order.Back()
		if tail == nil {
			break
		}
		c.removeElemLocked(tail)
	}
	c.entries[sandboxID] = c.order.PushFront(entry)
}

func (c *sandboxHandleCache) evictHandle(sandboxID string, expected *e2b.Sandbox) bool {
	if sandboxID == "" || expected == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[sandboxID]
	if !ok {
		return false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if entry.sandbox != expected {
		return false
	}
	c.removeElemLocked(elem)
	return true
}

func (c *sandboxHandleCache) evict(sandboxID string) {
	c.mu.Lock()
	if elem, ok := c.entries[sandboxID]; ok {
		c.removeElemLocked(elem)
	}
	delete(c.inflight, sandboxID)
	c.mu.Unlock()
}
