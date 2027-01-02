package e2bruntime

import (
	"sync"
	"testing"
	"time"
)

func TestResumeSandboxCoalescesConcurrentCallersWithoutSelfInvalidation(t *testing.T) {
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
}
