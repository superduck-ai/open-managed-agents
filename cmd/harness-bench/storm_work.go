package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type workEvidence struct {
	Operations     []workMetric
	TokenMethods   []txMetric
	RenewPeak500MS int
}

type workMetric struct {
	Name                                 string
	Count                                int
	WaitNS, WaitP99NS, HoldNS, HoldP99NS int64
}

type workSamples struct {
	renew   []int64
	groups  map[string]*workGroup
	methods map[string]*txGroup
}

type workGroup struct {
	waits, holds []int64
}

func (s *workSamples) add(h pooltrace.Hold) {
	name := h.Operation
	switch h.Path {
	case pooltrace.ReplayWait:
		name = h.Path.String()
	case pooltrace.Renew:
		name = "renew"
		s.renew = append(s.renew, h.StartNS-h.AcquireNS)
	case pooltrace.Work:
		if h.Tx != nil {
			s.addTokenMethods(h.Tx)
		}
		if name == "" {
			name = "unknown"
		}
	default:
		return
	}
	if s.groups == nil {
		s.groups = make(map[string]*workGroup)
	}
	g := s.groups[name]
	if g == nil {
		g = &workGroup{}
		s.groups[name] = g
	}
	g.waits = append(g.waits, h.AcquireNS)
	g.holds = append(g.holds, h.DurationNS)
}

func (s *workSamples) addTokenMethods(tx *pooltrace.Transaction) {
	if s.methods == nil {
		s.methods = make(map[string]*txGroup)
	}
	for _, call := range tx.Calls {
		name := call.Method
		if name == "" {
			name = "unattributed"
		}
		if call.Stage != "" {
			name = call.Stage + "/" + name
		}
		if s.methods[name] == nil {
			s.methods[name] = &txGroup{}
		}
		g := s.methods[name]
		g.calls++
		g.values = append(g.values, call.DurationNS)
	}
}

func (s workSamples) summarize() workEvidence {
	var result workEvidence
	result.TokenMethods = txMetrics(s.methods)
	slices.Sort(s.renew)
	left := 0
	for i, t := range s.renew {
		for t-s.renew[left] >= int64(500*time.Millisecond) {
			left++
		}
		result.RenewPeak500MS = max(result.RenewPeak500MS, i-left+1)
	}
	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		g := s.groups[name]
		slices.Sort(g.waits)
		slices.Sort(g.holds)
		n := len(g.waits)
		p := (99*n - 1) / 100
		m := workMetric{Name: name, Count: n, WaitP99NS: g.waits[p], HoldP99NS: g.holds[p]}
		for i := range n {
			m.WaitNS += g.waits[i]
			m.HoldNS += g.holds[i]
		}
		result.Operations = append(result.Operations, m)
	}
	return result
}

func (e workEvidence) write(out *strings.Builder) {
	fmt.Fprintf(out, "\n### Worker database operations before release\n\nSuccessful checkouts grouped by acquisition completion. Peak renewal starts per rolling 500 ms window %d.\n\n", e.RenewPeak500MS)
	out.WriteString("| Operation | Count | Total wait ms | P99 wait ms | Total hold ms | P99 hold ms |\n|---|---:|---:|---:|---:|---:|\n")
	for _, m := range e.Operations {
		fmt.Fprintf(out, "| `%s` | %d | %.3f | %.3f | %.3f | %.3f |\n", m.Name, m.Count, float64(m.WaitNS)/1e6, float64(m.WaitP99NS)/1e6, float64(m.HoldNS)/1e6, float64(m.HoldP99NS)/1e6)
	}
	out.WriteString("\n| Work token transaction method | Calls | Total ms | P95 ms | Max ms |\n|---|---:|---:|---:|---:|\n")
	for _, m := range e.TokenMethods {
		fmt.Fprintf(out, "| `%s` | %d | %.3f | %.3f | %.3f |\n", m.Name, m.Calls, float64(m.TotalNS)/1e6, float64(m.P95NS)/1e6, float64(m.MaxNS)/1e6)
	}
}
