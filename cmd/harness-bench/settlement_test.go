package main

import (
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"testing"
)

func TestSettlementRejectsStaleWriterAndMissingUsage(t *testing.T) {
	first := probe.Event{Point: "claim", PID: 10, StreamSequence: 7, Delivery: 1}
	first.Lease.Ref.UUID = "turn"
	first.Lease.Epoch = 1
	rollback := first
	rollback.Point = "model-rollback"
	second := first
	second.Delivery++
	second.Lease.Epoch++
	commit := second
	commit.Point = "model-commit"
	before := second
	before.Point = "F07"
	ack := second
	ack.Point = "ack-confirmed"
	events := []probe.Event{first, rollback, second, commit, before, ack}
	bad := append([]probe.Event(nil), events...)
	bad[3].Lease = first.Lease
	check := func(events []probe.Event, input int64) error {
		p := lossProof{ModelCalls: 2, Settlement: &settlementProof{Input: input, Output: 10}}
		return p.auditSettlement("rollback-once", "turn", events)
	}
	if check(bad, 20) == nil || check(events, 10) == nil || check(events[1:], 20) == nil {
		t.Fatal("invalid proof accepted")
	}
	if err := check(events, 20); err != nil {
		t.Fatal(err)
	}
}

func TestSettlementPlan(t *testing.T) {
	args := []string{"run", "--profile", settlementProfile}
	if _, err := parse(append(args, "--case", "F07")); err == nil {
		t.Fatal("accepted subset")
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 5 || s.validate() == nil {
		t.Fatal(s, err)
	}
	for i, p := range s.Tasks {
		if p.Fault != settlementCases[i] || p.Turns != 1 {
			t.Fatal(p)
		}
	}
}

func TestSettlementBudgetSeparatesRecoveryFromExtraCalls(t *testing.T) {
	p := lossProof{Settlement: &settlementProof{Input: 40, Output: 20, Rollbacks: 3, Epochs: []int64{1, 2, 3, 4}, Deliveries: []uint64{1, 2, 3, 4}}, Claims: 4, ModelCalls: 4, StreamSequence: 3, Commits: 1, Sequence: []string{"claim", "model-rollback", "claim", "model-rollback", "claim", "model-rollback", "claim", "model-commit", "F07", "ack-confirmed"}}
	if p.checkCallBudget() == nil || !p.validSettlement("rollback-sustained") {
		t.Fatal("failed to distinguish cost and recovery")
	}
	p.Sequence = []string{"claim", "model-rollback", "model-rollback", "model-rollback", "model-commit", "F07", "ack-confirmed"}
	p.Claims, p.ModelCalls = 1, 1
	p.Settlement.Input, p.Settlement.Output = 10, 5
	p.Settlement.Epochs, p.Settlement.Deliveries = []int64{1}, []uint64{1}
	if p.checkCallBudget() != nil || !p.validSettlement("rollback-sustained") {
		t.Fatal("same-writer settlement retry rejected")
	}
}

func TestSettlementOverlayRejectsMissingAnchors(t *testing.T) {
	for _, path := range []string{outageCommitPath, "internal/db/cloud_harness_turns.go"} {
		if _, err := settlementOverlay(path, ""); err == nil {
			t.Fatal(path)
		}
	}
}

func TestSettlementLimitRequiresFailedCommitAndAck(t *testing.T) {
	p := lossProof{StreamSequence: 1, Claims: 1, ModelCalls: 1, Settlement: &settlementProof{Input: 10, Output: 5, Epochs: []int64{1}, Deliveries: []uint64{1}, Rollbacks: 4, FailedCommits: 1}, Sequence: []string{"claim", "model-rollback", "model-rollback", "model-rollback", "model-rollback", "terminal-commit"}}
	if p.validSettlement(rollbackLimit) {
		t.Fatal("missing ACK")
	}
	p.Sequence = append(p.Sequence, "failed-ack")
	if !p.validSettlement(rollbackLimit) {
		t.Fatal(p)
	}
	p.Commits = 1
	if p.validSettlement(rollbackLimit) {
		t.Fatal("success and failure committed together")
	}
}
