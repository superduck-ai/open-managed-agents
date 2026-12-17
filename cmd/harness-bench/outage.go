package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

var outageCases = []string{"pg-restart", "nats-kill"}

func isInfra(name string) bool {
	return name == quorumFault || name == streamFullFault || name == pgFailoverFault || slices.Contains(combinedCases, name) || slices.Contains(infraCases, name) || slices.Contains(outageCases, name)
}

func (b *bench) killLeader(ctx context.Context, t *trial) error {
	p := t.infra
	info, err := b.stream.Info(ctx)
	if err != nil || info.Cluster == nil || len(info.Cluster.Replicas) != 2 {
		return errors.Join(err, errors.New("missing three-node stream"))
	}
	name := info.Cluster.Leader
	if !slices.Contains([]string{"nats1", "nats2", "nats3"}, name) {
		return errors.New("unknown leader")
	}
	p.OldLeader = name
	if _, err = b.compose(ctx, "kill", "-s", "SIGKILL", name); err != nil {
		return err
	}
	stopped, err := b.compose(ctx, "ps", "--status", "exited", "--services", name)
	if err != nil || stopped != name {
		return errors.Join(err, errors.New("leader exit unconfirmed"))
	}
	p.Down = time.Now()
	t.confirm(p.Down)
	b.services[name].cut()
	b.sim.log.add("faults", t.ID, name+" killed")
	if err = poll(ctx, 25*time.Second, func() (bool, error) {
		query, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		next, e := b.stream.Info(query)
		if e != nil || next.Cluster == nil || next.Cluster.Leader == "" || next.Cluster.Leader == name {
			return false, nil
		}
		p.NewLeader = next.Cluster.Leader
		p.Elected = time.Now()
		b.sim.log.add("faults", t.ID, p.NewLeader+" elected")
		return true, nil
	}); err != nil {
		return err
	}
	if err = b.canary(ctx, t, 0); err != nil {
		return err
	}
	p.DuringOutage = true
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(p.Down.Add(6 * time.Second))):
	}
	p.RestartRequested = time.Now()
	if err = b.startService(ctx, name, "4222"); err != nil {
		return err
	}
	if err = poll(ctx, 40*time.Second, func() (bool, error) {
		query, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		next, e := b.stream.Info(query)
		if e != nil || next.Cluster == nil || next.Cluster.Leader == "" || len(next.Cluster.Replicas) != 2 {
			return false, nil
		}
		found := next.Cluster.Leader == name
		for _, peer := range next.Cluster.Replicas {
			if !peer.Current || peer.Offline {
				return false, nil
			}
			found = found || peer.Name == name
		}
		return found, nil
	}); err != nil {
		return err
	}
	p.Restored = time.Now()
	b.resumeLoad()
	b.sim.log.add("faults", t.ID, name+" synchronized")
	return b.canary(ctx, t, 1)
}

const outageSeconds = 40

func outageWindow(fault string) int {
	if fault == quorumFault || fault == streamFullFault {
		return 70
	}
	if fault == combinedExpiry || fault == pgFailoverFault {
		return 60
	}
	return outageSeconds
}

func outageCompletion(e probe.Event) bool {
	if e.Point == "direct-end" {
		return e.SettledState == "completed" && e.Failure == "" && e.Route == "direct" && e.Delivery == 0 && e.StreamSequence == 0
	}
	return e.Point == "F07" || e.Point == "settled" && e.SettledState == "completed" && e.Delivery > 1 && e.Failure == ""
}

type outageRequest struct {
	Target                     string    `json:",omitempty"`
	Route                      string    `json:",omitempty"`
	Claimed                    time.Time `json:",omitzero"`
	CompletedOnRedelivery      bool
	Start, Accepted, Completed time.Time
	FirstError, Failure        string
}

type outageStats struct {
	Rate, Total, FirstOK, Verified, During, DuringOK, DuringCompleted, Missed int
	Peak, SampleGaps, Samples                                                 int
	P99MS, RecoveryMS                                                         int64
	PendingPeak                                                               int
}

