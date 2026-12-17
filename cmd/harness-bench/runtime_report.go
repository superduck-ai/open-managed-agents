package main

import (
	"errors"
	"fmt"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type runtimeReport struct {
	LockOverlaps                                       int `json:",omitempty"`
	PreQueue, Queue                                    localityLatency
	Timeouts                                           map[string]int
	GCCycles, PauseMaxNS, PauseTotalNS                 int64
	SlowSamples, ScheduledSamples                      uint64
	Bursts, Forced, TimeoutsInBurst, QueuedBehindDelay int
	workers                                            map[int]bool
	bursts                                             []pooltrace.Sticky
}

func runtimeBoundary(d, w pooltrace.Sticky) string {
	switch {
	case w.Queued == 0 || w.Queued < d.Request || w.Queued > w.Start || w.Reply < w.Start || w.End < w.Reply:
		return "invalid"
	case w.Queued >= d.Deadline:
		return "pre_queue"
	case w.Start >= d.Deadline:
		return "queued"
	case w.Reply >= d.Deadline:
		return "callback"
	default:
		return "return"
	}
}

func (p *runtimeReport) record(s pooltrace.Sticky) error {
	switch s.Kind {
	case pooltrace.RuntimeCPU:
		if s.End-s.Start < 200000000 {
			return errors.New("short CPU burst")
		}
		p.Bursts++
		p.bursts = append(p.bursts, s)
	case pooltrace.RuntimeGC:
		p.Forced++
	case "runtime":
		r := s.Runtime
		if r == nil || r.Procs != 2 || r.GC < 0 || r.Slow > r.Scheduled {
			return errors.New("invalid Go runtime sample")
		}
		p.workers[s.PID] = true
		p.GCCycles += r.GC
		p.PauseMaxNS = max(p.PauseMaxNS, r.PauseMaxNS)
		p.PauseTotalNS += r.PauseTotalNS
		p.ScheduledSamples += r.Scheduled
		p.SlowSamples += r.Slow
	}
	return nil
}

func (p *runtimeReport) measure(t *stickyTrace, m stickySamples) error {
	w, d := t.Worker, t.Dispatch
	c := t.Winner
	for _, e := range p.bursts {
		if e.Turn != "" && e.Turn == c.Turn && e.PID == c.PID && c.Locked > 0 && c.Locked <= e.Start && e.Start < c.Finish {
			p.LockOverlaps++
			break
		}
	}
	if w.Start == 0 {
		if d.Outcome == "timeout" {
			p.Timeouts["unobserved"]++
		}
		return nil
	}
	stage := runtimeBoundary(d, w)
	if stage == "invalid" {
		return errors.New("invalid NATS enqueue evidence")
	}
	m.add(&p.PreQueue, w.Queued-d.Request)
	m.add(&p.Queue, w.Start-w.Queued)
	if d.Outcome == "timeout" {
		p.Timeouts[stage]++
		for _, e := range p.bursts {
			if w.PID == e.PID && d.Deadline >= e.Start && d.Deadline < e.End {
				p.TimeoutsInBurst++
				break
			}
		}
	}
	return nil
}

func (p *runtimeReport) check(mode string, sticky *stickyReport) error {
	if len(p.workers) != 3 || p.ScheduledSamples == 0 || p.GCCycles == 0 || p.Queue.Count == 0 {
		return errors.New("missing Worker runtime or callback timings")
	}
	if pooltrace.LockPressure(mode) && p.LockOverlaps == 0 {
		return errors.New("no CPU burst started under session lock")
	}
	switch mode {
	case pooltrace.RuntimeCPU, pooltrace.WireCPU, pooltrace.WireLong, pooltrace.WireLock, pooltrace.WireLockLong:
		if p.Bursts == 0 || p.SlowSamples == 0 {
			return errors.New("CPU pressure not observed")
		}
	case pooltrace.RuntimeGC:
		if p.Forced == 0 || p.GCCycles < int64(p.Forced) {
			return errors.New("forced GC not observed")
		}
	case pooltrace.RuntimeQueue:
		if sticky.InjectedTimeouts == 0 || p.QueuedBehindDelay == 0 {
			return errors.New("missing queued follower")
		}
	}
	return nil
}

func (p *runtimeReport) markdown() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("\n### Worker runtime\n\nPre-queue and queue P99 in microseconds %d / %d. Timeout locations %v. GC cycles %d, longest per-cycle pause total %.3f ms. Scheduler samples in buckets starting at 50 ms or more %d of %d.\n", p.PreQueue.P99US, p.Queue.P99US, p.Timeouts, p.GCCycles, float64(p.PauseMaxNS)/1e6, p.SlowSamples, p.ScheduledSamples)
}
