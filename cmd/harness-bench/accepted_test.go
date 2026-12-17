package main

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestAcceptedRequiresCompleteEvidence(t *testing.T) {
	for _, fault := range acceptedCases {
		t.Run(fault, func(t *testing.T) {
			r := acceptedFixture(fault)
			for i, e := range r.eventsSeen {
				trial := acceptedFixture(fault)
				trial.eventsSeen = slices.Delete(trial.eventsSeen, i, i+1)
				if err := trial.audit(); err == nil {
					t.Fatalf("accepted missing event %s", e.Point)
				}
			}
			duplicate := acceptedFixture(fault)
			for _, e := range r.eventsSeen {
				if e.Point == "model-commit" && e.Lease.Ref.UUID == r.turn {
					duplicate.observe(e)
				}
			}
			if duplicate.audit() == nil {
				t.Fatal("accepted duplicate commit")
			}
			replay := acceptedFixture(fault)
			replay.attempts.Add(1)
			if replay.audit() == nil {
				t.Fatal("accepted extra model call")
			}
			if err := r.audit(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func acceptedFixture(fault string) *acceptedRun {
	r := &acceptedRun{trial: newTrial(task("case", fault, 2)), turn: "target", owner: 10, proof: acceptedProof{WarmTurn: "warm"}}
	r.attempts.Store(2)
	now := time.Unix(100, 0)
	turn := "warm"
	add := func(point string, pid int, epoch int64) *probe.Event {
		now = now.Add(time.Millisecond)
		e := probe.Event{Point: point, PID: pid, At: now}
		e.Lease.Ref.UUID = turn
		e.Lease.Epoch = epoch
		r.eventsSeen = append(r.eventsSeen, e)
		return &r.eventsSeen[len(r.eventsSeen)-1]
	}
	global := func(point string, pid int, epoch int64) *probe.Event {
		e := add(point, pid, epoch)
		e.Route = "global"
		e.Delivery = 1
		e.StreamSequence = 7
		return e
	}
	global("claim", 10, 1)
	add("model-commit", 10, 1)
	add("global-ack", 10, 0)
	turn = r.turn
	add("direct-slot", 10, 0)
	if fault == acceptedLost {
		r.confirm(add("reply-suppressed", 10, 0).At)
	} else {
		add("accepted", 9, 0)
	}
	add("before-direct-claim", 10, 0)
	if fault == acceptedCrash {
		r.confirm(now)
		add("scan-published", 9, 0)
		global("claim", 11, 2)
		add("model-commit", 11, 2)
		add("global-ack", 11, 0)
		return r
	}
	add("claim", 10, 2).Route = "direct"
	add("direct-held", 10, 2)
	if fault == acceptedLost {
		add("F02", 9, 0)
		busy := global("busy", 11, 0)
		busy.RemainingMS = 29000
		busy.Failure = "model_lease_held"
		add("model-commit", 10, 2)
		add("direct-end", 10, 0).SettledState = "completed"
		settled := global("settled", 11, 0)
		settled.SettledState = "completed"
		settled.Delivery = 2
		add("duplicate-ack", 11, 0)
		return r
	}
	r.confirm(now)
	global("claim", 11, 3).ResumeKind = db.HarnessTurnRecovery
	r.proof.Resumed = now
	for _, action := range []string{"renew", "commit", "release"} {
		add("fenced-"+action, 10, 2)
	}
	add("direct-return", 10, 0)
	add("model-commit", 11, 3)
	add("global-ack", 11, 0)
	return r
}

func TestAcceptedProfile(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", "accepted", "--case", "F05"}); err == nil {
		t.Fatal("partial profile accepted")
	}
	s, err := parse([]string{"run", "--profile", "accepted"})
	if err != nil || len(s.Tasks) != 3 {
		t.Fatal(s, err)
	}
	for i, plan := range s.Tasks {
		if plan.Fault != acceptedCases[i] || plan.Turns != 2 {
			t.Fatal(plan)
		}
	}
	for _, path := range []string{"internal/codesessions/harness_turns.go", "internal/harnessworker/worker.go", "internal/harnessworker/serve.go"} {
		if _, err := acceptedOverlay(path, ""); err == nil {
			t.Fatal("missing anchor")
		}
		src, err := instrument("../../"+path, false, false)
		if err != nil {
			t.Fatal(err)
		}
		src, err = acceptedOverlay(path, src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = parser.ParseFile(token.NewFileSet(), path, src, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAcceptedRejectsWrongRecoveryAndStaleWriter(t *testing.T) {
	for _, tc := range []struct {
		fault, point string
		change       func(*probe.Event)
	}{
		{acceptedCrash, "scan-published", func(e *probe.Event) { e.Point = "F02" }},
		{acceptedLost, "busy", func(e *probe.Event) { e.Failure = "turn_queued" }},
		{acceptedLost, "settled", func(e *probe.Event) { e.StreamSequence++ }},
		{acceptedStale, "fenced-release", func(e *probe.Event) { e.Point = "accepted-release" }},
		{acceptedStale, "fenced-commit", func(e *probe.Event) { e.Lease.Epoch++ }},
		{acceptedStale, "model-commit", func(e *probe.Event) { e.PID = 10 }},
	} {
		r := acceptedFixture(tc.fault)
		for i, e := range r.eventsSeen {
			if e.Lease.Ref.UUID == r.turn && e.Point == tc.point {
				tc.change(&r.eventsSeen[i])
			}
		}
		if err := r.audit(); err == nil {
			t.Fatal(tc.fault, tc.point)
		}
	}
}