func (b *bench) runOutages(ctx context.Context, s *suite) error {
	var all error
	for _, p := range s.Tasks {
		r, err := b.loadedOutage(ctx, p, s.Rate)
		if err != nil {
			r.Failure = err.Error()
		}
		s.Results = append(s.Results, r)
		all = errors.Join(all, err, b.sample(ctx, s, p.ID))
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.Join(all, b.drain(ctx))
}

type outageControl struct {
	ready  <-chan struct{}
	retry  <-chan time.Time
	verify chan struct{}
	slots  chan struct{}
}

func (b *bench) loadedOutage(ctx context.Context, p plan, rate int) (outcome, error) {
	sessions := make([]db.Session, rate*outageWindow(p.Fault))
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := range sessions {
		setup.Go(func() error {
			session, err := b.session(ctx, b.agent, "")
			sessions[i] = session
			return err
		})
	}
	if err := setup.Wait(); err != nil {
		return outcome{ID: p.ID, Fault: p.Fault}, err
	}
	ready := make(chan struct{})
	driver := *b
	driver.resumeLoad = sync.OnceFunc(func() { close(ready) })
	stats := &outageStats{Rate: rate}
	rows := make([]outageRequest, len(sessions))
	if p.Fault == quorumFault || p.Fault == streamFullFault {
		seed := newTrial(p)
		for i, session := range sessions {
			target := []string{"w1", "w2", ""}[i%3]
			rows[i].Target = target
			if target != "" {
				if err := b.pinCacheOwner(ctx, seed, session.UUID, target); err != nil {
					return outcome{ID: p.ID, Fault: p.Fault}, err
				}
			}
		}
	}
	watch, stop := context.WithCancel(ctx)
	defer stop()
	var sampling, sending sync.WaitGroup
	sampling.Go(func() { b.sampleOutage(watch, p.ID, stats) })
	start := time.Now()
	interval := time.Second / time.Duration(rate)
	retries := time.NewTicker(interval)
	defer retries.Stop()
	control := outageControl{ready: ready, retry: retries.C, verify: make(chan struct{}), slots: make(chan struct{}, 8)}
	var run outcome
	var faultErr error
	sending.Go(func() {
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
		run, faultErr = driver.runOne(ctx, p)
		driver.resumeLoad()
	})
	for i, session := range sessions {
		due := start.Add(time.Duration(i) * interval)
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(due)):
		}
		sending.Go(func() {
			id := fmt.Sprintf("a%s%04x", p.ID, i)
			row := &rows[i]
			row.Start = time.Now()
			if row.Start.Sub(due) >= interval {
				row.Failure = "missed arrival"
			} else if err := b.outageInput(ctx, session, id, control, row); err != nil {
				row.Failure = err.Error()
			}
			b.sim.log.add("outage-inputs", id, *row)
		})
	}
	close(control.verify)
	sending.Wait()
	stop()
	sampling.Wait()
	run.Outage = stats
	return run, errors.Join(faultErr, stats.evaluate(run.Infra, rows, p.Fault))
}

func (b *bench) outageInput(ctx context.Context, session db.Session, id string, control outageControl, row *outageRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	plan := task(id, "baseline", 1)
	plan.Traffic = true
	plan.CrashLoad = true
	t := newTrial(plan)
	t.infra = &infraProof{}
	t.release()
	b.sim.active.Store(session.UUID, t)
	b.sim.active.Store(id, t)
	defer b.sim.active.Delete(session.UUID)
	defer b.sim.active.Delete(id)
	path := "/v1/sessions/" + session.ExternalID
	receipt, err := b.submit(ctx, path, t.Inputs[0])
	if err != nil {
		row.FirstError = err.Error()
	} else {
		row.Accepted = time.Now()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-control.ready:
	}
	if err != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-control.retry:
		}
		receipt, err = b.submit(ctx, path, t.Inputs[0])
		if err != nil {
			return err
		}
		row.Accepted = time.Now()
	}
	done, err := t.wait(ctx, "outage-completion", 90*time.Second)
	if err != nil {
		return err
	}
	row.Completed = done.At
	row.CompletedOnRedelivery = done.Point == "settled"
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-control.verify:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case control.slots <- struct{}{}:
	}
	defer func() { <-control.slots }()
	again, err := b.submit(ctx, path, t.Inputs[0])
	if err != nil || again != receipt {
		return errors.Join(err, errors.New("receipt mismatch"))
	}
	if err = b.verify(ctx, t, session, []string{receipt}); err != nil {
		return err
	}
	if done.Lease.Ref.UUID != t.finalTurn {
		return errors.New("unexpected completed turn")
	}
	t.mu.Lock()
	events := slices.Clone(t.eventsSeen)
	t.mu.Unlock()
	first, last := outageWriters(events, t.finalTurn)
	if first.Point == "" {
		return errors.New("missing load writer")
	}
	if b.strategy == quorumStrategy || b.strategy == streamFullStrategy {
		row.Route = last.Route
		row.Claimed = last.At
		if !quorumDelivery(last, done) {
			return errors.New("invalid outage route")
		}
	}
	return t.verifyWriter(first)
}

func outageWriters(events []probe.Event, turn string) (first, last probe.Event) {
	for _, e := range events {
		if e.Point != "claim" || e.Lease.Ref.UUID != turn {
			continue
		}
		if first.Point == "" {
			first = e
		}
		last = e
	}
	return first, last
}
