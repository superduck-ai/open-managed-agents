package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestStormEvidence(t *testing.T) {
	start := time.Now()
	exit, release := start.Add(time.Second), start.Add(3*time.Second)
	for _, old := range []bool{true, false} {
		r := &stormTurn{trial: newTrial(task("ab", stormProfile, 1)), sent: start}
		r.finalTurn = "turn"
		r.attempts.Add(1)
		first := probe.Event{Point: "claim", PID: 1, Route: "direct", At: start}
		first.Lease.Ref.UUID = r.finalTurn
		first.Lease.Epoch = 1
		claim := first
		claim.PID, claim.Route, claim.StreamSequence, claim.Delivery, claim.At = 3, "global", 1, 1, exit.Add(time.Second)
		if old {
			accepted := first
			accepted.Point = "accepted"
			r.observe(accepted)
			r.observe(first)
			claim.ResumeKind = db.HarnessTurnRecovery
			claim.Lease.Epoch++
		}
		r.observe(claim)
		commit := claim
		commit.Point = "model-commit"
		if old {
			commit.At = release.Add(time.Second)
		}
		r.observe(commit)
		ack := commit
		ack.Point = "global-ack"
		check := func(want bool) {
			t.Helper()
			if _, _, err := r.audit(3, old, exit, release); (err == nil) != want {
				t.Fatalf("old=%t want=%t err=%v", old, want, err)
			}
		}
		check(false)
		r.observe(ack)
		r.observe(commit)
		check(false)
		r.eventsSeen = r.eventsSeen[:len(r.eventsSeen)-1]
		if old {
			r.eventsSeen[2].ResumeKind = ""
			check(false)
			r.eventsSeen[2] = claim
			r.eventsSeen[1].Lease.Epoch++
			check(false)
			r.eventsSeen[1].Lease.Epoch--
		} else {
			r.eventsSeen[2].At = release
			check(false)
			r.eventsSeen[2] = ack
		}
		check(true)
	}
}

func TestStormPlan(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", "storm", "--case", "baseline"}); err == nil {
		t.Fatal("accepted mixed profile")
	}
	s, err := parse([]string{"run", "--profile", "storm", "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != stormProfile {
		t.Fatalf("storm plan: %v", err)
	}
	s.Results = []outcome{{ID: s.Tasks[0].ID, Fault: stormProfile, Hit: true}}
	if s.validate() == nil {
		t.Fatal("missing storm evidence")
	}
}

func TestStormDirectFallback(t *testing.T) {
	first := probe.Event{Route: "direct", Point: "claim"}
	first.Lease.Ref.UUID = "turn"
	published := first
	published.Point = "F02"
	busy := first
	busy.Route, busy.Point, busy.Delivery, busy.StreamSequence, busy.RemainingMS, busy.Failure = "global", "busy", 1, 9, 29935, "model_lease_held"
	settled := busy
	settled.Point, settled.Delivery, settled.Failure = "settled", 16, "invalid_state"
	events := acceptedEvents{"F02": {published}, "settled": {settled}}
	check := func(want bool) {
		t.Helper()
		if stormDirectEvidence(events, first) != want {
			t.Fatalf("expected evidence=%t", want)
		}
	}
	check(false)
	for i := range 15 {
		busy.Delivery = uint64(i + 1)
		events["busy"] = append(events["busy"], busy)
	}
	events["busy"][5].StreamSequence++
	check(false)
	events["busy"][5].StreamSequence--
	events["settled"][0].Lease.Ref.UUID = "other"
	check(false)
	events["settled"][0] = settled
	events["settled"][0].Failure = "database_error"
	check(false)
	events["settled"][0] = settled
	check(true)
	events["settled"][0].Failure = ""
	events["settled"][0].SettledState = "recovery_scheduled"
	check(true)
}

func TestQuotaLossPlan(t *testing.T) {
	for _, profile := range []string{"storm-load", "baseline"} {
		if _, err := parse([]string{"run", "--profile", profile, "--strategy", quotaLoss}); err == nil {
			t.Fatal(profile)
		}
	}
	if _, err := stormSlotOverlay("missing", quotaLoss); err == nil {
		t.Fatal("missing instrumentation")
	}
	if _, err := parse([]string{"run", "--profile", "storm", "--strategy", quotaLoss}); err != nil {
		t.Fatal(err)
	}
	src, err := instrument("../../internal/harnessworker/serve.go", false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []string{quotaLoss, quotaPair, "production"} {
		if _, err = stormSlotOverlay(src, strategy); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStormQuotaFallbacks(t *testing.T) {
	turns := make([]*stormTurn, 3)
	for i := range turns {
		turns[i] = &stormTurn{trial: newTrial(task("ab", stormProfile, 1))}
	}
	turns[0].observe(probe.Event{Point: "F02"})
	turns[0].observe(probe.Event{Point: "F02"})
	turns[1].observe(probe.Event{Point: "accepted"})
	if ok, err := checkStormFallbacks(turns, quotaPair); ok || err != nil {
		t.Fatal(ok, err)
	}
	turns[2].observe(probe.Event{Point: "F02"})
	if ok, err := checkStormFallbacks(turns, quotaLoss); ok || err == nil {
		t.Fatal(ok, err)
	}
	if ok, err := checkStormFallbacks(turns, quotaPair); !ok || err != nil {
		t.Fatal(ok, err)
	}
}
