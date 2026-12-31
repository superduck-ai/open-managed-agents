package e2bruntime

import (
	"container/list"
	"context"
	"sync"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
)

const defaultMaxCachedHandles = 4096

type cachedSandboxHandle struct {
	sandboxID  string
	sandbox    *e2b.Sandbox
	startedAt  time.Time
	expiresAt  time.Time
	generation uint64
	flight     *connectFlight
}

type lifecycleEpochEntry struct {
	sandboxID string
	epoch     uint64
}

type uncertainConnectEntry struct {
	sandboxID       string
	err             error
	recordedAtToken uint64
}

type connectFlight struct {
	token       uint64
	epoch       uint64
	cancel      context.CancelFunc
	invalidated chan struct{}
	done        chan struct{}
	stale       bool
	dispatched  bool
	evicted     bool
	result      connectedSandbox
	err         error
	drainErr    error
}

type lifecycleGate struct {
	active int
	done   chan struct{}
}

type sandboxHandleCache struct {
	mu             sync.Mutex
	maxEntries     int
	nextToken      uint64
	globalEpoch    uint64
	evictedFloor   uint64
	entries        map[string]*list.Element
	order          list.List
	flights        map[string]*connectFlight
	inflight       map[string]map[uint64]*connectFlight
	lifecycles     map[string]*lifecycleGate
	epochs         map[string]*list.Element
	epochOrder     list.List
	uncertain      map[string]*list.Element
	uncertainOrder list.List
}

func (c *sandboxHandleCache) limitLocked() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultMaxCachedHandles
}

func (c *sandboxHandleCache) lastInvalidatedLocked(sandboxID string) uint64 {
	if elem, ok := c.epochs[sandboxID]; ok {
		return elem.Value.(lifecycleEpochEntry).epoch
	}
	return c.evictedFloor
}

func (c *sandboxHandleCache) invalidatedSinceLocked(sandboxID string, observedVersion uint64) bool {
	return c.lastInvalidatedLocked(sandboxID) > observedVersion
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

func (c *sandboxHandleCache) invalidateLocked(sandboxID string) (uint64, []*connectFlight, []context.CancelFunc) {
	epoch := c.bumpEpochLocked(sandboxID)
	if elem, ok := c.entries[sandboxID]; ok {
		c.removeElemLocked(elem)
	}
	delete(c.flights, sandboxID)
	var flights []*connectFlight
	var cancelFns []context.CancelFunc
	for _, flight := range c.inflight[sandboxID] {
		if !flight.stale {
			flight.stale = true
			close(flight.invalidated)
		}
		if !flight.dispatched && flight.cancel != nil {
			cancelFns = append(cancelFns, flight.cancel)
		}
		flights = append(flights, flight)
	}
	return epoch, flights, cancelFns
}

func (c *sandboxHandleCache) acquireConnectFlight(sandboxID string, expectedEpoch uint64, connectTimeout time.Duration) (*connectFlight, bool, context.Context, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidatedSinceLocked(sandboxID, expectedEpoch) || c.lifecycles[sandboxID] != nil {
		return nil, false, nil, errStaleSandboxConnect
	}
	if existing := c.flights[sandboxID]; existing != nil {
		if !existing.stale && !c.invalidatedSinceLocked(sandboxID, existing.epoch) {
			return existing, false, nil, nil
		}
		delete(c.flights, sandboxID)
	}
	c.nextToken++
	token := c.nextToken
	connectCtx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	flight := &connectFlight{
		token:       token,
		epoch:       c.globalEpoch,
		cancel:      cancel,
		invalidated: make(chan struct{}),
		done:        make(chan struct{}),
	}
	if c.flights == nil {
		c.flights = make(map[string]*connectFlight)
	}
	if c.inflight == nil {
		c.inflight = make(map[string]map[uint64]*connectFlight)
	}
	if c.inflight[sandboxID] == nil {
		c.inflight[sandboxID] = make(map[uint64]*connectFlight)
	}
	c.flights[sandboxID] = flight
	c.inflight[sandboxID][token] = flight
	return flight, true, connectCtx, nil
}

func (c *sandboxHandleCache) markConnectDispatched(sandboxID string, flight *connectFlight) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if flight == nil || flight.stale || c.invalidatedSinceLocked(sandboxID, flight.epoch) || c.lifecycles[sandboxID] != nil {
		return false
	}
	flight.dispatched = true
	return true
}

func (c *sandboxHandleCache) recordUncertainConnect(sandboxID string, err error) {
	if sandboxID == "" || err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uncertain == nil {
		c.uncertain = make(map[string]*list.Element)
	}
	entry := uncertainConnectEntry{
		sandboxID:       sandboxID,
		err:             err,
		recordedAtToken: c.nextToken,
	}
	if elem, ok := c.uncertain[sandboxID]; ok {
		elem.Value = entry
		c.uncertainOrder.MoveToFront(elem)
		return
	}
	limit := c.limitLocked()
	for len(c.uncertain) >= limit {
		tail := c.uncertainOrder.Back()
		if tail == nil {
			break
		}
		evicted := tail.Value.(uncertainConnectEntry)
		delete(c.uncertain, evicted.sandboxID)
		c.uncertainOrder.Remove(tail)
	}
	c.uncertain[sandboxID] = c.uncertainOrder.PushFront(entry)
}

func (c *sandboxHandleCache) clearUncertainConnect(sandboxID string, flightToken uint64) {
	if sandboxID == "" || flightToken == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.uncertain[sandboxID]
	if !ok {
		return
	}
	entry := elem.Value.(uncertainConnectEntry)
	if flightToken > entry.recordedAtToken {
		delete(c.uncertain, sandboxID)
		c.uncertainOrder.Remove(elem)
	}
}

