package main

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestRollingLoadOptions(t *testing.T) {
	for _, args := range [][]string{{"run", "--rps", "5"}, {"run", "--profile", "rolling", "--rps", "0"}, {"run", "--profile", "rolling", "--rps", "-1"}, {"run", "--profile", "rolling", "--rps", "1000000001"}} {
		if _, err := parse(args); err == nil {
			t.Fatal(args)
		}
	}
	s, err := parse([]string{"run", "--profile", "rolling", "--rps", "5", "--rounds", "2"})
	if err != nil || s.Rate != 5 || len(s.Tasks) != 2 {
		t.Fatal(s, err)
	}
}
func TestTrafficWindow(t *testing.T) {
	a := time.Now()
	b := a.Add(time.Second)
	c := b.Add(time.Second)
	rows := []arrival{
		{Start: a, End: b},
		{Start: b, End: b.Add(50 * time.Millisecond)},
		{Start: b, End: c, Failure: "rejected"},
		{Due: b, Missed: true},
		{Start: b, End: c},
		{Start: c, End: c},
	}
	q := []queuePoint{{At: a, Messages: 10}, {At: b, Messages: 2}, {At: c, Messages: 9}}
	m := windowStats("rolling", b, c, rows, q)
	if m.Started != 3 || m.Succeeded != 2 || m.Missed != 1 || m.Completed != 2 || m.P99MS != 1000 || m.PeakMessages != 2 || m.CompletedPerSec != 2 {
		t.Fatal(m)
	}
}

func TestTrafficEvidence(t *testing.T) {
	tr := newTrial(task("abc", "baseline", 1))
	first := probe.Event{Point: "claim", PID: 1, Delivery: 1, Lease: probe.Lease{Epoch: 1}}
	next := probe.Event{Point: "claim", PID: 2, Delivery: 2, Lease: probe.Lease{Epoch: 2}}
	commit := next
	commit.Point = "model-commit"
	for _, bad := range [][]probe.Event{{first}, {first, commit}, {first, first, commit}, {next, commit, commit}, {next, commit, first}} {
		tr.eventsSeen = bad
		if _, err := tr.trafficEvidence(); err == nil {
			t.Fatal(bad)
		}
	}
	tr.eventsSeen = []probe.Event{first, next, commit}
	if n, err := tr.trafficEvidence(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestTrafficCoverage(t *testing.T) {
	start := time.Now()
	end := start.Add(time.Second)
	if peakConcurrent([]arrival{{Start: start, End: end}, {Start: end, End: end.Add(time.Second)}}) != 1 {
		t.Fatal("adjacent requests counted as overlapping")
	}
	w := trafficWindow{Started: 2, Succeeded: 2, Samples: 1}
	r := trafficReport{PeakConcurrent: 2, Windows: []trafficWindow{w, w, w}, ReceiptsPerReplacement: []int{1, 0, 2}}
	if r.validate(1) == nil {
		t.Fatal("missing replacement coverage")
	}
	r.ReceiptsPerReplacement[1] = 1
	r.Windows[1].Missed = 1
	if r.validate(1) == nil {
		t.Fatal("missed scheduled load")
	}
	r.Windows[1].Missed = 0
	if err := r.validate(1); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficWaitsForCommit(t *testing.T) {
	tr := newTrial(task("abc", "baseline", 1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tr.awaitTrafficEvidence(ctx); err == nil {
		t.Fatal("accepted missing commit")
	}
	claim := probe.Event{Point: "claim", PID: 1, Delivery: 1, Lease: probe.Lease{Epoch: 1}}
	tr.observe(claim)
	tr.events <- claim
	go func() {
		commit := claim
		commit.Point = "model-commit"
		tr.observe(commit)
		tr.events <- commit
	}()
	if n, err := tr.awaitTrafficEvidence(t.Context()); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
