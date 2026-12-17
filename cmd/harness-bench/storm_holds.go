package main

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type holdSummary struct {
	Transactions txEvidence
	Peak         int
	ContendedNS  int64
	Paths        []holdPath
}

type holdPath struct {
	Name                                  string
	Count, Peak                           int
	OccupiedNS, ContendedNS, P95NS, MaxNS int64
}

type holdEdge struct {
	at            int64
	path          pooltrace.Path
	busy, pending int
}

func holdEdges(holds []pooltrace.Hold, lo, hi int64) ([]holdEdge, [][]int64, error) {
	edges := make([]holdEdge, 0, len(holds)*4)
	durations := make([][]int64, len(pooltrace.Snapshot{}.Paths))
	for _, h := range holds {
		if h.Path < 0 || int(h.Path) >= len(durations) || h.AcquireNS < 0 || h.DurationNS < 0 || h.StartNS <= 0 {
			return nil, nil, errors.New("invalid checkout interval")
		}
		start, end := max(lo, h.StartNS), min(hi, h.StartNS+h.DurationNS)
		if a, b := max(lo, h.StartNS-h.AcquireNS), min(hi, h.StartNS); a < b {
			edges = append(edges, holdEdge{at: a, pending: 1}, holdEdge{at: b, pending: -1})
		}
		if start >= end {
			continue
		}
		durations[h.Path] = append(durations[h.Path], h.DurationNS)
		edges = append(edges, holdEdge{at: start, path: h.Path, busy: 1}, holdEdge{at: end, path: h.Path, busy: -1})
	}
	slices.SortFunc(edges, func(a, b holdEdge) int { return cmp.Compare(a.at, b.at) })
	return edges, durations, nil
}

func summarizeHolds(holds []pooltrace.Hold, lo, hi int64, limit int) (holdSummary, error) {
	edges, durations, err := holdEdges(holds, lo, hi)
	if err != nil {
		return holdSummary{}, err
	}
	s := holdSummary{Paths: make([]holdPath, len(durations))}
	for i, d := range durations {
		p := &s.Paths[i]
		p.Name = pooltrace.Path(i).String()
		p.Count = len(d)
		if len(d) > 0 {
			slices.Sort(d)
			p.P95NS = d[(len(d)*95-1)/100]
			p.MaxNS = d[len(d)-1]
		}
	}
	counts := make([]int, len(durations))
	var busy, pending int
	last := lo
	for _, e := range edges {
		if e.at > last {
			s.addSpan(counts, busy, busy == limit && pending > 0, e.at-last)
			last = e.at
		}
		counts[e.path] += e.busy
		busy += e.busy
		pending += e.pending
	}
	if s.Peak > limit || s.Peak == 0 {
		return s, fmt.Errorf("invalid observed checkout peak %d for pool limit %d", s.Peak, limit)
	}
	return s, nil
}

func (s *holdSummary) addSpan(counts []int, busy int, contended bool, ns int64) {
	s.Peak = max(s.Peak, busy)
	if contended {
		s.ContendedNS += ns
	}
	for i, n := range counts {
		p := &s.Paths[i]
		p.Peak = max(p.Peak, n)
		p.OccupiedNS += ns * int64(n)
		if contended {
			p.ContendedNS += ns * int64(n)
		}
	}
}

func (s holdSummary) write(out *strings.Builder) {
	fmt.Fprintf(out, "\n### Checked-out connections during release\n\nPeak %d. All slots checked out with another successful acquire in flight for %.3f ms. Occupancy is clipped to release through drain. Percentiles use whole holds overlapping that interval.\n\n", s.Peak, float64(s.ContendedNS)/1e6)
	out.WriteString("| Path | Holds | Peak | Connection-ms | Contended connection-ms | P95 ms | Max ms |\n|---|---:|---:|---:|---:|---:|---:|\n")
	for _, p := range s.Paths {
		fmt.Fprintf(out, "| %s | %d | %d | %.3f | %.3f | %.3f | %.3f |\n", p.Name, p.Count, p.Peak, float64(p.OccupiedNS)/1e6, float64(p.ContendedNS)/1e6, float64(p.P95NS)/1e6, float64(p.MaxNS)/1e6)
	}
}
