package probe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type scanGate struct {
	mu               sync.Mutex
	running, pending bool
}

func (g *scanGate) schedule(run func(), launch func(func())) {
	g.mu.Lock()
	if g.running {
		g.pending = true
		g.mu.Unlock()
		return
	}
	g.running = true
	g.mu.Unlock()
	launch(func() {
		for {
			run()
			g.mu.Lock()
			if !g.pending {
				g.running = false
				g.mu.Unlock()
				return
			}
			g.pending = false
			g.mu.Unlock()
		}
	})
}

type Scan struct {
	At         time.Time `json:"At"`
	PID        int       `json:"PID"`
	Concurrent int64     `json:"Concurrent"`
	DurationUS int64     `json:"DurationUS"`
}

var turnScans scanGate
var activeScans atomic.Int64
var scanLog = sync.OnceValue(func() *os.File {
	dir := os.Getenv("BENCH_SHUTDOWN_DIR")
	if os.Getenv("BENCH_STRATEGY") == "api-only" {
		dir = os.Getenv("BENCH_API_SCAN_DIR")
	}
	if dir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(dir), "scans.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	return f
})

func workerProcess() bool {
	return os.Getenv("BENCH_READY_DIR") != "" || os.Getenv("BENCH_SHUTDOWN_DIR") != ""
}

func allowImmediateScan() bool {
	return os.Getenv("BENCH_STRATEGY") != "api-only" || !workerProcess()
}

func GlobalScan() bool { return os.Getenv("BENCH_STRATEGY") == "coalesce" }

func Dispatch(run func()) {
	pooltrace.Trigger()
	if !allowImmediateScan() {
		return
	}
	launch := func(f func()) { go f() }
	if GlobalScan() {
		turnScans.schedule(run, launch)
		return
	}
	launch(run)
}

func StartScan() func() {
	f := scanLog()
	if f == nil {
		return func() {}
	}
	s := Scan{At: time.Now(), PID: os.Getpid(), Concurrent: activeScans.Add(1)}
	return func() {
		s.DurationUS = time.Since(s.At).Microseconds()
		activeScans.Add(-1)
		if err := json.NewEncoder(f).Encode(s); err != nil {
			panic(err)
		}
	}
}
