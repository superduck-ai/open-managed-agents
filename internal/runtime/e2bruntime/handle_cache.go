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

type lifecycleEpochEntry struct {
	sandboxID string
	epoch     uint64
}

type sandboxHandleCache struct {
	mu           sync.Mutex
	maxEntries   int
	nextToken    uint64
	globalEpoch  uint64
	evictedFloor uint64
	entries      map[string]*list.Element
	order        list.List
	inflight     map[string]map[uint64]struct{}
	epochs       map[string]*list.Element
	epochOrder   list.List
}

func (c *sandboxHandleCache) limitLocked() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultMaxCachedHandles
}

func (c *sandboxHandleCache) currentEpochLocked(sandboxID string) uint64 {
	if elem, ok := c.epochs[sandboxID]; ok {
		return elem.Value.(lifecycleEpochEntry).epoch
	}
	return c.evictedFloor
}

func (c *sandboxHandleCache) bumpEpochLocked(sandboxID string) uint64 {
	if sandboxID == "" {
		return c.globalEpoch
	}
	c.globalEpoch++
	nextEpoch := c.globalEpoch
	if c.epochs == nil {
		c.epochs = make(map[string]*list.Element)
	}
	entry := lifecycleEpochEntry{sandboxID: sandboxID, epoch: nextEpoch}
	if elem, ok := c.epochs[sandboxID]; ok {
		elem.Value = entry
		c.epochOrder.MoveToFront(elem)
		return nextEpoch
	}
	limit := c.limitLocked()
	for len(c.epochs) >= limit {
		tail := c.epochOrder.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(lifecycleEpochEntry)
		if evicted.epoch > c.evictedFloor {
			c.evictedFloor = evicted.epoch
		}
		delete(c.epochs, evicted.sandboxID)
		c.epochOrder.Remove(tail)
	}
	c.epochs[sandboxID] = c.epochOrder.PushFront(entry)
	return nextEpoch
}

func (c *sandboxHandleCache) matchesEpoch(sandboxID string, expectedEpoch uint64) bool {
	c.mu.Lock()
	matched := c.currentEpochLocked(sandboxID) == expectedEpoch
	c.mu.Unlock()
	return matched
}

func (c *sandboxHandleCache) registerInflightLocked(sandboxID string) uint64 {
	c.nextToken++
	token := c.nextToken
	if c.inflight == nil {
		c.inflight = make(map[string]map[uint64]struct{})
	}
	if c.inflight[sandboxID] == nil {
		c.inflight[sandboxID] = make(map[uint64]struct{})
	}
	c.inflight[sandboxID][token] = struct{}{}
	return token
}

func (c *sandboxHandleCache) beginConnect(sandboxID string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registerInflightLocked(sandboxID)
}

func (c *sandboxHandleCache) beginConnectIfEpoch(sandboxID string, expectedEpoch uint64) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.currentEpochLocked(sandboxID) != expectedEpoch {
		return 0, false
	}
	return c.registerInflightLocked(sandboxID), true
}

func (c *sandboxHandleCache) cancelConnect(sandboxID string, token uint64) {
	if token == 0 {
		return
	}
	c.mu.Lock()
	c.removeInflightLocked(sandboxID, token)
	c.mu.Unlock()
}

func (c *sandboxHandleCache) finishConnect(sandboxID string, token uint64, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tokens := c.inflight[sandboxID]
	_, active := tokens[token]
	c.removeInflightLocked(sandboxID, token)
	if !active || sandboxID == "" || sandbox == nil || ttl <= 0 {
		return 0, false
	}
	c.putLocked(sandboxID, sandbox, ttl, now)
	return c.currentEpochLocked(sandboxID), true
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
	sandbox, _, ok := c.getWithEpoch(sandboxID, now)
	return sandbox, ok
}

func (c *sandboxHandleCache) getWithEpoch(sandboxID string, now time.Time) (*e2b.Sandbox, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredTailLocked(now)
	epoch := c.currentEpochLocked(sandboxID)
	elem, ok := c.entries[sandboxID]
	if !ok {
		return nil, epoch, false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if !entry.expiresAt.After(now) {
		c.removeElemLocked(elem)
		return nil, epoch, false
	}
	c.order.MoveToFront(elem)
	return entry.sandbox, epoch, true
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

func (c *sandboxHandleCache) refreshOrPut(sandboxID string, expected *e2b.Sandbox, expectedEpoch uint64, ttl time.Duration, now time.Time) bool {
	if sandboxID == "" || expected == nil || ttl <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.currentEpochLocked(sandboxID) != expectedEpoch {
		return false
	}
	if elem, ok := c.entries[sandboxID]; ok {
		entry := elem.Value.(cachedSandboxHandle)
		if entry.sandbox != expected {
			return false
		}
		entry.expiresAt = now.Add(ttl)
		elem.Value = entry
		c.order.MoveToFront(elem)
		c.pruneExpiredTailLocked(now)
		return true
	}
	c.putLocked(sandboxID, expected, ttl, now)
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
	c.bumpEpochLocked(sandboxID)
	if elem, ok := c.entries[sandboxID]; ok {
		c.removeElemLocked(elem)
	}
	delete(c.inflight, sandboxID)
	c.mu.Unlock()
}
