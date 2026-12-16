package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestRollingPlan(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--rounds", "2"},
		{"run", "--profile", "rolling", "--rounds", "0"},
		{"run", "--profile", "rolling", "--rounds", "-1"},
		{"run", "--profile", "rolling", "--case", "rolling"},
		{"run", "--profile", "rolling", "--strategy", "fixed"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatal(args)
		}
	}
	s, err := parse([]string{"run", "--profile", "rolling", "--rounds", "3"})
	if err != nil || len(s.Tasks) != 3 {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, p := range s.Tasks {
		if p.Fault != "rolling" || p.Turns != 1 || seen[p.ID] {
			t.Fatal(p)
		}
		seen[p.ID] = true
	}
}

func TestRollingProof(t *testing.T) {
	now := time.Now()
	steps := []replacement{{"w1", 1, 4, now, now, now}, {"w2", 2, 5, now, now, now}, {"w3", 3, 6, now, now, now}}
	if validRoll(steps[:2], 2) || validRoll(steps, 7) {
		t.Fatal("missing replacement or owner")
	}
	for _, bad := range []replacement{{"w1", 2, 5, now, now, now}, {"w2", 2, 2, now, now, now}, {"w2", 2, 5, now, now, now.Add(time.Second)}, {"w2", 1, 5, now, now, now}} {
		copySteps := append([]replacement{}, steps...)
		copySteps[1] = bad
		if validRoll(copySteps, 2) {
			t.Fatal(bad)
		}
	}
	if !validRoll(steps, 2) {
		t.Fatal(steps)
	}
}

func TestRollingContinuity(t *testing.T) {
	s := suite{Rounds: 2, Samples: make([]resources, 4), Results: []outcome{
		{Fault: "rolling", Replacements: []replacement{{New: 4}, {New: 5}, {New: 6}}},
		{Fault: "rolling", Replacements: []replacement{{Old: 4}, {Old: 7}, {Old: 6}}},
	}}
	if s.validateRotations() == nil {
		t.Fatal("unexpected replacement between rounds")
	}
	s.Results[1].Replacements[1].Old = 5
	if err := s.validateRotations(); err != nil {
		t.Fatal(err)
	}
}

func TestRollingCommitEvidence(t *testing.T) {
	now := time.Now()
	tr := newTrial(v2Task("abc", "rolling"))
	tr.replacements = []replacement{{"w1", 1, 4, now, now, now}, {"w2", 2, 5, now, now, now}, {"w3", 3, 6, now, now, now}}
	tr.shutdown = &shutdownTrace{Owner: 1, Next: 2}
	owner := probe.Event{Point: "claim", PID: 1}
	next := probe.Event{Point: "claim", PID: 2}
	commit := probe.Event{Point: "model-commit", PID: 2}
	for _, events := range [][]probe.Event{{owner, next}, {owner, next, commit, commit}, {owner, next, commit, next}, {owner, next, {Point: "model-commit", PID: 1}}} {
		tr.eventsSeen = events
		if tr.verifyRoll(owner) == nil {
			t.Fatal(events)
		}
	}
	tr.eventsSeen = []probe.Event{owner, next, commit}
	if err := tr.verifyRoll(owner); err != nil {
		t.Fatal(err)
	}
}
