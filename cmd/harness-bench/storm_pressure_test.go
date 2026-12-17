package main

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestPressureSchedule(t *testing.T) {
	for _, args := range [][]string{{"run", "--storm-pressure"}, {"run", "--profile", "storm-load", "--storm-pressure"}} {
		if _, err := parse(args); err == nil {
			t.Fatal("accepted invalid schedule")
		}
	}
	w := stormWindow{RPS: 1, Start: time.Now()}
	if w.validPressure() {
		t.Fatal("accepted missing pulses")
	}
	s, err := parse([]string{"run", "--profile", "storm-load", "--strategy", "confirmed-exit", "--rps", "15", "--storm-pressure"})
	if err != nil || stormLoadCount(s.Rate, s.StormPressure) != 9000 {
		t.Fatal(err)
	}
	for i := range w.Pulses {
		start := time.Duration(60+90*i) * time.Second
		if probe.PressurePulse(start-time.Millisecond) != 0 || probe.PressurePulse(start+10*time.Second) != 0 {
			t.Fatal(i)
		}
		for j := range 200 {
			v := probe.PoolPoint{At: w.Start.Add(start + time.Duration(j)*50*time.Millisecond), Pulse: probe.PressurePulse(start), Limit: 30}
			if i%2 == 0 {
				v.Delayed = 1
			} else {
				v.Held = 29
				v.Waits = 1
			}
			w.pressurePoint(probe.PoolPoint{}, v)
		}
	}
	if w.validPressure() {
		t.Fatal("accepted missing request samples")
	}
	w.recordPressure(make([]stageRow, probe.PressureSeconds))
	if !w.validPressure() {
		t.Fatal(w.Pulses)
	}
	w.Pulses[1].Waits = 0
	if w.validPressure() {
		t.Fatal("accepted missing contention")
	}
}

func TestPressureStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	gate := make(chan struct{})
	ticks := make(chan time.Time, 2)
	var got string
	if streamPressure(ctx, gate, ticks, "abc", func(s string) { got += s }) || got != "" {
		t.Fatal("completed canceled stream")
	}
	ticks <- time.Now()
	ticks <- time.Now()
	calls := 0
	if !streamPressure(t.Context(), gate, ticks, "abc", func(s string) {
		got += s
		calls++
		if calls == 2 {
			close(gate)
		}
	}) || got != "abc" || calls != 3 {
		t.Fatal(got, calls)
	}
}

func TestPressureSlices(t *testing.T) {
	w := stormWindow{RPS: 1}
	rows := make([]stageRow, probe.PressureSeconds)
	for i := range rows {
		rows[i] = stageRow{ElapsedUS: int64(i + 100), StagesUS: map[string]int64{"api": 10, "capacity": 20, "fetch": 2, "reserve": 3, "finish": 15}}
	}
	w.recordPressure(rows)
	p := w.Pulses[0]
	if p.Before.AckP99US != 159 || p.During.AckP99US != 169 || p.After.AckP99US != 179 || p.During.QueueP99US != 25 || p.During.ServiceMeanUS != 129 || w.Pulses[5].During.N != 10 {
		t.Fatal(w.Pulses)
	}
}
