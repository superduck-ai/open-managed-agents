package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestPartitionPlan(t *testing.T) {
	for _, extra := range [][]string{{"--strategy", "fixed"}, {"--case", "rolling"}, {"--rps", "2"}, {"--rounds", "2"}, {"--recovery-only"}} {
		if _, err := parse(append([]string{"run", "--profile", "partition"}, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse([]string{"run", "--profile", "partition"})
	if err != nil || len(s.Tasks) != 3 {
		t.Fatal(s, err)
	}
	for i, p := range s.Tasks {
		if p.Fault != partitionCases[i] || p.Turns != 1 {
			t.Fatal(p)
		}
	}
}

func TestPartitionCutsActiveAndNewConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		for {
			c, e := server.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	link, err := openLink(server.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	exchange := func(c net.Conn) bool {
		deadline, _ := ctx.Deadline()
		_ = c.SetDeadline(deadline)
		if _, err := c.Write([]byte("a")); err != nil {
			return false
		}
		var data [1]byte
		_, err := io.ReadFull(c, data[:])
		return err == nil && data[0] == 'a'
	}
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp", link.addr(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	old := dial()
	if !exchange(old) {
		t.Fatal("initial link failed")
	}
	if link.cut() != 1 || exchange(old) || exchange(dial()) || link.denied() == 0 {
		t.Fatal("partition bypassed")
	}
	link.heal()
	if !exchange(dial()) {
		t.Fatal("failed to reconnect")
	}
}

func TestPartitionProofRequiresObservedRelease(t *testing.T) {
	now := time.Now()
	p := partitionProof{Owner: 1, Next: 2, Epoch: 1, NextEpoch: 2, NATSClosed: 1, NATSDenied: 2, Cut: now, Takeover: now.Add(15 * time.Second), Restored: now.Add(16 * time.Second), Released: true, Fenced: []string{"renew", "commit", "release"}, Commits: 1}
	if p.valid("partition-nats") {
		t.Fatal("missing release timestamp")
	}
	p.ReleaseObserved = &p.Restored
	if p.valid("partition-nats") {
		t.Fatal("late release")
	}
	p.ReleaseObserved = observed(now.Add(5 * time.Second))
	if !p.valid("partition-nats") {
		t.Fatal("verified release rejected")
	}
}

func TestPartitionRejectsFalseFenceEvidence(t *testing.T) {
	owner := probe.Event{PID: 1, At: time.Now()}
	owner.Lease.Epoch = 1
	for _, bad := range []string{"error-commit", "accepted-commit", "wrong-pid", "wrong-lease", "early", ""} {
		tr := newTrial(task("test", "partition-both", 1))
		tr.partition = &partitionProof{Restored: owner.At, Takeover: owner.At}
		for _, action := range []string{"renew", "commit", "release"} {
			e := owner
			e.Point = "fenced-" + action
			if action == "commit" {
				switch bad {
				case "wrong-pid":
					e.PID++
				case "wrong-lease":
					e.Lease.Epoch++
				case "early":
					e.At = e.At.Add(-time.Second)
				case "":
				default:
					e.Point = bad
				}
			}
			tr.events <- e
		}
		if err := tr.waitFences(t.Context(), owner); (err != nil) != (bad != "") {
			t.Fatalf("unexpected result for %s: %v", bad, err)
		}
	}
}

func TestPartitionRejectsStaleOrDuplicateCommits(t *testing.T) {
	now := time.Now()
	owner := probe.Event{PID: 1, Point: "claim", Delivery: 1, At: now}
	owner.Lease.Epoch = 1
	next := owner
	next.PID = 2
	next.Lease.Epoch = 2
	next.Delivery = 3
	next.At = now.Add(31 * time.Second)
	heartbeat := owner
	heartbeat.Point = "partition-renew-failed"
	heartbeat.At = now.Add(5 * time.Second)
	busy := probe.Event{Point: "busy", Delivery: 2, RemainingMS: 15000, ReceivedAt: observed(now.Add(15 * time.Second)), At: now.Add(16 * time.Second)}
	commit := next
	commit.Point = "model-commit"
	stale := commit
	stale.PID = 1
	stale.Lease = owner.Lease
	for _, writes := range [][]probe.Event{nil, {stale}, {commit, commit}, {commit}} {
		p := partitionProof{Owner: 1, Next: 2, Epoch: 1, NextEpoch: 2, Cut: now, Restored: next.At.Add(time.Second), Takeover: next.At, NATSClosed: 1, NATSDenied: 1, PGClosed: 1, PGDenied: 1, Fenced: []string{"renew", "commit", "release"}}
		events := append([]probe.Event{owner, heartbeat, busy, next}, writes...)
		err := p.audit("partition-both", events, owner, next)
		if (err == nil) != (len(writes) == 1 && writes[0].PID == 2) {
			t.Fatalf("unexpected commit result: %v", err)
		}
	}
}
