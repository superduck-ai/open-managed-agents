package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestInfraWriter(t *testing.T) {
	a := probe.Event{Point: "claim", PID: 1, Delivery: 1}
	a.Lease.Ref.UUID = "turn"
	a.Lease.Epoch = 1
	b := a
	b.Delivery++
	b.Lease.Epoch++
	commit := b
	commit.Point = "model-commit"
	stale := commit
	stale.Lease = a.Lease
	wrong := commit
	wrong.PID++
	check := func(events ...probe.Event) error {
		tr := &trial{infra: &infraProof{}}
		tr.eventsSeen = events
		return tr.verifyWriter(a)
	}
	for _, events := range [][]probe.Event{{a}, {a, b, stale}, {a, b, wrong}, {a, b, commit, commit}, {a, a, stale}, {a, stale, b}, {commit}} {
		if check(events...) == nil {
			t.Fatal(events)
		}
	}
	if err := check(a, b, commit); err != nil {
		t.Fatal(err)
	}
}

func TestInfraEvidence(t *testing.T) {
	args := []string{"run", "--profile", "infra"}
	for _, flags := range [][]string{{"--case", "nats-election"}, {"--strategy", "fixed"}, {"--recovery-only"}, {"--rps", "1"}} {
		if _, err := parse(append(args, flags...)); err == nil {
			t.Fatal(flags)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 3 {
		t.Fatal(s, err)
	}
	now := time.Now()
	for i, task := range s.Tasks {
		if task.Fault != infraCases[i] || task.Turns != 1 {
			t.Fatal(task)
		}
		p := &infraProof{Claims: 1, Commits: 1, FirstEpoch: 1, FinalEpoch: 1, Down: now, RestartRequested: now.Add(6 * time.Second), Completed: now.Add(time.Second), Restored: now.Add(7 * time.Second)}
		if p.valid(task.Fault) {
			t.Fatal(task)
		}
		r := outcome{ID: task.ID, Fault: task.Fault, Hit: true, Infra: p, CanaryMS: []int64{300}}
		switch task.Fault {
		case "pg-restart":
			p.Completed = now.Add(8 * time.Second)
			p.Claims, p.FinalEpoch = 2, 2
			p.BeforePG, p.AfterPG = 2, 2
			if p.valid(task.Fault) {
				t.Fatal("unchanged postmaster")
			}
			p.AfterPG++
		case "nats-election":
			p.OldLeader, p.NewLeader = "nats1", "nats1"
			if p.valid(task.Fault) {
				t.Fatal("unchanged leader")
			}
			p.NewLeader = "nats2"
		case "redis-unavailable":
			p.DuringOutage = true
			p.Completed = p.Restored
			if p.valid(task.Fault) {
				t.Fatal("late completion")
			}
			p.Completed = now.Add(time.Second)
			r.CanaryMS = append(r.CanaryMS, 100)
		}
		s.Results = append(s.Results, r)
	}
	if s.validate() == nil {
		t.Fatal("missing drain")
	}
	s.ConvergedAt = &now
	if err = s.validate(); err != nil {
		t.Fatal(err)
	}
}
