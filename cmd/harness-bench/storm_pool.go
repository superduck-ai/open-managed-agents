package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type recoveryPool struct {
	Phase                   string
	Start, End              time.Time
	Samples                 int
	Busy, Limit             int32
	Waits, WaitUS, Canceled int64
	Trace                   pooltrace.Snapshot
}

func recoveryWindows(end, release, drained time.Time) []stormWindow {
	return []stormWindow{{Start: end, End: release}, {Start: release, End: drained}, {Start: drained, End: drained.Add(time.Second)}}
}

func (p *stormProof) recordRecoveryPool(windows []stormWindow) error {
	names := [...]string{"tail", "release", "post-drain"}
	for i, w := range windows {
		if !w.End.After(w.Start) || w.PoolSamples == 0 {
			return fmt.Errorf("missing pool samples for %s", names[i])
		}
		p.RecoveryPool = append(p.RecoveryPool, recoveryPool{Phase: names[i], Start: w.Start, End: w.End, Samples: w.PoolSamples, Busy: w.BusyPeak, Limit: w.PoolLimit, Waits: w.Waits, WaitUS: w.WaitUS, Canceled: w.Canceled, Trace: w.Trace})
	}
	return nil
}

func (p *stormProof) validRecoveryPool() bool {
	if len(p.RecoveryPool) != 3 {
		return false
	}
	for i, w := range p.RecoveryPool {
		if w.Samples <= 0 || !w.End.After(w.Start) || w.Limit <= 0 || w.Waits < 0 || w.WaitUS < 0 || w.Canceled < 0 || i > 0 && !w.Start.Equal(p.RecoveryPool[i-1].End) {
			return false
		}
	}
	paths := p.RecoveryPool[1].Trace.Paths
	return paths[pooltrace.Settle].Count > 0 && paths[pooltrace.Record].Count > 0
}

func (p *stormProof) writeRecoveryPool(out *strings.Builder) {
	out.WriteString("\n### Survivor pool during recovery\n\nTail starts at traffic cutoff. Release ends at queue drain. Post-drain covers the next second. Deltas use the ending sample of each 50 ms interval.\n\n| Phase | Duration ms | Samples | Busy peak / limit | Empty waits | Total wait ms | Canceled |\n|---|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range p.RecoveryPool {
		fmt.Fprintf(out, "| %s | %d | %d | %d/%d | %d | %.3f | %d |\n", w.Phase, w.End.Sub(w.Start).Milliseconds(), w.Samples, w.Busy, w.Limit, w.Waits, float64(w.WaitUS)/1000, w.Canceled)
	}
	out.WriteString("\nAcquire duration includes setup and scheduling. Only pool-wide counters measure empty waits. Finish paths are exclusive. Record covers commit and event publication.\n\n| Phase | Path | Acquires | At least 1 ms | Total ms |\n|---|---|---:|---:|---:|\n")
	write := func(phase string, s pooltrace.Snapshot) {
		for i, c := range s.Paths {
			fmt.Fprintf(out, "| %s | %s | %d | %d | %.3f |\n", phase, pooltrace.Path(i), c.Count, c.Slow, float64(c.NS)/1e6)
		}
	}
	for _, w := range p.Load {
		write(fmt.Sprintf("%d RPS", w.RPS), w.Trace)
	}
	for _, w := range p.RecoveryPool {
		write(w.Phase, w.Trace)
	}
}
