package sessions

import (
	"context"
	"sync"
)

type sessionEventLockEntry struct {
	sem  chan struct{}
	refs int
}

type sessionEventLock struct {
	mu      sync.Mutex
	entries map[string]*sessionEventLockEntry
}

func (l *sessionEventLock) lock(ctx context.Context, key string) (func(), error) {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*sessionEventLockEntry)
	}
	entry, exists := l.entries[key]
	if !exists {
		entry = &sessionEventLockEntry{sem: make(chan struct{}, 1)}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			l.release(key, entry)
		}, nil
	case <-ctx.Done():
		l.release(key, entry)
		return nil, ctx.Err()
	}
}

func (l *sessionEventLock) release(key string, entry *sessionEventLockEntry) {
	l.mu.Lock()
	entry.refs--
	if entry.refs == 0 && l.entries[key] == entry {
		delete(l.entries, key)
	}
	l.mu.Unlock()
}
