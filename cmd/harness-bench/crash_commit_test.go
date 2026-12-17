package main

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestCrashCommitEvidence(t *testing.T) {
	now := time.Now()
	owner := probe.Event{PID: 10, Point: "claim", At: now}
	owner.Lease.Ref.UUID = "turn"
	owner.Lease.Epoch = 2
	commit := owner
	commit.Point = "model-commit"
	stale := commit
	stale.Lease.Epoch--
	wrong := commit
	wrong.PID++
	exit := now.Add(time.Second)
	tr := newTrial(task("id", "baseline", 1))
	tr.finalTurn = "turn"
	tr.CrashLoad = true
	for _, tc := range []struct {
		events []probe.Event
		epoch  int64
		killed time.Time
	}{
		{nil, 2, exit}, {[]probe.Event{owner}, 1, exit}, {[]probe.Event{owner}, 2, time.Time{}}, {[]probe.Event{owner}, 2, now.Add(-time.Second)},
		{[]probe.Event{owner, commit}, 3, exit}, {[]probe.Event{owner, stale}, 2, exit}, {[]probe.Event{owner, wrong}, 2, exit}, {[]probe.Event{owner, commit, commit}, 2, exit},
	} {
		tr.eventsSeen = tc.events
		tr.finalEpoch = tc.epoch
		if _, err := tr.commitEvidence(func(int) time.Time { return tc.killed }); err == nil {
			t.Fatalf("accepted invalid evidence %+v", tc)
		}
	}
	tr.finalEpoch = 2
	tr.eventsSeen = []probe.Event{owner}
	if _, err := tr.commitEvidence(func(pid int) time.Time {
		if pid != 10 {
			t.Fatal(pid)
		}
		return exit
	}); err != nil || !tr.writer.Recovered {
		t.Fatal(err)
	}
	tr.eventsSeen = append(tr.eventsSeen, commit)
	if _, err := tr.commitEvidence(nil); err != nil || tr.writer.Recovered {
		t.Fatal(err)
	}
}

func TestCrashInputBarrier(t *testing.T) {
	s := &simulator{inputReady: make(chan chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.beforeInput(ctx) }()
	select {
	case <-time.After(time.Second):
		t.Fatal("missing prepared input")
	case <-s.inputReady:
		cancel()
	}
	if <-done != context.Canceled {
		t.Fatal("cancellation ignored")
	}
}

func TestCrashCommitGapRequiresMatchingExit(t *testing.T) {
	exit := time.Now()
	r := outcome{Fault: "crash-all", Withheld: "a", Replacements: []replacement{{Old: 5, Exit: exit}}}
	a := arrival{ID: "a", Writer: &commitWriter{Recovered: true, PID: 4, Exit: &exit}}
	if verifiedGap(r, []arrival{a}) {
		t.Fatal("wrong writer")
	}
	a.Writer.PID = 5
	r.Replacements[0].Exit = exit.Add(time.Second)
	if verifiedGap(r, []arrival{a}) {
		t.Fatal("unrelated exit")
	}
	r.Replacements[0].Exit = exit
	if !verifiedGap(r, []arrival{a}) {
		t.Fatal("missing verified gap")
	}
}
