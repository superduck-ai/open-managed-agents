package main

import (
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestCrashProfile(t *testing.T) {
	base := []string{"run", "--profile", "crash"}
	for _, args := range [][]string{nil, {"--rps", "0"}, {"--rps", "6", "--strategy", "api-only"}, {"--rps", "6", "--case", "rolling"}, {"--rps", "6", "--rounds", "0"}} {
		if _, err := parse(append(base, args...)); err == nil {
			t.Fatal(args)
		}
	}
	s, err := parse(append(base, "--rps", "6", "--rounds", "1"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, p := range s.Tasks {
		names = append(names, p.Fault)
	}
	if !slices.Equal(names, crashCases) || s.Rate != 6 {
		t.Fatal(s)
	}
}

func TestCrashClaims(t *testing.T) {
	a := probe.Event{Point: "claim", PID: 1, Delivery: 1, At: time.Now()}
	a.Lease.Ref.UUID = "turn"
	a.Lease.Epoch = 1
	b := a
	b.PID = 2
	b.Delivery = 8
	b.Lease.Epoch = 2
	b.At = a.At.Add(31 * time.Second)
	commit := b
	commit.Point = "model-commit"
	busy := b
	busy.Point = "busy"
	busy.Delivery = 2
	busy.RemainingMS = 15000
	busy.At = a.At.Add(15 * time.Second)
	busy.ReceivedAt = &busy.At
	early := b
	early.At = a.At.Add(29 * time.Second)
	if _, err := crashEvidence([]probe.Event{a, busy, early, commit}, []probe.Event{a, early}); err == nil {
		t.Fatal("accepted early takeover")
	}
	for _, events := range [][]probe.Event{{a, b, commit}, {a, busy, b}, {a, busy, b, commit, commit}, {a, busy, commit, b}} {
		if _, err := crashEvidence(events, []probe.Event{a, b}); err == nil {
			t.Fatal(events)
		}
	}
	if _, err := crashEvidence([]probe.Event{a, busy, b, commit}, []probe.Event{a, b}); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedCrashNeedsContinuousOwnership(t *testing.T) {
	now := time.Now()
	first, second := now.Add(30*time.Second), now.Add(61*time.Second)
	r := outcome{Fault: "crash-repeat", Phases: &phases{Attempts: 3, Fault: &now, Redelivery: &first, Takeover: &second, Progress: &second, Completed: &second}, Replacements: []replacement{
		{"w1", 1, 4, now, now, first}, {"w2", 2, 5, first, first, second},
	}, Crashes: []crashStep{{1, 2, 1, 2, 1, 9, 7, first, false}, {2, 3, 2, 3, 9, 17, 7, second, false}}}
	r.Crashes[1].Epoch = 1
	if r.validCrash() {
		t.Fatal("accepted disconnected epochs")
	}
	r.Crashes[1].Epoch = 2
	if !r.validCrash() {
		t.Fatal("rejected repeated crash")
	}
	r.Crashes[1].NextDelivery = 1
	if r.validCrash() {
		t.Fatal("accepted reset on same message")
	}
	r.Crashes[1].RecoveryWake = true
	if !r.validCrash() {
		t.Fatal("rejected new recovery message")
	}
	r.Crashes[1].NextDelivery = 0
	if r.validCrash() {
		t.Fatal("accepted missing recovery delivery")
	}
}

func TestCrashLoadCountsLongRecoveries(t *testing.T) {
	now := time.Now()
	w := windowStats("rolling", now, now.Add(time.Minute), []arrival{{Start: now, End: now.Add(31 * time.Second)}, {Start: now, End: now.Add(30 * time.Second)}}, nil)
	if w.Over30s != 1 || w.Succeeded != 2 {
		t.Fatal(w)
	}
}
