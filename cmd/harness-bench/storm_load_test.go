package main

import (
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestStormLoadEvidence(t *testing.T) {
	start := time.Now()
	var rows []stormWindow
	for _, rate := range stormRates {
		n := rate * stormSeconds
		measured := sample{Count: n}
		var stages []stageSummary
		for _, name := range stageNames {
			stages = append(stages, stageSummary{Name: name, Count: n})
		}
		var setup []stageSummary
		for _, name := range slices.Concat(setupNames, setupResources) {
			setup = append(setup, stageSummary{Name: name, Count: n})
		}
		rows = append(rows, stormWindow{Setup: setup, Stages: stages, Start: start, End: start.Add(stormSeconds * time.Second), RPS: rate, Planned: n, Completed: n, InWindow: n - 1, EndOutstanding: 1, Lag: measured, Ack: measured, Claim: measured, PoolSamples: 100, PoolLimit: 30, QueueSamples: 80})
	}
	for _, change := range []func(*stormWindow){
		func(w *stormWindow) { w.Setup = w.Setup[1:] },
		func(w *stormWindow) { w.Stages = w.Stages[1:] },
		func(w *stormWindow) { w.Completed-- },
		func(w *stormWindow) { w.QueueSamples = 0 },
		func(w *stormWindow) { w.PoolSamples = 0 },
		func(w *stormWindow) { w.InWindow++ },
		func(w *stormWindow) { w.Claim.Count-- },
	} {
		bad := append([]stormWindow(nil), rows...)
		change(&bad[0])
		if validStormLoad(bad, 0, false) {
			t.Fatal("accepted incomplete load evidence")
		}
	}
	if validStormLoad(rows[1:], 0, false) || !validStormLoad(rows, 0, false) {
		t.Fatal("invalid stage coverage")
	}
	s, err := parse([]string{"run", "--profile", "storm-load", "--seed", "73"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != stormLoadProfile {
		t.Fatalf("invalid plan %v", err)
	}
}

func TestStormLoadLateAndMissing(t *testing.T) {
	start := time.Now()
	w := stormWindow{RPS: 1, Planned: 8, Start: start, End: start.Add(8 * time.Second)}
	turns := make([]*stormTurn, 8)
	claims := make([]time.Time, 8)
	acks := make([]time.Time, 8)
	for i := range turns {
		turns[i] = &stormTurn{sent: w.due(i).Add(30 * time.Millisecond)}
		claims[i] = turns[i].sent.Add(20 * time.Millisecond)
		acks[i] = claims[i].Add(100 * time.Millisecond)
	}
	acks[2] = time.Time{}
	acks[6] = w.End
	acks[7] = w.End.Add(time.Second)
	w.measure(turns, claims, acks)
	if w.MidOutstanding != 1 || w.EndOutstanding != 3 || w.InWindow != 5 || w.Completed != 7 || w.Ack.P50MS != 150 || w.Claim.MaxMS != 20 || w.Lag.MaxMS != 30 || w.DrainMS != 1000 {
		t.Fatal(w)
	}
}

func TestStormLoadPoolDeltas(t *testing.T) {
	w := stormWindow{Start: time.Now()}
	w.End = w.Start.Add(time.Second)
	prev := probe.PoolPoint{At: w.Start.Add(-time.Millisecond), Waits: 30, WaitNS: 300000, Canceled: 2}
	cur := probe.PoolPoint{At: w.Start, Waits: 32, WaitNS: 315000, Canceled: 3, Busy: 15, Total: 19, Limit: 30}
	w.pool(prev, cur)
	w.pool(cur, probe.PoolPoint{At: w.End, Busy: 30})
	if w.PoolSamples != 1 || w.BusyPeak != 15 || w.PoolPeak != 19 || w.Waits != 2 || w.WaitUS != 15 || w.Canceled != 1 {
		t.Fatal(w)
	}
}

func TestStormFixedRate(t *testing.T) {
	for _, v := range []string{"0", "-1", "65"} {
		if _, err := parse([]string{"run", "--profile", "storm-load", "--rps", v}); err == nil {
			t.Fatalf("accepted invalid rate %s", v)
		}
	}
	s, err := parse([]string{"run", "--profile", "storm-load", "--rps", "20"})
	if err != nil || s.Rate != 20 || stormLoadCount(s.Rate, false) != 1200 {
		t.Fatalf("fixed rate: %v", err)
	}
	rates, seconds := stormSchedule(s.Rate, false)
	if len(rates) != 1 || rates[0] != 20 || seconds != 60 {
		t.Fatal(rates, seconds)
	}
}
