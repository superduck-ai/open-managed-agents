package portgateway

import (
	"sync"
	"time"
)

type throttle struct {
	mu     sync.Mutex
	window time.Duration
	last   map[string]time.Time
}

func newThrottle(window time.Duration) *throttle {
	return &throttle{window: window, last: make(map[string]time.Time)}
}

func (t *throttle) allow(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.last[key]; ok && now.Sub(last) < t.window {
		return false
	}
	t.pruneLocked(now)
	t.last[key] = now
	return true
}

func (t *throttle) fresh(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	last, ok := t.last[key]
	return ok && now.Sub(last) < t.window
}

func (t *throttle) mark(key string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	t.last[key] = now
}

func (t *throttle) pruneLocked(now time.Time) {
	for candidate, last := range t.last {
		if now.Sub(last) >= t.window {
			delete(t.last, candidate)
		}
	}
}

func (t *throttle) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.last, key)
}
