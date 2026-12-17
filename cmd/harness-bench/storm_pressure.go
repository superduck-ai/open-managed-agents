package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

type pressureEvidence struct {
	Start, End            time.Time
	Before, During, After pressureSlice
	Delayed, Waits        int64
	Samples, Held         int
}

func (w *stormWindow) pressurePoint(prev, v probe.PoolPoint) {
	if v.Pulse < 1 || v.Pulse > len(w.Pulses) {
		return
	}
	p := &w.Pulses[v.Pulse-1]
	if p.Start.IsZero() {
		p.Start = v.At
	}
	p.End = v.At
	p.Samples++
	p.Delayed += v.Delayed - prev.Delayed
	p.Waits += v.Waits - prev.Waits
	if v.Held == 29 && v.Limit == 30 {
		p.Held++
	}
}

func (w stormWindow) validPressure() bool {
	for i, p := range w.Pulses {
		n := 10 * w.RPS
		if n <= 0 || p.Before.N != n || p.During.N != n || p.After.N != n {
			return false
		}
		if p.Samples < 150 || p.End.Sub(p.Start) < 8*time.Second || probe.PressurePulse(p.Start.Sub(w.Start)) != i+1 {
			return false
		}
		if i%2 == 0 && (p.Delayed == 0 || p.Held != 0) || i%2 == 1 && (p.Held < 150 || p.Waits == 0 || p.Delayed != 0) {
			return false
		}
	}
	return true
}

const pressureDeliveryTimeout = "12m"

func (s *suite) benchTiming() string {
	if s.StormPressure {
		return "storm-pressure (delivery timeout " + pressureDeliveryTimeout + ")"
	}
	return "prod-timing"
}

type pressureSlice struct {
	N                                                int
	AckP99US, QueueP99US, FinishP99US, ServiceMeanUS int64
}

func pressureStats(rows []stageRow) pressureSlice {
	var ack, queue, finish []int64
	var service int64
	for _, r := range rows {
		d := r.StagesUS
		wait := d["backlog"] + d["capacity"] + d["fetch"] + d["reserve"]
		queue = append(queue, wait)
		ack = append(ack, r.ElapsedUS)
		finish = append(finish, d["finish"])
		service += r.ElapsedUS - d["generator"] - d["api"] - d["publish"] - wait
	}
	return pressureSlice{N: len(rows), AckP99US: summarize(ack).P99MS, QueueP99US: summarize(queue).P99MS, FinishP99US: summarize(finish).P99MS, ServiceMeanUS: service / int64(len(rows))}
}

func (w *stormWindow) recordPressure(rows []stageRow) {
	n := 10 * w.RPS
	for i := range w.Pulses {
		start := (60 + i*90) * w.RPS
		p := &w.Pulses[i]
		p.Before = pressureStats(rows[start-n : start])
		p.During = pressureStats(rows[start : start+n])
		p.After = pressureStats(rows[start+n : start+2*n])
	}
}

func (w stormWindow) writePressure(out *strings.Builder) {
	out.WriteString("\n### Ten-minute sustained pressure\n\nWorker delivery timeout 12m. Each row groups scheduled arrivals in the 10 seconds before, during and after the planned pulse. Queue spans publication to reservation. Service spans reservation to ACK. Empty waits include the injector.\n\n| Start s | Injection | Delayed queries | Empty waits | ACK P99 before / during / after ms | Queue P99 during ms | Finish P99 during ms | Mean service during ms |\n|---:|---|---:|---:|---:|---:|---:|---:|\n")
	for i, p := range w.Pulses {
		name := "4 ms per Worker query"
		if i%2 == 1 {
			name = "29 of 30 pool connections held"
		}
		fmt.Fprintf(out, "| %d | %s | %d | %d | %.1f / %.1f / %.1f | %.1f | %.1f | %.1f |\n", 60+i*90, name, p.Delayed, p.Waits, float64(p.Before.AckP99US)/1000, float64(p.During.AckP99US)/1000, float64(p.After.AckP99US)/1000, float64(p.During.QueueP99US)/1000, float64(p.During.FinishP99US)/1000, float64(p.During.ServiceMeanUS)/1000)
	}
}

func streamPressure(ctx context.Context, gate <-chan struct{}, ticks <-chan time.Time, remaining string, delta func(string)) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-gate:
			delta(remaining)
			return true
		case <-ticks:
			if len(remaining) > 1 {
				delta(remaining[:1])
				remaining = remaining[1:]
			}
		}
	}
}
