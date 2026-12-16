package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestCompactProof(t *testing.T) {
	s, err := parse([]string{"run", "--profile", "compaction", "--seed", "42"})
	if err != nil || len(s.Tasks) != 3 || s.validate() == nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.ConvergedAt = &now
	for _, p := range s.Tasks {
		proof := compactProof{Prefix: 16, Through: 16, Requests: 1, Saves: 1, Resumed: 2, Events: []int{1, 1}, WriteUUID: "write", Digest: db.HarnessSummaryDigest(compaction.FrameSummary(p.checkpoint()))}
		switch p.Fault {
		case compactReply:
			proof.ReplyLost = true
		case compactQueue:
			proof.Queued = true
		case compactCrash:
			proof.TakenOver = true
			proof.Requests++
		}
		for _, change := range []func(*compactProof){
			func(q *compactProof) { q.Events = []int{0, 0} }, func(q *compactProof) { q.Events = []int{1, 2} }, func(q *compactProof) { q.Resumed-- }, func(q *compactProof) { q.Saves++ }, func(q *compactProof) { q.Requests++ }, func(q *compactProof) { q.Digest = "wrong" }, func(q *compactProof) { q.Through++ }, func(q *compactProof) { q.Queued = !q.Queued },
		} {
			bad := proof
			change(&bad)
			if bad.valid(p) {
				t.Fatal(p.Fault, bad)
			}
		}
		s.Results = append(s.Results, outcome{ID: p.ID, Fault: p.Fault, Hit: true, Compact: &proof})
	}
	if err = s.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCompactedTail(t *testing.T) {
	p := compactTask("abc", compactQueue)
	prefix := p.checkpoint() + " " + p.Inputs[compactPrefix]
	for _, extra := range []string{p.Inputs[compactPrefix], p.Inputs[compactPrefix+1], p.Expected[0], p.Inputs[1], p.checkpoint(), p.batchID(0), "applied-" + p.ID} {
		if p.validWindow(prefix+" "+extra, 1, compactPrefix, false) {
			t.Fatal("unexpected tail accepted")
		}
	}
	if !p.validWindow(prefix, 1, compactPrefix, false) || !p.validWindow(prefix+" "+p.Expected[compactPrefix]+" "+p.Inputs[compactPrefix+1], 1, compactPrefix+1, false) {
		t.Fatal("valid tail rejected")
	}
}

func TestCompactChain(t *testing.T) {
	p := chainTask("abc", compactCrash)
	a, b := boundary(2), boundary(2)+1
	tail := p.Inputs[a] + p.Expected[a] + p.Inputs[b] + p.Expected[b]
	prev := p.roundSummary(2)
	for _, text := range []string{tail, p.checkpoint() + tail, prev + prev + tail, prev + tail + p.Inputs[10], prev + p.Expected[a] + p.Inputs[a] + p.Inputs[b] + p.Expected[b], prev + tail + p.Expected[2], prev + tail + p.batchID(0)} {
		if p.validSummaryRequest(text, 3) {
			t.Fatal("corrupt history accepted")
		}
	}
	proof := compactProof{Prior: []int64{16, 20}, Prefix: 24, Through: 24, Digest: p.digest(3), Requests: 4, Saves: 3, Resumed: 6, Events: []int{3, 3}, WriteUUID: "write", TakenOver: true}
	for _, seq := range [][]int64{nil, {16}, {16, 16}, {16, 24}, {20, 16}} {
		bad := proof
		bad.Prior = seq
		if bad.valid(p) {
			t.Fatal(seq)
		}
	}
	if !proof.valid(p) || !p.validSummaryRequest(prev+tail, 3) {
		t.Fatal("valid chain rejected")
	}
}

func TestCompactCommitEvidence(t *testing.T) {
	s, err := parse([]string{"run", "--profile", compactCommit, "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].rounds() != 3 {
		t.Fatal(err)
	}
	p := s.Tasks[0]
	proof := compactProof{Prior: []int64{16, 22}, Prefix: 28, Through: 28, Digest: p.digest(3), Requests: 3, Saves: 3, Resumed: 6, Events: []int{3, 3}, WriteUUID: "write", TakenOver: true, CommittedBeforeKill: true}
	for _, ids := range [][]string{nil, {"a", "b"}, {"a", "b", "a"}, {"a", "", "c"}} {
		proof.CommittedEvents = ids
		if proof.valid(p) {
			t.Fatal(ids)
		}
	}
	proof.CommittedEvents = []string{"a", "b", "c"}
	for _, modify := range []func(*compactProof){
		func(v *compactProof) { v.CommittedBeforeKill = false },
		func(v *compactProof) { v.TakenOver = false },
		func(v *compactProof) { v.Requests++ },
		func(v *compactProof) { v.Events = []int{2, 2} },
	} {
		bad := proof
		modify(&bad)
		if bad.valid(p) {
			t.Fatal(bad)
		}
	}
	if !proof.valid(p) {
		t.Fatal(proof)
	}
}
