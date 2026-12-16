package main

import (
	"testing"
	"time"
)

func TestWebhookProofRejectsLoss(t *testing.T) {
	s, err := parse([]string{"run", "--profile", hookProfile, "--seed", "42"})
	if err != nil || len(s.Tasks) != 4 || s.validate() == nil {
		t.Fatal(err)
	}
	for i, p := range s.Tasks {
		if p.Fault != hookCases[i] || p.Turns != 1 {
			t.Fatal(p)
		}
	}
	p := hookProof{Session: "session", IdleEvent: "idle", Redelivered: true, Empty: true}
	if p.validate(hookGap) == nil {
		t.Fatal("unqueued event accepted")
	}
	now := time.Now()
	p.Published, p.EventID, p.Effects = 1, "e", 1
	p.Statuses = []int{503, 204}
	p.Attempts = []time.Time{now, now.Add(6 * time.Second)}
	p.OldPID, p.NewPID = 42, 43
	for _, change := range []func(*hookProof){
		func(q *hookProof) { q.NewPID = q.OldPID },
		func(q *hookProof) { q.Published++ },
		func(q *hookProof) { q.Effects++ },
		func(q *hookProof) { q.Empty = false },
		func(q *hookProof) { q.Attempts = []time.Time{now, now.Add(time.Second)} },
		func(q *hookProof) { q.Statuses = []int{503, 503} },
	} {
		bad := p
		change(&bad)
		if bad.validate(hookRestart) == nil {
			t.Fatal(bad)
		}
	}
	if err = p.validate(hookRestart); err != nil {
		t.Fatal(err)
	}
}

func TestWebhookReceiverRetry(t *testing.T) {
	for _, fault := range []string{hookLost, hookFailures} {
		d := hookDelivery{fault: fault}
		seen := map[string]bool{}
		now := time.Now()
		first, err := d.receive("e", []byte("body"), seen, now)
		if err != nil || first == 204 {
			t.Fatal(first, err)
		}
		if _, err = d.receive("different", []byte("body"), seen, now); err == nil {
			t.Fatal("changed event ID accepted")
		}
		if _, err = d.receive("e", []byte("changed"), seen, now); err == nil {
			t.Fatal("changed body accepted")
		}
		if fault == hookLost && d.proof.Effects != 1 || fault == hookFailures && d.proof.Effects != 0 {
			t.Fatal(d.proof)
		}
		for i := 1; i <= 2; i++ {
			status, err := d.receive("e", []byte("body"), seen, now.Add(time.Duration(i)*6*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if status == 204 {
				break
			}
		}
		p := d.proof
		p.Session, p.IdleEvent, p.Published, p.Empty = "s", "idle", 1, true
		if err = p.validate(fault); err != nil {
			t.Fatal(err)
		}
	}
}
