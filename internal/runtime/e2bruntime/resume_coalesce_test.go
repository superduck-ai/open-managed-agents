package e2bruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestResumeSandboxCoalescesConcurrentCallersWithoutSelfInvalidation(t *testing.T) {
	t.Run("coalesces_concurrent_callers", func(t *testing.T) {
		f := newFakeE2B(t)
		p := f.provider(t)
		g := newGate()
		p.beforeRemoteConnect = func(string) { g.hit() }

		const callers = 4
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = p.ResumeSandbox(t.Context(), "sbx_coalesce", 20*time.Second)
			}(i)
		}
		<-g.entered
		time.Sleep(25 * time.Millisecond)
		close(g.release)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("caller %d ResumeSandbox() error = %v", i, err)
			}
		}
		if got := f.connects.Load(); got != 1 {
			t.Fatalf("connects = %d, want 1", got)
		}
	})

	t.Run("leader_cancel_does_not_abort_shared_follower", func(t *testing.T) {
		f := newFakeE2B(t)
		p := f.provider(t)
		g := newGate()
		p.beforeRemoteConnect = func(string) { g.hit() }

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		leaderErr := make(chan error, 1)
		followerErr := make(chan error, 1)
		go func() { leaderErr <- p.ResumeSandbox(leaderCtx, "sbx_leader_cancel", 20*time.Second) }()
		<-g.entered
		go func() { followerErr <- p.ResumeSandbox(t.Context(), "sbx_leader_cancel", 20*time.Second) }()
		time.Sleep(20 * time.Millisecond)
		cancelLeader()
		if err := <-leaderErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}
		close(g.release)
		if err := <-followerErr; err != nil {
			t.Fatalf("follower err = %v, want nil", err)
		}
		if got := f.connects.Load(); got != 1 {
			t.Fatalf("connects = %d, want 1", got)
		}
	})
}
