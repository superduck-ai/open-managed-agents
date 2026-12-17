package main

import (
	"testing"
	"time"
)

func TestRedisOutageEvidence(t *testing.T) {
	start := time.Now()
	p := redisOutageReport{Stop: start.Add(-time.Second), Down: start, Restart: start.Add(time.Minute), Up: start.Add(61 * time.Second), Before: []int{1, 1}, After: []int{2, 2}}
	var rows []localityRow
	for _, s := range []int{-3, 1, 11, 21, 31, 41, 51, 59, 62, 65} {
		for range 2 {
			at := start.Add(time.Duration(s) * time.Second)
			r := localityRow{PID: 2, Route: "global", Sent: at, End: at.Add(time.Millisecond)}
			if s < 0 {
				r.Route = "direct"
				r.PID = 1
			}
			if s == 65 {
				r.Route = "direct"
			}
			rows = append(rows, r)
		}
	}
	for _, i := range []int{2, 16, 18} {
		bad := append([]localityRow(nil), rows...)
		bad[i].Route = "direct"
		if i == 18 {
			bad[i].PID = 1
		}
		q := p
		if q.audit(bad) == nil {
			t.Fatalf("accepted invalid evidence at %d", i)
		}
	}
	serial := append([]localityRow(nil), rows...)
	serial[3].Sent = serial[2].End
	serial[3].End = serial[3].Sent.Add(time.Millisecond)
	for _, bad := range [][]localityRow{serial, rows[:16], rows[2:]} {
		q := p
		if q.audit(bad) == nil {
			t.Fatal("accepted incomplete or serial traffic")
		}
	}
	network := p
	network.Network = &redisNetwork{Retained: []int{1, 1}}
	direct := append([]localityRow(nil), rows...)
	direct[16].Route = "direct"
	direct[17].Route = "direct"
	stale := network
	if stale.audit(direct) == nil {
		t.Fatal("accepted wrong retained worker")
	}
	network.Network.Retained = []int{2, 2}
	if err := network.audit(direct); err != nil {
		t.Fatal(err)
	}
	q := p
	q.After = []int{1, 2}
	if q.audit(rows) == nil {
		t.Fatal("accepted stale directory")
	}
	if err := p.audit(rows); err != nil || p.Offline.Global != 14 || p.Offline.Peak != 2 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestRedisOutagePlan(t *testing.T) {
	for _, args := range [][]string{{"--sessions", "101"}, {"--sessions", "40"}, {"--rounds", "10"}} {
		if _, err := parse(append([]string{"run", "--profile", "locality", "--strategy", redisOutage, "--rps", "20", "--sessions", "100", "--rounds", "20"}, args...)); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := parse([]string{"run", "--profile", "locality", "--strategy", redisOutage, "--rps", "20", "--sessions", "100", "--rounds", "20"}); err != nil {
		t.Fatal(err)
	}
}
