package main

import (
	"testing"
	"time"
)

func TestDrainDeadline(t *testing.T) {
	start := time.Now()
	m := map[string]time.Time{"signal": start, "unsubscribed": start, "grace_start": start}
	if checkGrace(m, true) == nil {
		t.Fatal("accepted missing renewal")
	}
	m["renewed"] = start.Add(5 * time.Second)
	expiry := start.Add(10 * time.Second)
	m["released"] = expiry
	for _, delta := range []time.Duration{-time.Second, 2 * time.Second} {
		m["grace_expired"] = expiry.Add(delta)
		m["released"] = m["grace_expired"]
		if checkGrace(m, false) == nil {
			t.Fatal("accepted wrong deadline", delta)
		}
	}
	m["grace_expired"] = expiry
	m["released"] = expiry.Add(-time.Millisecond)
	if checkGrace(m, false) == nil {
		t.Fatal("accepted early release")
	}
	m["released"] = expiry.Add(time.Millisecond)
	if checkGrace(m, true) == nil {
		t.Fatal("accepted cancellation during normal completion")
	}
	if err := checkGrace(m, false); err != nil {
		t.Fatal(err)
	}
	delete(m, "released")
	delete(m, "grace_expired")
	if err := checkGrace(m, true); err != nil {
		t.Fatal(err)
	}
}
