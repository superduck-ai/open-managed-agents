package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

const (
	loadModelDelay = 250 * time.Millisecond
	loadWindow     = 20 * time.Second
	maxRate        = 64
	maxConcurrent  = 64
)

type arrival struct {
	ID                                             string        `json:"-"`
	Writer                                         *commitWriter `json:"writer,omitempty"`
	Publications                                   publications
	Handoffs                                       int
	Due, Start, Submitted, Accepted, Verified, End time.Time
	Missed                                         bool
	Failure                                        string
}

type queuePoint struct {
	At       time.Time
	Messages uint64
}

type trafficRun struct {
	mu     sync.Mutex
	rows   []arrival
	queues []queuePoint
}

func (b *bench) runLoaded(ctx context.Context, s *suite) error {
	var load trafficRun
	gen, stop := context.WithCancel(ctx)
	defer stop()
	start := time.Now()
	var workers sync.WaitGroup
	var sampleErr error
	workers.Go(func() { load.schedule(gen, ctx, b, start, s) })
	workers.Go(func() { sampleErr = load.monitor(gen, b) })
	err := waitWindow(ctx)
	rolling := time.Now()
	if err == nil {
		err = b.runPlans(ctx, s)
	}
	recovery := time.Now()
	if err == nil {
		err = waitWindow(ctx)
	}
	stop()
	end := time.Now()
	workers.Wait()
	s.Traffic = load.summarize(s, start, rolling, recovery, end)
	return errors.Join(err, sampleErr, s.checkLoad())
}

func waitWindow(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(loadWindow):
		return nil
	}
}

func (l *trafficRun) schedule(gen, ctx context.Context, b *bench, start time.Time, s *suite) {
	rate := s.Rate
	slots := make(chan struct{}, maxConcurrent)
	var pending sync.WaitGroup
	defer pending.Wait()
	interval := time.Second / time.Duration(rate)
	for i := 0; ; i++ {
		due := start.Add(time.Duration(i) * interval)
		select {
		case <-gen.Done():
			return
		case <-time.After(time.Until(due)):
		}
		if gen.Err() != nil {
			return
		}
		id := fmt.Sprintf("a%016x", i)
		if time.Since(due) < interval && len(slots) < cap(slots) {
			slots <- struct{}{}
			pending.Go(func() {
				defer func() { <-slots }()
				p := task(id, "baseline", 1)
				p.Traffic = true
				p.CrashLoad = s.Profile == "crash"
				a := arrival{Due: due, Start: time.Now()}
				r, _ := b.runOne(ctx, p)
				a.End = time.Now()
				a.Handoffs = r.Handoffs
				a.Writer = r.Writer
				a.Publications = r.Publications
				a.Verified = r.VerifiedAt
				a.Submitted, a.Accepted, a.Failure = r.SubmittedAt, r.AcceptedAt, r.Failure
				l.record(b, id, a)
			})
		} else {
			l.record(b, id, arrival{Due: due, Missed: true})
		}
	}
}

func (l *trafficRun) record(b *bench, id string, a arrival) {
	a.ID = id
	l.mu.Lock()
	l.rows = append(l.rows, a)
	l.mu.Unlock()
	b.sim.log.add("arrivals", id, a)
}

func (l *trafficRun) monitor(ctx context.Context, b *bench) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	streams := slices.Concat([]jetstream.Stream{b.stream}, b.queues)
	for {
		var point queuePoint
		for _, stream := range streams {
			info, err := stream.Info(ctx)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
			point.Messages += info.State.Msgs
		}
		point.At = time.Now()
		l.queues = append(l.queues, point)
		b.sim.log.add("backlog", "rolling", point)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (t *trial) awaitTrafficEvidence(ctx context.Context) (int, error) {
	if _, err := t.wait(ctx, "model-commit", 5*time.Second); err != nil {
		return 0, err
	}
	return t.trafficEvidence()
}

func (t *trial) trafficEvidence() (int, error) {
	return t.commitEvidence(nil)
}

func (t *trial) commitEvidence(killed func(int) time.Time) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var last probe.Event
	claims, commits := 0, 0
	for _, e := range t.eventsSeen {
		if e.Lease.Ref.UUID != t.finalTurn {
			continue
		}
		switch e.Point {
		case "claim":
			if commits != 0 || claims > 0 && !isTakeover(last, e) {
				return 0, errors.New("invalid load session takeover")
			}
			last = e
			claims++
		case "model-commit":
			if claims == 0 || e.PID != last.PID || e.Lease != last.Lease {
				return 0, errors.New("unexpected load session writer")
			}
			commits++
		}
	}
	if t.CrashLoad {
		if claims == 0 || last.PID <= 0 || t.finalTurn == "" || t.finalEpoch <= 0 || last.Lease.Epoch != t.finalEpoch {
			return 0, errors.New("terminal epoch does not match last claim")
		}
		proof := &commitWriter{Turn: t.finalTurn, PID: last.PID, Epoch: t.finalEpoch}
		if commits == 0 && killed != nil {
			exit := killed(last.PID)
			if last.At.IsZero() || !exit.After(last.At) {
				return 0, errors.New("missing confirmed writer exit")
			}
			proof.Recovered = true
			proof.Exit = &exit
		} else if commits != 1 {
			return 0, fmt.Errorf("unexpected commit count %d", commits)
		}
		t.writer = proof
	} else if commits != 1 {
		return 0, fmt.Errorf("expected one load session model commit, got %d", commits)
	}
	return claims - 1, nil
}
