package main

import (
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"testing"
	"time"
)

func TestOutageProfile(t *testing.T) {
	args := []string{"run", "--profile", "infra-load"}
	for _, extra := range [][]string{nil, {"--rps", "65"}, {"--rps", "2", "--rounds", "1"}, {"--rps", "2", "--case", "pg-disconnect"}, {"--rps", "2", "--strategy", "fixed"}, {"--rps", "2", "--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(append(args, "--rps", "6"))
	if err != nil || len(s.Tasks) != 2 || s.Tasks[0].Fault != "pg-restart" || s.Tasks[1].Fault != "nats-kill" || s.validate() == nil {
		t.Fatal(s, err)
	}
}

func TestOutageWindow(t *testing.T) {
	start := time.Now()
	p := &infraProof{Down: start.Add(3 * time.Second), RestartRequested: start.Add(9 * time.Second), Restored: start.Add(10 * time.Second)}
	makeRows := func() []outageRequest {
		rows := make([]outageRequest, outageSeconds)
		for i := range rows {
			at := start.Add(time.Duration(i) * time.Second)
			rows[i] = outageRequest{Start: at, Accepted: at.Add(time.Millisecond), Completed: at.Add(300 * time.Millisecond)}
		}
		return rows
	}
	for _, failure := range []string{"missed arrival", "mismatched history", "missing completion"} {
		rows := makeRows()
		rows[4].Failure = failure
		stats := outageStats{Rate: 1, Samples: 1}
		if stats.evaluate(p, rows, "pg-restart") == nil {
			t.Fatal(failure)
		}
	}
	rows := makeRows()
	for i := 3; i < 10; i++ {
		rows[i].FirstError = "unavailable"
		rows[i].Accepted = p.Restored
		rows[i].Completed = p.Restored.Add(time.Second)
	}
	stats := outageStats{Rate: 1, Samples: 1}
	if err := stats.evaluate(p, rows, "pg-restart"); err != nil || stats.During != 6 || stats.DuringOK != 0 || stats.DuringCompleted != 0 || stats.FirstOK != outageSeconds-7 || stats.Verified != outageSeconds || stats.RecoveryMS != 1000 || stats.PendingPeak != 8 || stats.P99MS != 8000 {
		t.Fatal(stats, err)
	}
}

func TestOutageRequiresElectionBeforeRestart(t *testing.T) {
	now := time.Now()
	p := infraProof{Down: now, RestartRequested: now.Add(6 * time.Second), Restored: now.Add(9 * time.Second), Completed: now.Add(10 * time.Second), FirstEpoch: 1, FinalEpoch: 1, Claims: 1, Commits: 1, OldLeader: "nats2", NewLeader: "nats3", DuringOutage: true}
	for _, elected := range []time.Time{{}, now, p.RestartRequested, p.Restored} {
		p.Elected = elected
		if p.valid("nats-kill") {
			t.Fatal(elected)
		}
	}
	p.Elected = now.Add(5 * time.Second)
	if !p.valid("nats-kill") {
		t.Fatal(p)
	}
}

func TestOutageRedeliveryRequiresCompletedState(t *testing.T) {
	event := probe.Event{Point: "settled", Delivery: 2}
	for _, state := range []string{"", "failed", "running", "waiting_choice"} {
		event.SettledState = state
		if outageCompletion(event) {
			t.Fatal(event)
		}
	}
	event.SettledState = "completed"
	event.Delivery = 1
	if outageCompletion(event) {
		t.Fatal(event)
	}
	event.Delivery = 2
	event.Failure = "not_found"
	if outageCompletion(event) {
		t.Fatal(event)
	}
	event.Failure = ""
	if !outageCompletion(event) {
		t.Fatal(event)
	}
}
