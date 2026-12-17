package main

import (
	"reflect"
	"testing"
	"time"
)

func TestLocalityArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--rps", "0"}, {"--rps", "65"}, {"--rps", "20", "--rounds", "301"},
		{"--rps", "20", "--sessions", "901"}, {"--rps", "20", "--strategy", "unknown"},
		{"--rps", "20", "--case", "F01"}, {"--rps", "20", "--recovery-only"},
	} {
		if _, err := parse(append([]string{"run", "--profile", "locality"}, args...)); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	var plans []plan
	for _, strategy := range []string{"production", "global-only", "rotate"} {
		s, err := parse([]string{"run", "--profile", "locality", "--rps", "45", "--strategy", strategy, "--rounds", "30"})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Tasks) != 300 || !s.Tasks[0].Locality || s.Tasks[0].Turns != 30 || plans != nil && !reflect.DeepEqual(plans, s.Tasks) {
			t.Fatal(strategy)
		}
		plans = s.Tasks
	}
}

func TestLocalityCounters(t *testing.T) {
	p := localityReport{Sessions: 1, Rounds: 3, Sources: map[string]int{}}
	if p.summarize(nil) == nil {
		t.Fatal("accepted missing samples")
	}
	now := time.Now()
	rows := []localityRow{
		{Round: 1, PID: 1, CPUUS: 100, GCCycles: 4, End: now, Route: "global", Source: "cold", TTFTUS: 102},
		{Round: 2, PID: 1, CPUUS: 175, GCCycles: 6, End: now, Route: "direct", Source: "l1_memory/exact_hit", TTFTUS: 68},
		{Round: 3, PID: 2, CPUUS: 33, GCCycles: 1, End: now, Route: "global", Source: "cold", RemoteRows: 4, TTFTUS: 201},
	}
	if err := p.summarize(rows); err != nil {
		t.Fatal(err)
	}
	if p.CPUUS != 75 || p.GCCycles != 2 || p.WarmDirect != 1 || p.RemoteRows != 4 || p.TTFT.P99US != 201 || p.Sources["cold"] != 2 {
		t.Fatalf("%+v", p)
	}
}

func TestLocalityRequiresTrafficAcrossRotation(t *testing.T) {
	now := time.Now()
	p := localityReport{Replacements: []replacement{{"w1", 1, 4, now, now, now}, {"w2", 2, 5, now, now, now}, {"w3", 3, 6, now, now, now}}}
	var rows []localityRow
	for _, step := range p.Replacements {
		rows = append(rows, localityRow{PID: step.Old, End: now.Add(-time.Second)}, localityRow{PID: step.New, Sent: now.Add(time.Second)})
	}
	if p.observedRotation(rows[1:]) || p.observedRotation(rows[:5]) {
		t.Fatal("missing traffic on replaced worker")
	}
	if !p.observedRotation(rows) {
		t.Fatal("missing rotation")
	}
}
