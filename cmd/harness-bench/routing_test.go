package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestRecoveryEvidence(t *testing.T) {
	old := probe.Event{PID: 10, Route: "direct"}
	old.Lease.Ref.UUID = "original"
	old.Lease.Epoch = 2
	next := old
	next.Route = "global"
	next.PID++
	next.Lease.Epoch++
	next.StreamSequence = 1
	next.Delivery = 1
	if isTakeover(old, next) {
		t.Fatal("unrelated delivery")
	}
	next.ResumeKind = db.HarnessTurnRecovery
	for _, change := range []func(*probe.Event){
		func(e *probe.Event) { e.Lease.Ref.UUID = "other" },
		func(e *probe.Event) { e.PID = old.PID },
		func(e *probe.Event) { e.Lease.Epoch-- },
		func(e *probe.Event) { e.StreamSequence = 0 },
		func(e *probe.Event) { e.Delivery = 0 },
	} {
		wrong := next
		change(&wrong)
		if isTakeover(old, wrong) {
			t.Fatal(wrong)
		}
	}
	if !isTakeover(old, next) {
		t.Fatal("missing recovery")
	}
}

func TestDirectSettlementEvidence(t *testing.T) {
	claim := probe.Event{PID: 11, Route: "direct", Point: "claim"}
	claim.Lease.Ref.UUID = "turn"
	claim.Lease.Epoch = 2
	commit := claim
	commit.Point = "model-commit"
	end := claim
	end.Point = "direct-end"
	end.SettledState = "completed"
	audit := func(first, last probe.Event) error {
		p := lossProof{ModelCalls: 1, Settlement: &settlementProof{Input: 10, Output: 5}}
		return p.auditSettlement("baseline", "turn", []probe.Event{first, commit, last})
	}
	wrong := claim
	wrong.StreamSequence = 1
	if audit(wrong, end) == nil {
		t.Fatal("accepted fabricated sequence")
	}
	wrong = end
	wrong.Point = "ack-confirmed"
	if audit(claim, wrong) == nil {
		t.Fatal("accepted fabricated ACK")
	}
	if err := audit(claim, end); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryClaimIsNotStreamRedelivery(t *testing.T) {
	tr := newTrial(v2Task("id", stickyRecovery))
	at := time.Now()
	tr.confirm(at)
	before, after := at.Add(-time.Second), at.Add(time.Second)
	claim := probe.Event{Point: "claim", PID: 1, Route: "direct", ReceivedAt: &before, At: before}
	claim.Lease.Ref.UUID = "turn"
	claim.Lease.Epoch = 3
	tr.observe(claim)
	claim.Route = "global"
	claim.ResumeKind = db.HarnessTurnRecovery
	claim.StreamSequence = 1
	claim.Delivery = 1
	claim.PID = 2
	claim.Lease.Epoch = 4
	claim.At = after
	claim.ReceivedAt = &after
	tr.observe(claim)
	tr.observe(probe.Event{Point: "model-commit", At: after.Add(time.Millisecond)})
	tr.completed = after.Add(2 * time.Millisecond)
	p := tr.summary()
	if !p.validTakeover() || p.Redelivery != nil || p.RecoveryReceived == nil || !p.RecoveryReceived.Equal(after) || p.DirectClaims != 1 || p.GlobalClaims != 1 || p.RecoveryClaims != 1 {
		t.Fatal(p)
	}
}

func TestLeaseBlockAcrossRecoveryWake(t *testing.T) {
	old := probe.Event{Point: "claim", PID: 1, Route: "global", StreamSequence: 1, Delivery: 1, At: time.Now()}
	old.Lease.Ref.UUID = "turn"
	old.Lease.Epoch = 1
	block := old
	block.Point = "busy"
	block.Delivery = 9
	block.At = old.At.Add(29 * time.Second)
	block.ReceivedAt = &block.At
	block.RemainingMS = 1000
	next := old
	next.PID = 2
	next.Lease.Epoch++
	next.ResumeKind = db.HarnessTurnRecovery
	next.At = old.At.Add(31 * time.Second)
	for _, change := range []func(*probe.Event, *probe.Event){
		func(b, n *probe.Event) { b.StreamSequence++ },
		func(b, n *probe.Event) { b.Lease.Ref.UUID = "other" },
		func(b, n *probe.Event) { b.Delivery = 1 },
		func(b, n *probe.Event) { b.RemainingMS = 3000 },
		func(b, n *probe.Event) { n.Lease.Epoch-- },
		func(b, n *probe.Event) { n.Lease.Ref.UUID = "other" },
		func(b, n *probe.Event) { n.StreamSequence = 0 },
		func(b, n *probe.Event) { n.ResumeKind = ""; n.Delivery = b.Delivery },
	} {
		b, n := block, next
		change(&b, &n)
		if verifyLeaseBlock(old, b, n) == nil {
			t.Fatal("invalid recovery evidence", b, n)
		}
	}
	if err := verifyLeaseBlock(old, block, next); err != nil {
		t.Fatal(err)
	}
	commit := next
	commit.Point = "model-commit"
	steps, err := crashEvidence([]probe.Event{old, block, next, commit}, []probe.Event{old, next})
	if err != nil || len(steps) != 1 {
		t.Fatal(steps, err)
	}
}
func TestDirectSettlementStrategy(t *testing.T) {
	for _, profile := range []string{"response-loss", "storm", "v3", "settlement", "ledger", "ledger-priced"} {
		_, err := parse([]string{"run", "--profile", profile, "--strategy", "direct"})
		want := profile == "settlement" || profile == "ledger" || profile == "ledger-priced"
		if (err == nil) != want {
			t.Fatalf("%s: %v", profile, err)
		}
	}
}
