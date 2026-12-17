package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type stickyReport struct {
	Wire                                                                                                             *wireReport    `json:",omitempty"`
	Runtime                                                                                                          *runtimeReport `json:",omitempty"`
	DelayedPredecessors                                                                                              int
	Outcomes, TimeoutBoundary                                                                                        map[string]int
	DirectClaims, GlobalClaims, Rejected, DelayedClaims, DelayedReplies, InjectedTimeouts, BeforeDeadline, TimerLags int
	Redis, Request, Callback, Respond, Acquire, Transaction, Finish                                                  localityLatency
}

type stickyTrace struct {
	Wire                     *pgSplit `json:",omitempty"`
	Dispatch, Worker, Winner pooltrace.Sticky
	Claims                   []pooltrace.Sticky
}

func (p *stickyReport) markdown() string {
	if p == nil {
		return ""
	}
	return p.Runtime.markdown() + fmt.Sprintf("\n### Sticky dispatch\n\nOutcomes %v. Timeout locations %v. Delayed claims %d, delayed replies %d, injected timeouts %d. Redis, Core NATS, callback arrival, pool acquire and winning transaction P99 in microseconds %d / %d / %d / %d / %d.\n", p.Outcomes, p.TimeoutBoundary, p.DelayedClaims, p.DelayedReplies, p.InjectedTimeouts, p.Redis.P99US, p.Request.P99US, p.Callback.P99US, p.Acquire.P99US, p.Transaction.P99US)
}

func stickyBoundary(d, w pooltrace.Sticky) string {
	switch {
	case w.Start == 0:
		return "no_accepted_callback"
	case w.Start < d.Request || w.Reply < w.Start || w.End < w.Reply || d.Deadline == 0 || d.End < d.Request:
		return "invalid"
	case w.Start >= d.Deadline:
		return "callback_late"
	case w.Reply >= d.Deadline:
		return "before_reply"
	case w.End >= d.Deadline:
		return "respond_crossed"
	default:
		return "after_respond"
	}
}

func (t *stickyTrace) add(s pooltrace.Sticky) error {
	switch s.Kind {
	case "dispatch":
		if t.Dispatch.Start != 0 {
			return errors.New("multiple direct lookups")
		}
		t.Dispatch = s
	case "worker":
		if t.Worker.Start != 0 {
			return errors.New("multiple Accepted callbacks")
		}
		t.Worker = s
	case "claim":
		t.Claims = append(t.Claims, s)
		if s.Outcome == "won" {
			if t.Winner.Start != 0 {
				return errors.New("multiple successful claims")
			}
			t.Winner = s
		}
	default:
		return errors.New("unknown sticky span")
	}
	return nil
}

func (b *bench) readSticky(file string, all map[string]*stickyTrace, p *stickyReport) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var s pooltrace.Sticky
		if err = json.Unmarshal(scan.Bytes(), &s); err != nil {
			return err
		}
		if p.Runtime != nil && (s.Kind == "runtime" || s.Kind == pooltrace.RuntimeCPU || s.Kind == pooltrace.RuntimeGC) {
			if err = p.Runtime.record(s); err != nil {
				return err
			}
			b.sim.log.add("runtime", s.Kind, s)
			continue
		}
		if s.Kind == "lag" {
			p.TimerLags++
			b.sim.log.add("sticky-lag", "timer", s)
			continue
		}
		if s.Turn == "" {
			return errors.New("missing sticky turn")
		}
		if all[s.Turn] == nil {
			all[s.Turn] = &stickyTrace{}
		}
		if err = all[s.Turn].add(s); err != nil {
			return fmt.Errorf("%s: %w", s.Turn, err)
		}
	}
	return scan.Err()
}

type stickySamples map[*localityLatency][]int64

func (m stickySamples) add(metric *localityLatency, ns int64) {
	m[metric] = append(m[metric], ns/1000)
}

func (p *stickyReport) measure(t *stickyTrace, r localityRow, m stickySamples) error {
	d, w, c := t.Dispatch, t.Worker, t.Winner
	if c.Start == 0 || c.PID != r.PID || c.Global != (r.Route == "global") || c.Tx < c.Start || c.Finish < c.Tx || c.End < c.Finish || r.Claims != 1 {
		return errors.New("missing or inconsistent claim")
	}
	m.add(&p.Acquire, c.Acquire)
	m.add(&p.Transaction, c.Finish-c.Tx)
	m.add(&p.Finish, c.End-c.Finish)
	if c.Injected {
		if c.Finish-c.Tx < pooltrace.StickyDelay.Nanoseconds() {
			return errors.New("short claim injection")
		}
		p.DelayedClaims++
	}
	p.Rejected += len(t.Claims) - 1
	if c.Global {
		p.GlobalClaims++
	} else {
		p.DirectClaims++
	}
	if d.Start == 0 {
		if !c.Global || w.Start != 0 {
			return errors.New("direct delivery without dispatch trace")
		}
		p.Outcomes["no_lookup"]++
		return nil
	}
	p.Outcomes[d.Outcome]++
	m.add(&p.Redis, d.Lookup-d.Start)
	if d.Request == 0 {
		if !c.Global || w.Start != 0 {
			return errors.New("direct delivery without NATS request")
		}
		return nil
	}
	m.add(&p.Request, d.End-d.Request)
	return p.measureDispatch(t, m)
}

