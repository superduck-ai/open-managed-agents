package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestCanceledClaimRequiresRollbackEvidence(t *testing.T) {
	if _, err := parse([]string{"run", "--case", "claim-cancel,baseline"}); err == nil {
		t.Fatal("accepted mixed cancellation plan")
	}
	pending := probe.Event{PID: 1, Delivery: 1}
	failed := pending
	failed.ClaimPhase = "transaction"
	failed.Failure = "canceled"
	next := probe.Event{PID: 2, Route: "global", Delivery: 2, Lease: probe.Lease{Epoch: 1}}
	for _, change := range []func(*probe.Event, *probe.Event){
		func(f, n *probe.Event) { f.ClaimPhase = "commit" },
		func(f, n *probe.Event) { f.Failure = "other" },
		func(f, n *probe.Event) { f.PID = 2 },
		func(f, n *probe.Event) { n.PID = 1 },
		func(f, n *probe.Event) { n.Delivery = 1 },
		func(f, n *probe.Event) { n.Lease.Epoch = 2 },
		func(f, n *probe.Event) { n.Lease.Ref.UUID = "other" },
	} {
		f, n := failed, next
		change(&f, &n)
		if canceledClaimRecovered("claim-cancel", pending, f, n) {
			t.Fatal(f, n)
		}
	}
	if !canceledClaimRecovered("claim-cancel", pending, failed, next) {
		t.Fatal("missing recovery")
	}
	failed.ClaimPhase = "commit"
	failed.Lease.Epoch = 1
	if canceledClaimRecovered("claim-committed", pending, failed, next) {
		t.Fatal("accepted reused epoch")
	}
	next.Lease.Epoch = 2
	if canceledClaimRecovered("claim-committed", pending, failed, next) {
		t.Fatal("accepted obsolete turn redelivery")
	}
	next.Delivery = 1
	next.ResumeKind = "turn_recovery"
	if !canceledClaimRecovered("claim-committed", pending, failed, next) {
		t.Fatal("missing committed recovery")
	}
}
