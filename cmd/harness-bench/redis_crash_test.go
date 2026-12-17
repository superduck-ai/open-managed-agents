package main

import (
	"testing"
	"time"
)

func TestRedisCrashWindows(t *testing.T) {
	down := time.Now()
	p := redisOutageReport{Down: down, Restart: down.Add(time.Minute), Crash: &redisCrashProof{Partial: down.Add(-time.Second), Worker: replacement{Signal: down.Add(time.Second), Exit: down.Add(2 * time.Second)}, Takeover: down.Add(30 * time.Second), Fenced: down.Add(31 * time.Second), Ack: down.Add(32 * time.Second)}}
	row := func(s int) localityRow {
		return localityRow{Route: "global", Sent: down.Add(time.Duration(s) * time.Second), End: down.Add(time.Duration(s+1) * time.Second)}
	}
	for _, bad := range [][]localityRow{{row(29), row(35)}, {row(10), row(31)}, {row(1), row(40)}} {
		if p.checkCrashLoad(bad) == nil {
			t.Fatal("accepted missing load on one side of takeover")
		}
	}
	if err := p.checkCrashLoad([]localityRow{row(10), row(40)}); err != nil {
		t.Fatal(err)
	}
}

func TestRedisCrashSweepOverlay(t *testing.T) {
	s := stack{strategy: redisCrash}
	for _, src := range []string{"", "total += recovered;total += recovered"} {
		if _, err := s.instrumentTurnDispatch(src); err == nil {
			t.Fatal("accepted invalid sweep anchor")
		}
	}
	s.strategy = redisOutage
	if got, err := s.instrumentTurnDispatch("total += recovered"); err != nil || got != "total += recovered" {
		t.Fatal("instrumented ordinary Redis outage")
	}
}

func TestRedisColdStartProof(t *testing.T) {
	down := time.Now()
	at := func(n int) time.Time { return down.Add(time.Duration(n) * time.Second) }
	proof := &redisCrashProof{Survivor: 4, Takeover: at(30)}
	for pid := 1; pid <= 3; pid++ {
		proof.ColdWorkers = append(proof.ColdWorkers, replacement{Old: pid, New: pid + 3, Signal: at(1), Exit: at(2), Ready: at(3)})
	}
	p := redisOutageReport{Down: down, Restart: at(60), Crash: proof}
	row := func(pid int) localityRow { return localityRow{PID: pid, Route: "global", Sent: at(5), End: at(6)} }
	rows := []localityRow{row(4), row(5), row(6)}
	for _, invalid := range [][]localityRow{rows[:2], {row(1), row(5), row(6)}, {row(4), row(5), row(6), row(1)}} {
		if p.checkColdWorkers(invalid) == nil {
			t.Fatal("accepted missing or old worker")
		}
	}
	proof.Survivor = 1
	if p.checkColdWorkers(rows) == nil {
		t.Fatal("accepted takeover by original worker")
	}
	proof.Survivor = 4
	proof.ColdWorkers[0].Ready = at(31)
	if p.checkColdWorkers(rows) == nil {
		t.Fatal("accepted readiness after takeover")
	}
	proof.ColdWorkers[0].Ready = at(3)
	if err := p.checkColdWorkers(rows); err != nil || proof.GlobalByPID[6] != 1 {
		t.Fatal(err, proof.GlobalByPID)
	}
}
