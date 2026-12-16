package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestExperimentalScope(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--profile", "v3", "--recovery-only"},
		{"run", "--case", "F12-before", "--strategy", "immediate"},
		{"run", "--case", "graceful,F13", "--strategy", "immediate"},
		{"run", "--case", "graceful", "--strategy", "lease-tail"},
		{"run", "--case", "F13", "--strategy", "unknown"},
		{"run", "--case", "graceful,F13", "--strategy", "watch-first"},
		{"doctor", "--strategy", "immediate"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, args := range [][]string{{"run", "--case", "graceful"}, {"run", "--case", "graceful", "--strategy", "fixed"}} {
		s, err := parse(args)
		if err != nil || len(args) == 3 && s.Strategy != "production" || len(args) == 5 && s.Strategy != "fixed" {
			t.Fatal(args, err)
		}
	}
	if _, err := parse([]string{"run", "--case", "graceful", "--strategy", "watch-first"}); err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []string{"fixed", "lease-tail"} {
		s, err := parse([]string{"run", "--case", "F12-before,F12-after", "--strategy", strategy, "--recovery-only"})
		if err != nil || len(s.Tasks) != 2 || !s.RecoveryOnly {
			t.Fatal(err)
		}
	}
}

func TestPhaseEvidence(t *testing.T) {
	trial := newTrial(v2Task("abc", "F12-before"))
	at := time.Now()
	trial.confirm(at)
	trial.observe(probe.Event{Point: "F07", At: at.Add(-time.Second)})
	if trial.summary().validTakeover() || trial.summary().Progress != nil {
		t.Fatal("accepted pre-fault progress")
	}
	received := at.Add(time.Second)
	trial.observe(probe.Event{Point: "busy", Delivery: 2, ReceivedAt: &received, At: received.Add(time.Millisecond), Failure: "model_lease_held", FixedMS: 2000, DelayMS: 2000, CandidateMS: 800})
	trial.takeover = at.Add(3 * time.Second)
	trial.observe(probe.Event{Point: "claim", Delivery: 3, ReceivedAt: &trial.takeover, At: trial.takeover})
	trial.completed = at.Add(5 * time.Second)
	if trial.summary().validTakeover() {
		t.Fatal("missing progress")
	}
	trial.observe(probe.Event{Point: "model-commit", At: at.Add(4 * time.Second)})
	p := trial.summary()
	if !p.validTakeover() || p.Attempts != 2 || p.Failures["model_lease_held"] != 1 || p.TailApplied != 0 || p.MaxReductionMS != 1200 || !p.Redelivery.Equal(received) {
		t.Fatalf("%+v", p)
	}
	trial.completed = at
	if trial.summary().validTakeover() {
		t.Fatal("unordered stages")
	}
}

func TestCandidateBounds(t *testing.T) {
	for ms, want := range map[int]int{-1: 2000, 0: 2000, 1: 51, 990: 1040, 1999: 2000, 30000: 2000} {
		if got := probe.Candidate(time.Duration(ms)*time.Millisecond, 2*time.Second); got.Milliseconds() != int64(want) {
			t.Fatal(ms, got)
		}
	}
}

func TestObservedCompletionPrecedesLateWorkerNotification(t *testing.T) {
	trial := newTrial(v2Task("abc", "F10"))
	at := time.Now()
	trial.confirm(at)
	trial.completed = at.Add(2 * time.Second)
	owner := probe.Event{Point: "claim", At: at.Add(-time.Second), PID: 1, Delivery: 1}
	owner.Lease.Epoch = 1
	owner.Lease.Ref.UUID = "turn"
	trial.observe(owner)
	next := owner
	next.PID = 2
	next.At = at.Add(time.Second)
	next.Lease.Epoch = 2
	trial.observe(next)
	if trial.summary().Takeover != nil {
		t.Fatal("accepted first delivery")
	}
	next.Delivery = 2
	trial.observe(next)
	trial.observe(probe.Event{Point: "model-commit", At: trial.completed.Add(time.Millisecond)})
	p := trial.summary()
	if p.Takeover == nil || !p.Takeover.Equal(next.At) || !p.Progress.Equal(trial.completed) {
		t.Fatalf("%+v", p)
	}
}
