package probe

import (
	"sync"
	"testing"
	"time"
)

func TestAPIOnlyScan(t *testing.T) {
	t.Setenv("BENCH_STRATEGY", "api-only")
	t.Setenv("BENCH_SHUTDOWN_DIR", t.TempDir())
	if allowImmediateScan() {
		t.Fatal("worker scan enabled")
	}
	t.Setenv("BENCH_SHUTDOWN_DIR", "")
	if !allowImmediateScan() {
		t.Fatal("non-worker dispatch disabled")
	}
}

func TestTurnScanBacklog(t *testing.T) {
	var gate scanGate
	started := make(chan struct{}, 128)
	unblock := make(chan struct{})
	var wg sync.WaitGroup
	run := func() {
		started <- struct{}{}
		<-unblock
	}
	for range 100 {
		gate.schedule(run, wg.Go)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first scan missing")
	}
	close(unblock)
	wg.Wait()
	if len(started) != 1 {
		t.Fatalf("follow-up scans: %d", len(started))
	}
	gate.schedule(run, wg.Go)
	wg.Wait()
	if len(started) != 2 {
		t.Fatal("idle gate did not restart")
	}
}

func TestStormWorkerWithoutShutdownTracing(t *testing.T) {
	t.Setenv("BENCH_STRATEGY", "api-only")
	t.Setenv("BENCH_SHUTDOWN_DIR", "")
	t.Setenv("BENCH_READY_DIR", t.TempDir())
	if allowImmediateScan() {
		t.Fatal("worker scan enabled")
	}
	t.Setenv("BENCH_STRATEGY", "production")
	if !allowImmediateScan() {
		t.Fatal("production scan disabled")
	}
}