func (p *stickyReport) measureDispatch(t *stickyTrace, m stickySamples) error {
	d, w := t.Dispatch, t.Worker
	if p.Runtime != nil {
		if err := p.Runtime.measure(t, m); err != nil {
			return err
		}
	}
	location := stickyBoundary(d, w)
	if location == "invalid" || d.Outcome == "accepted" && w.Start == 0 {
		return errors.New("inconsistent dispatch timestamps")
	}
	if d.Outcome == "timeout" {
		p.TimeoutBoundary[location]++
	}
	if w.Start == 0 {
		if !t.Winner.Global {
			return errors.New("missing direct callback")
		}
		return nil
	}
	m.add(&p.Callback, w.Start-d.Request)
	m.add(&p.Respond, w.End-w.Start)
	if w.Injected {
		if w.Reply-w.Start < pooltrace.StickyDelay.Nanoseconds() {
			return errors.New("short reply injection")
		}
		p.DelayedReplies++
		if d.Outcome == "timeout" {
			p.InjectedTimeouts++
		}
	}
	direct := 0
	for _, c := range t.Claims {
		if !c.Global {
			direct++
			if c.Start < w.End || c.PID != w.PID {
				return errors.New("direct claim before response or wrong PID")
			}
			if c.Start < d.Deadline {
				p.BeforeDeadline++
			}
		}
	}
	if direct != 1 {
		return errors.New("missing or duplicate direct claim attempt")
	}
	return nil
}

func (b *bench) auditSticky(l *localityReport, rows []localityRow) error {
	p := &stickyReport{Outcomes: map[string]int{}, TimeoutBoundary: map[string]int{}}
	l.Sticky = p
	if wireExperiment(b.strategy) {
		p.Wire = &wireReport{}
	}
	if pooltrace.RuntimeMode(b.strategy) {
		p.Runtime = &runtimeReport{workers: map[int]bool{}, Timeouts: map[string]int{}}
	}
	files, err := filepath.Glob(filepath.Join(b.dir, "sticky-*.jsonl"))
	if err != nil {
		return err
	}
	all := map[string]*stickyTrace{}
	for _, file := range files {
		if err = b.readSticky(file, all, p); err != nil {
			return err
		}
	}
	p.DelayedPredecessors = p.countPredecessors(all)
	m := stickySamples{}
	for _, r := range rows {
		t := all[r.Turn]
		if t == nil {
			return fmt.Errorf("missing sticky evidence %s", r.Turn)
		}
		if p.Wire != nil {
			split, e := p.Wire.measure(t.Winner, b.services["postgres"].capture.Load(), m)
			if e != nil {
				return fmt.Errorf("%s backend %d acquired %d release %d: %w", r.Turn, t.Winner.Backend, t.Winner.Acquired, t.Winner.Released, e)
			}
			t.Wire = &split
		}
		b.sim.log.add("sticky", r.Turn, t)
		if err = p.measure(t, r, m); err != nil {
			return fmt.Errorf("%s: %w", r.Turn, err)
		}
		delete(all, r.Turn)
	}
	for metric, samples := range m {
		*metric = latencyUS(summarize(samples))
	}
	if len(all) != 0 || p.Request.Count == 0 || p.Outcomes["accepted"] == 0 || p.Acquire.MaxUS == 0 {
		return errors.New("incomplete sticky experiment")
	}
	if b.strategy == pooltrace.StickyPG && p.DelayedClaims != len(rows) || b.strategy == pooltrace.StickyAck && (p.DelayedReplies == 0 || p.InjectedTimeouts == 0) {
		return errors.New("missing sticky intervention")
	}
	if p.Runtime != nil {
		return p.Runtime.check(b.strategy, p)
	}
	return nil
}

func (p *stickyReport) countPredecessors(all map[string]*stickyTrace) int {
	ordered := make([]*stickyTrace, 0, len(all))
	for _, t := range all {
		if t.Worker.Start > 0 {
			ordered = append(ordered, t)
		}
	}
	slices.SortFunc(ordered, func(a, b *stickyTrace) int { return cmp.Compare(a.Worker.Start, b.Worker.Start) })
	previous := map[int]pooltrace.Sticky{}
	n := 0
	for _, t := range ordered {
		w, d := t.Worker, t.Dispatch
		prev := previous[w.PID]
		if !w.Injected && d.Outcome == "timeout" && prev.Injected && prev.Start <= d.Deadline && d.Deadline < prev.End && prev.End <= w.Start {
			n++
			if p.Runtime != nil && w.Queued > 0 && w.Queued < d.Deadline {
				p.Runtime.QueuedBehindDelay++
			}
		}
		previous[w.PID] = w
	}
	return n
}
