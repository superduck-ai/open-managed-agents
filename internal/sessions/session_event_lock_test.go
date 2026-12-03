package sessions

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSessionEventLockSerializesSameKeyAndReleasesEntries(t *testing.T) {
	var locks sessionEventLock
	unlock1, err := locks.lock(t.Context(), "session-a")
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}

	acquired2 := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		unlock2, lockErr := locks.lock(t.Context(), "session-a")
		if lockErr != nil {
			t.Errorf("second lock failed: %v", lockErr)
			return
		}
		close(acquired2)
		unlock2()
	}()

	select {
	case <-acquired2:
		t.Fatal("same-key second lock acquired while first lock still held")
	case <-time.After(30 * time.Millisecond):
	}

	unlockOther, err := locks.lock(t.Context(), "session-b")
	if err != nil {
		t.Fatalf("other-key lock blocked or failed: %v", err)
	}
	unlockOther()

	unlock1()
	select {
	case <-acquired2:
	case <-time.After(time.Second):
		t.Fatal("second lock did not acquire after first unlock")
	}
	wg.Wait()

	locks.mu.Lock()
	remaining := len(locks.entries)
	locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining lock entries = %d, want 0", remaining)
	}
}

func TestSessionEventLockRespectsContextCancellation(t *testing.T) {
	var locks sessionEventLock
	unlock1, err := locks.lock(t.Context(), "session-a")
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := locks.lock(ctx, "session-a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled lock error = %v, want DeadlineExceeded", err)
	}

	unlock1()
	locks.mu.Lock()
	remaining := len(locks.entries)
	locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining lock entries after cancel = %d, want 0", remaining)
	}
}
