package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestQuorumProof(t *testing.T) {
	now := time.Now()
	at := func(n int) time.Time { return now.Add(time.Duration(n) * time.Second) }
	q := quorumProof{BeforeSeq: 1, AfterSeq: 2, Second: "nats2", Survivor: "nats3", Killed: at(2), Pending: at(33), Unavailable: 2, Direct: 10, Stale: 10, Cold: 10}
	p := infraProof{OldLeader: "nats1", NewLeader: "nats3", Down: now, RestartRequested: at(34), Restored: at(39), FirstEpoch: 1, FinalEpoch: 2, Claims: 2, Commits: 1, Completed: at(41)}
	for _, bad := range []func(*quorumProof){
		func(c *quorumProof) { c.AfterSeq = 1 },
		func(c *quorumProof) { c.Second = "nats1" },
		func(c *quorumProof) { c.Unavailable = 1 },
		func(c *quorumProof) { c.Pending = at(35) },
		func(c *quorumProof) { c.Killed = at(34) },
		func(c *quorumProof) { c.Direct = 0 },
		func(c *quorumProof) { c.Stale = 0 },
		func(c *quorumProof) { c.Cold = 0 },
	} {
		c := q
		bad(&c)
		p.Quorum = &c
		if p.valid(quorumFault) {
			t.Fatal(c)
		}
	}
	p.Quorum = &q
	if !p.valid(quorumFault) {
		t.Fatal(p)
	}
}

func TestQuorumPlan(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", "infra", "--strategy", "quorum"}); err == nil {
		t.Fatal("accepted wrong profile")
	}
	s, err := parse([]string{"run", "--profile", "infra-load", "--strategy", "quorum", "--rps", "6"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != quorumFault || s.validate() == nil {
		t.Fatal(s, err)
	}
}

func TestQuorumDirectCompletion(t *testing.T) {
	claim := probe.Event{Route: "direct", PID: 7}
	done := probe.Event{Point: "direct-end", Route: "direct", PID: 7, SettledState: "completed"}
	for _, bad := range []func(*probe.Event){
		func(e *probe.Event) { e.PID++ }, func(e *probe.Event) { e.SettledState = "running" }, func(e *probe.Event) { e.StreamSequence = 5 }, func(e *probe.Event) { e.Failure = "failed" }, func(e *probe.Event) { e.Point = "F07" },
	} {
		e := done
		bad(&e)
		if quorumDelivery(claim, e) {
			t.Fatal(e)
		}
	}
	if !quorumDelivery(claim, done) {
		t.Fatal(done)
	}
}

func TestQuorumInflightHandoff(t *testing.T) {
	initial := probe.Event{Point: "claim", Route: "direct", PID: 1}
	initial.Lease.Ref.UUID = "turn"
	initial.Lease.Epoch = 1
	next := initial
	next.PID = 2
	next.Lease.Epoch++
	next.Route = "global"
	next.ResumeKind = "turn_recovery"
	next.StreamSequence = 12
	next.Delivery = 1
	done := probe.Event{Point: "F07", PID: 2}
	done.Lease.Ref = initial.Lease.Ref
	other := next
	other.Lease.Ref.UUID = "other"
	first, last := outageWriters([]probe.Event{initial, next, other, done}, "turn")
	if quorumDelivery(first, done) || !recoveryWake(first, last) || !quorumDelivery(last, done) {
		t.Fatal(first, last)
	}
}
