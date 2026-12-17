package main

import (
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"testing"
	"time"
)

func TestRecoveryPoolWindows(t *testing.T) {
	t0 := time.Now()
	windows := recoveryWindows(t0, t0.Add(time.Second), t0.Add(2*time.Second))
	var p stormProof
	if p.recordRecoveryPool(windows) == nil || p.validRecoveryPool() {
		t.Fatal("accepted missing samples")
	}
	prev := probe.PoolPoint{At: t0.Add(-time.Millisecond)}
	for i := range 4 {
		next := probe.PoolPoint{At: t0.Add(time.Duration(i) * time.Second), Waits: int64(i + 1), Limit: 30, WaitNS: int64(i+1) * 1000}
		next.Trace.Paths[pooltrace.Settle].Count = int64(i + 1)
		next.Trace.Paths[pooltrace.Record].Count = int64(i + 1)
		for j := range windows {
			windows[j].pool(prev, next)
		}
		prev = next
	}
	if err := p.recordRecoveryPool(windows); err != nil || !p.validRecoveryPool() {
		t.Fatal(err, p.RecoveryPool)
	}
	for _, w := range p.RecoveryPool {
		if w.Waits != 1 || w.WaitUS != 1 || w.Samples != 1 || w.Trace.Paths[pooltrace.Settle].Count != 1 {
			t.Fatal(w)
		}
	}
	p.RecoveryPool[1].Trace = pooltrace.Snapshot{}
	if p.validRecoveryPool() {
		t.Fatal("accepted missing settlement attribution")
	}
}
