package pooltrace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"time"
)

const (
	WireLock     = "wire-lock"
	WireLockLong = "wire-lock-long"
	WireBase     = "wire-base"
	WireCPU      = "wire-cpu"
	WireLong     = "wire-long"
	RuntimeBase  = "runtime-base"
	RuntimeCPU   = "runtime-cpu"
	RuntimeGC    = "runtime-gc"
	RuntimeQueue = "runtime-queue"
	RuntimeFile  = "runtime-window.json"
)

func LockPressure(mode string) bool { return mode == WireLock || mode == WireLockLong }

func WireMode(mode string) bool {
	return LockPressure(mode) || mode == WireBase || mode == WireCPU || mode == WireLong
}

func RuntimeMode(mode string) bool {
	if WireMode(mode) {
		return true
	}
	switch mode {
	case RuntimeBase, RuntimeCPU, RuntimeGC, RuntimeQueue:
		return true
	}
	return false
}

type RuntimeWindow struct {
	From  int64 `json:"from"`
	Until int64 `json:"until"`
}

type RuntimeSample struct {
	Procs        int    `json:"procs"`
	GC           int64  `json:"gc"`
	PauseMaxNS   int64  `json:"pause_max_ns"`
	PauseTotalNS int64  `json:"pause_total_ns"`
	Slow         uint64 `json:"slow"`
	Scheduled    uint64 `json:"scheduled"`
}

func sampleRuntime(stats *debug.GCStats) RuntimeSample {
	prev := stats.NumGC
	prior := stats.PauseTotal
	debug.ReadGCStats(stats)
	r := RuntimeSample{Procs: runtime.GOMAXPROCS(0), GC: stats.NumGC - prev, PauseTotalNS: int64(stats.PauseTotal - prior)}
	if r.GC > int64(len(stats.Pause)) {
		r.GC = -1
	}
	for i := int64(0); i < r.GC; i++ {
		r.PauseMaxNS = max(r.PauseMaxNS, int64(stats.Pause[i]))
	}
	samples := []metrics.Sample{{Name: "/sched/latencies:seconds"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindFloat64Histogram {
		return r
	}
	h := samples[0].Value.Float64Histogram()
	for i, n := range h.Counts {
		r.Scheduled += n
		if h.Buckets[i] >= 0.05 {
			r.Slow += n
		}
	}
	return r
}

func recordRuntime() {
	data, err := os.ReadFile(filepath.Join(os.Getenv("BENCH_READY_DIR"), RuntimeFile))
	var window RuntimeWindow
	if err != nil || json.Unmarshal(data, &window) != nil {
		return
	}
	var stats debug.GCStats
	previous := sampleRuntime(&stats)
	start := time.Now()
	go runtimePressure(window)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for start.UnixNano() <= window.Until+int64(2*time.Second) {
		<-ticker.C
		now := time.Now()
		r := sampleRuntime(&stats)
		next := r
		r.Scheduled -= previous.Scheduled
		r.Slow -= previous.Slow
		Sticky{Kind: "runtime", Start: start.UnixNano(), End: now.UnixNano(), Runtime: &r}.Save()
		previous, start = next, now
	}
}

func runtimePressure(window RuntimeWindow) {
	period := 2 * time.Second
	switch stickyMode {
	case RuntimeGC:
		period = 100 * time.Millisecond
	case RuntimeCPU, WireCPU, WireLong:
	default:
		return
	}
	for due := time.Unix(0, window.From); due.UnixNano() < window.Until; due = due.Add(period) {
		time.Sleep(time.Until(due))
		start := time.Now()
		if stickyMode == RuntimeGC {
			runtime.GC()
		} else {
			cpuBurst(start.Add(200 * time.Millisecond))
		}
		kind := RuntimeCPU
		if stickyMode == RuntimeGC {
			kind = RuntimeGC
		}
		Sticky{Kind: kind, Start: start.UnixNano(), End: time.Now().UnixNano()}.Save()
	}
}

func pressureAfterLock(turn string) {
	start := time.Now()
	cpuBurst(start.Add(200 * time.Millisecond))
	Sticky{Kind: RuntimeCPU, Turn: turn, Start: start.UnixNano(), End: time.Now().UnixNano()}.Save()
}

func cpuBurst(end time.Time) {
	var group sync.WaitGroup
	for range 24 {
		group.Go(func() {
			for time.Now().Before(end) {
			}
		})
	}
	group.Wait()
}