func (c *sandboxHandleCache) uncertainConnectError(sandboxID string) error {
	if sandboxID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.uncertain[sandboxID]
	if !ok {
		return nil
	}
	return elem.Value.(uncertainConnectEntry).err
}

func (c *sandboxHandleCache) abortConnect(sandboxID string, flight *connectFlight) {
	if flight == nil {
		return
	}
	c.mu.Lock()
	c.removeFlightLocked(sandboxID, flight)
	c.mu.Unlock()
}

func (c *sandboxHandleCache) finishConnect(sandboxID string, flight *connectFlight, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if flight == nil {
		return 0, false
	}
	_, active := c.inflight[sandboxID][flight.token]
	c.removeFlightLocked(sandboxID, flight)
	if !active || flight.stale || c.invalidatedSinceLocked(sandboxID, flight.epoch) || c.lifecycles[sandboxID] != nil || sandboxID == "" || sandbox == nil || ttl <= 0 {
		return 0, false
	}
	if elem, ok := c.entries[sandboxID]; ok && elem.Value.(cachedSandboxHandle).generation >= flight.token {
		return 0, false
	}
	c.putLocked(sandboxID, sandbox, ttl, now, flight.token, flight)
	return c.globalEpoch, true
}

func (c *sandboxHandleCache) resolveConnectedHandle(sandboxID string, expectedEpoch uint64, flight *connectFlight, now time.Time) (connectedSandbox, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if flight == nil || flight.stale || c.invalidatedSinceLocked(sandboxID, flight.result.epoch) || c.invalidatedSinceLocked(sandboxID, expectedEpoch) || c.lifecycles[sandboxID] != nil {
		return connectedSandbox{}, false, errStaleSandboxConnect
	}
	if elem, ok := c.entries[sandboxID]; ok {
		entry := elem.Value.(cachedSandboxHandle)
		if entry.sandbox == flight.result.sandbox {
			return flight.result, true, nil
		}
		if !entry.expiresAt.After(now) {
			c.removeElemLocked(elem)
			return connectedSandbox{}, false, nil
		}
		c.order.MoveToFront(elem)
		return connectedSandbox{
			sandbox:   entry.sandbox,
			startedAt: entry.startedAt,
			epoch:     c.globalEpoch,
		}, true, nil
	}
	if flight.evicted {
		return connectedSandbox{}, false, nil
	}
	return flight.result, true, nil
}

func (c *sandboxHandleCache) removeFlightLocked(sandboxID string, flight *connectFlight) {
	if c.flights[sandboxID] == flight {
		delete(c.flights, sandboxID)
	}
	tokens := c.inflight[sandboxID]
	if tokens == nil {
		return
	}
	delete(tokens, flight.token)
	if len(tokens) == 0 {
		delete(c.inflight, sandboxID)
	}
}

func (c *sandboxHandleCache) startLifecycle(sandboxID string) ([]*connectFlight, []context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, flights, cancelFns := c.invalidateLocked(sandboxID)
	if c.lifecycles == nil {
		c.lifecycles = make(map[string]*lifecycleGate)
	}
	gate := c.lifecycles[sandboxID]
	if gate == nil {
		gate = &lifecycleGate{done: make(chan struct{})}
		c.lifecycles[sandboxID] = gate
	}
	gate.active++
	return flights, cancelFns
}

func (c *sandboxHandleCache) finishLifecycle(sandboxID string) {
	c.mu.Lock()
	_, _, cancelFns := c.invalidateLocked(sandboxID)
	if gate := c.lifecycles[sandboxID]; gate != nil {
		gate.active--
		if gate.active == 0 {
			delete(c.lifecycles, sandboxID)
			close(gate.done)
		}
	}
	c.mu.Unlock()
	for _, cancel := range cancelFns {
		cancel()
	}
}

func (c *sandboxHandleCache) evictOrWaitLifecycle(sandboxID string) (uint64, []*connectFlight, []context.CancelFunc, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gate := c.lifecycles[sandboxID]; gate != nil {
		return 0, nil, nil, gate.done
	}
	epoch, flights, cancelFns := c.invalidateLocked(sandboxID)
	return epoch, flights, cancelFns, nil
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

func (c *sandboxHandleCache) getWithEpoch(sandboxID string, now time.Time) (*e2b.Sandbox, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredTailLocked(now)
	observedVersion := c.globalEpoch
	elem, ok := c.entries[sandboxID]
	if !ok {
		return nil, observedVersion, false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if !entry.expiresAt.After(now) {
		c.removeElemLocked(elem)
		return nil, observedVersion, false
	}
	c.order.MoveToFront(elem)
	return entry.sandbox, observedVersion, true
}

func (c *sandboxHandleCache) put(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time) {
	if sandboxID == "" || sandbox == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextToken++
	c.putLocked(sandboxID, sandbox, ttl, now, c.nextToken, nil)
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
	entry.startedAt = now
	entry.expiresAt = now.Add(ttl)
	elem.Value = entry
	c.order.MoveToFront(elem)
	c.pruneExpiredTailLocked(now)
	return true
}

func (c *sandboxHandleCache) putLocked(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time, generation uint64, flight *connectFlight) {
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	c.pruneExpiredTailLocked(now)
	entry := cachedSandboxHandle{
		sandboxID:  sandboxID,
		sandbox:    sandbox,
		startedAt:  now,
		expiresAt:  now.Add(ttl),
		generation: generation,
		flight:     flight,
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
	if entry.flight != nil {
		entry.flight.evicted = true
	}
	c.removeElemLocked(elem)
	return true
}
