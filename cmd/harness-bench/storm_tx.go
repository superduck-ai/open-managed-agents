package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type txEvidence struct {
	Count, Calls               int
	P50NS, P95NS, P99NS, MaxNS int64
	HoldNS                     int64
	Stages, Methods            []txMetric
}

type txMetric struct {
	Name                         string
	Calls                        int
	TotalNS, P50NS, P95NS, MaxNS int64
}

type txGroup struct {
	calls  int
	values []int64
}

func (g *txGroup) metric(name string) txMetric {
	slices.Sort(g.values)
	n := len(g.values)
	m := txMetric{Name: name, Calls: g.calls, P50NS: g.values[(n-1)/2], P95NS: g.values[(95*n-1)/100], MaxNS: g.values[n-1]}
	for _, v := range g.values {
		m.TotalNS += v
	}
	return m
}

func txMetrics(groups map[string]*txGroup) []txMetric {
	var rows []txMetric
	for k, g := range groups {
		rows = append(rows, g.metric(k))
	}
	slices.SortFunc(rows, func(a, b txMetric) int {
		if a.TotalNS > b.TotalNS {
			return -1
		}
		if a.TotalNS < b.TotalNS {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return rows
}

func (e *txEvidence) add(h pooltrace.Hold, stages, methods map[string]*txGroup) error {
	if h.Tx == nil || len(h.Tx.Calls) < 3 {
		return errors.New("missing finish transaction calls")
	}
	totals := map[string]int64{}
	var elapsed, last int64
	for i, q := range h.Tx.Calls {
		if q.Stage == "" || q.Method == "" || q.Failed || q.DurationNS < 0 || q.OffsetNS < last || q.OffsetNS+q.DurationNS > h.DurationNS {
			return fmt.Errorf("invalid finish call %d: %+v", i, q)
		}
		if (i == 0) != (q.Stage == "begin") || (i == len(h.Tx.Calls)-1) != (q.Stage == "commit") || q.Stage == "rollback" {
			return errors.New("invalid transaction boundaries")
		}
		last = q.OffsetNS + q.DurationNS
		elapsed += q.DurationNS
		totals[q.Stage] += q.DurationNS
		if stages[q.Stage] == nil {
			stages[q.Stage] = &txGroup{}
		}
		stages[q.Stage].calls++
		key := q.Stage + "/" + q.Method
		if methods[key] == nil {
			methods[key] = &txGroup{}
		}
		m := methods[key]
		m.calls++
		m.values = append(m.values, q.DurationNS)
	}
	if stages["between"] == nil {
		stages["between"] = &txGroup{}
	}
	totals["between"] = h.DurationNS - elapsed
	for k, v := range totals {
		stages[k].values = append(stages[k].values, v)
	}
	e.Count++
	e.Calls += len(h.Tx.Calls)
	e.HoldNS += h.DurationNS
	return nil
}

func (e *txEvidence) measure(holds []pooltrace.Hold, lo, hi int64, want int) error {
	var durations []int64
	stages, methods := map[string]*txGroup{}, map[string]*txGroup{}
	for _, h := range holds {
		if h.Path == pooltrace.Record && h.StartNS >= lo && h.StartNS < hi {
			durations = append(durations, h.DurationNS)
			if err := e.add(h, stages, methods); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"session", "lease", "turn", "events", "history", "finish", "settle", "idle"} {
		if stages[name] == nil || len(stages[name].values) != want {
			return fmt.Errorf("incomplete finish stage %s", name)
		}
	}
	if want <= 0 || e.Count != want {
		return fmt.Errorf("expected %d finish transactions, got %d", want, e.Count)
	}
	slices.Sort(durations)
	e.P50NS = durations[(want*50-1)/100]
	e.P95NS = durations[(want*95-1)/100]
	e.P99NS = durations[(want*99-1)/100]
	e.MaxNS = durations[want-1]
	e.Stages, e.Methods = txMetrics(stages), txMetrics(methods)
	return nil
}

func (e txEvidence) write(out *strings.Builder, scope string) {
	fmt.Fprintf(out, "\n### Model finish transactions %s\n\n%d transactions, %d pgx calls including BEGIN and COMMIT. Stage percentiles sum calls per transaction before ranking. Method percentiles use individual calls. Between includes untraced client and driver work.\n", scope, e.Count, e.Calls)
	if e.Count > 0 {
		fmt.Fprintf(out, "\nConnection hold mean / P50 / P95 / P99 / max (ms) %.3f / %.3f / %.3f / %.3f / %.3f.\n", float64(e.HoldNS)/float64(e.Count)/1e6, float64(e.P50NS)/1e6, float64(e.P95NS)/1e6, float64(e.P99NS)/1e6, float64(e.MaxNS)/1e6)
	}
	for i, rows := range [][]txMetric{e.Stages, e.Methods} {
		fmt.Fprintf(out, "\n| %s | Calls | Total ms | Share | P50 ms | P95 ms | Max ms |\n|---|---:|---:|---:|---:|---:|---:|\n", []string{"Stage", "Stage / method"}[i])
		for _, m := range rows {
			fmt.Fprintf(out, "| %s | %d | %.3f | %.1f%% | %.3f | %.3f | %.3f |\n", m.Name, m.Calls, float64(m.TotalNS)/1e6, 100*float64(m.TotalNS)/float64(e.HoldNS), float64(m.P50NS)/1e6, float64(m.P95NS)/1e6, float64(m.MaxNS)/1e6)
		}
	}
}
