package main

import (
	"context"
	"testing"
	"time"
)

func TestF10RejectsMissingOverlap(t *testing.T) {
	p := v2Task("abc", "F10")
	s := suite{Tasks: []plan{p}, Results: []outcome{{ID: p.ID, Fault: p.Fault, Hit: true}}}
	if s.validate() == nil {
		t.Fatal("accepted F10 without overlapping requests")
	}
}

func TestF10RejectsSerialOrCancelledCalls(t *testing.T) {
	for _, ids := range [][]string{{"abc-a"}, {"abc-a", "abc-a"}, {"abc-a", "abc-b"}} {
		tr := newTrial(v2Task("abc", "F10"))
		ctx, cancel := context.WithCancel(t.Context())
		for _, id := range ids {
			tr.arrivals <- lookupRequest{id: id, ctx: ctx, entered: time.Now(), resume: make(chan struct{})}
		}
		if len(ids) == 2 && ids[1] == "abc-b" {
			cancel()
		}
		wait, stop := context.WithTimeout(t.Context(), 25*time.Millisecond)
		if _, _, err := tr.waitLookups(wait); err == nil {
			t.Errorf("accepted invalid requests %v", ids)
		}
		stop()
		cancel()
	}
}

func TestF10RejectsEarlyRelease(t *testing.T) {
	now := time.Now()
	proof := parallelProof{AEntered: now, BEntered: now, AReleased: now.Add(time.Second), AObserved: now.Add(2 * time.Second), OwnerStopped: now.Add(3 * time.Second), BReleased: now.Add(4 * time.Second)}
	serial := proof
	serial.BEntered = serial.AReleased
	early := proof
	early.BReleased = early.AObserved
	if serial.valid() || early.valid() || !proof.valid() {
		t.Fatal("incorrect F10 event ordering")
	}
}

func TestF10LookupsHeldIndependently(t *testing.T) {
	tr := newTrial(v2Task("abc", "F10"))
	defer tr.release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	sim := simulator{log: &ledger{dir: t.TempDir()}}
	tr.allowed.Store(true)
	finished := make(chan string, 2)
	for _, id := range []string{"abc-b", "abc-a"} {
		go func() {
			if sim.apply(ctx, tr, operation{ID: id}) {
				finished <- id
			}
		}()
	}
	a, b, err := tr.waitLookups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = checkEffects(tr.plan, sim.effects.forCase(tr.ID)); err != nil {
		t.Fatal(err)
	}
	for _, req := range []lookupRequest{a, b} {
		select {
		case id := <-finished:
			t.Fatalf("%s finished early", id)
		default:
		}
		if err = req.release(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-finished:
			if id != req.id {
				t.Fatal(id)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
