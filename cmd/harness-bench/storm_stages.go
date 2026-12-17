package main

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

var stageNames = [...]string{"generator", "api", "publish", "backlog", "capacity", "fetch", "reserve", "prepare", "pg_claim", "model_setup", "provider", "stream_end", "finish", "settle", "double_ack"}

type stageRow struct {
	RPS           int
	Due           time.Time
	ElapsedUS     int64
	StagesUS      map[string]int64
	SetupUS       map[string]int64
	SetupDB       []pooltrace.SetupDB
	HistorySource string
}

type stageSummary struct {
	Name                       string
	Count                      int
	P50US, P95US, P99US, MaxUS int64
	TailMeanUS                 int64
}

func (r *stormTurn) stages(rate int, due time.Time) (stageRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := acceptedEvents{}
	for _, e := range r.eventsSeen {
		events[e.Point] = append(events[e.Point], e)
	}
	row, err := stageDurations(rate, due, r.sent, events)
	if err == nil {
		err = row.measureSetup(events.one("model-commit").Setup, events.one("claim").Poll.ClaimEnd, events.one("provider-in").At)
	}
	return row, err
}

func stageDurations(rate int, due, sent time.Time, events acceptedEvents) (stageRow, error) {
	claim, commit, ack := events.one("claim"), events.one("model-commit"), events.one("global-ack")
	p := claim.Poll
	if p == nil || commit.CommitStart == nil || ack.AckStart == nil || p.Capacity.IsZero() || p.Fetch.Before(p.Capacity) || p.Received.Before(p.Fetch) {
		return stageRow{}, errors.New("missing or invalid worker timing")
	}
	var publish, confirmed time.Time
	for _, e := range events["F01"] {
		if !e.WorkerPublish && (publish.IsZero() || publish.After(e.At)) {
			publish = e.At
		}
	}
	for _, e := range events["F02"] {
		if confirmed.IsZero() || confirmed.After(e.At) {
			confirmed = e.At
		}
	}
	if confirmed.IsZero() {
		return stageRow{}, errors.New("missing global publication")
	}
	if confirmed.After(p.Received) {
		confirmed = p.Received
	}
	capacity, fetch := p.Capacity, p.Fetch
	if capacity.Before(confirmed) {
		capacity = confirmed
	}
	if fetch.Before(confirmed) {
		fetch = confirmed
	}
	points := [len(stageNames) + 1]time.Time{due, sent, publish, confirmed, capacity, fetch, p.Received, p.Reserved, p.ClaimStart, p.ClaimEnd, events.one("provider-in").At, events.one("provider-out").At, *commit.CommitStart, commit.At, *ack.AckStart, ack.At}
	row := stageRow{RPS: rate, Due: due, ElapsedUS: ack.At.UnixMicro() - due.UnixMicro(), StagesUS: make(map[string]int64, len(stageNames))}
	for i, name := range stageNames {
		a, b := points[i], points[i+1]
		if a.IsZero() || b.Before(a) {
			return stageRow{}, fmt.Errorf("missing or reversed %s timing", name)
		}
		row.StagesUS[name] = b.UnixMicro() - a.UnixMicro()
	}
	return row, nil
}

func summarizeStages(rows []stageRow) []stageSummary {
	return stageStats(rows, stageNames[:], func(r stageRow) int64 { return r.ElapsedUS }, func(r stageRow) map[string]int64 { return r.StagesUS })
}

func stageStats(rows []stageRow, names []string, rank func(stageRow) int64, valuesFor func(stageRow) map[string]int64) []stageSummary {
	if len(rows) == 0 {
		return nil
	}
	slices.SortStableFunc(rows, func(a, b stageRow) int { return cmp.Compare(rank(b), rank(a)) })
	tail := (len(rows) + 99) / 100
	out := make([]stageSummary, 0, len(names))
	for _, name := range names {
		values := make([]int64, len(rows))
		var total int64
		for i, row := range rows {
			values[i] = valuesFor(row)[name]
			if i < tail {
				total += values[i]
			}
		}
		s := summarize(values)
		out = append(out, stageSummary{Name: name, Count: s.Count, P50US: s.P50MS, P95US: s.P95MS, P99US: s.P99MS, MaxUS: s.MaxMS, TailMeanUS: total / int64(tail)})
	}
	return out
}

func (b *bench) reportStormStages(w *stormWindow, turns []*stormTurn) error {
	w.HistorySources = make(map[string]int)
	rows := make([]stageRow, len(turns))
	for i, r := range turns {
		row, err := r.stages(w.RPS, w.due(i))
		if err != nil {
			return fmt.Errorf("turn %s: %w", r.ID, err)
		}
		w.HistorySources[row.HistorySource]++
		rows[i] = row
		b.sim.log.add("storm-stages", r.ID, row)
	}
	if len(rows) == probe.PressureSeconds*w.RPS {
		w.recordPressure(rows)
	}
	w.Stages = summarizeStages(rows)
	w.Setup = stageStats(rows, slices.Concat(setupNames, setupResources), func(r stageRow) int64 { return r.StagesUS["model_setup"] }, func(r stageRow) map[string]int64 { return r.SetupUS })
	return nil
}

func (p *stormProof) writeStages(out *strings.Builder) {
	out.WriteString("\n### Worker stages · milliseconds\n\nGenerator is the signed wall-clock offset from scheduled arrival. Tail mean uses the slowest 1% of requests by end-to-end ACK time in each window.\n\n| RPS | Stage | N | P50 | P95 | P99 | Max | Tail mean |\n|---:|---|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range p.Load {
		writeStageRows(out, w.RPS, w.Stages)
	}
	out.WriteString("\n### Model setup · milliseconds\n\nTail mean uses the slowest 1% by model setup. Database wait and hold overlap the stages above them. Transport includes simulator request parsing.\n\n| RPS | Stage | N | P50 | P95 | P99 | Max | Tail mean |\n|---:|---|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range p.Load {
		writeStageRows(out, w.RPS, w.Setup)
	}
}

func writeStageRows(out *strings.Builder, rate int, rows []stageSummary) {
	for _, s := range rows {
		fmt.Fprintf(out, "| %d | %s | %d | %.3f | %.3f | %.3f | %.3f | %.3f |\n", rate, s.Name, s.Count, float64(s.P50US)/1000, float64(s.P95US)/1000, float64(s.P99US)/1000, float64(s.MaxUS)/1000, float64(s.TailMeanUS)/1000)
	}
}

func (w stormWindow) validStages(n int) bool {
	return validStageSeries(w.Stages, stageNames[:], n) && validStageSeries(w.Setup, slices.Concat(setupNames, setupResources), n)
}
func validStageSeries(rows []stageSummary, names []string, n int) bool {
	if len(rows) != len(names) {
		return false
	}
	for i, s := range rows {
		if s.Name != names[i] || s.Count != n {
			return false
		}
	}
	return true
}
