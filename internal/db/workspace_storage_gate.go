package db

import (
	"context"
	"sync"
)

const workspaceStorageWriteConcurrency = 4

type workspaceStorageGateEntry struct {
	sem  chan struct{}
	refs int
}

type workspaceStorageGate struct {
	mu      sync.Mutex
	entries map[string]*workspaceStorageGateEntry
}

func (g *workspaceStorageGate) run(ctx context.Context, workspaceUUID string, fn func() error) error {
	return g.runWithLimit(ctx, workspaceUUID, workspaceStorageWriteConcurrency, fn)
}

func (g *workspaceStorageGate) runWithLimit(ctx context.Context, workspaceUUID string, limit int, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g == nil || workspaceUUID == "" || limit <= 0 {
		return fn()
	}

	entry := g.acquireEntry(workspaceUUID, limit)
	select {
	case entry.sem <- struct{}{}:
	case <-ctx.Done():
		g.releaseRef(workspaceUUID, entry)
		return ctx.Err()
	}

	defer func() {
		<-entry.sem
		g.releaseRef(workspaceUUID, entry)
	}()
	return fn()
}

func (g *workspaceStorageGate) acquireEntry(workspaceUUID string, limit int) *workspaceStorageGateEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries == nil {
		g.entries = make(map[string]*workspaceStorageGateEntry)
	}
	entry, ok := g.entries[workspaceUUID]
	if !ok {
		entry = &workspaceStorageGateEntry{
			sem: make(chan struct{}, limit),
		}
		g.entries[workspaceUUID] = entry
	}
	entry.refs++
	return entry
}

func (g *workspaceStorageGate) releaseRef(workspaceUUID string, entry *workspaceStorageGateEntry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && g.entries[workspaceUUID] == entry {
		delete(g.entries, workspaceUUID)
	}
}
