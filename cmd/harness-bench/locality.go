package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"golang.org/x/sync/errgroup"
)

const localityProfile = "locality"

func (s *suite) validateLocalityArgs() error {
	supported := []string{"production", "global-only", "rotate", scaleMigrationStrategy}
	if s.Rounds < 1 || s.Rounds > 300 || s.Rate < 1 || s.Rate > maxRate || !slices.Contains(supported, s.Strategy) && !redisFault(s.Strategy) && !traceSticky(s.Strategy) {
		return errors.New("locality requires --rps 1..64, --rounds 1..300 and production, global-only, rotate, scale-migration, redis-outage, redis-slow, redis-blackhole, redis-crash, redis-cold-start, sticky-trace, sticky-pg, sticky-ack, sticky-stall, runtime-base, runtime-cpu, runtime-gc, runtime-queue, wire-base, wire-cpu, wire-long, wire-lock or wire-lock-long")
	}
	if s.Sessions == 0 {
		s.Sessions = 9000 / s.Rounds
	}
	if s.Sessions < 1 || s.Sessions > 9000/s.Rounds {
		return errors.New("locality requires 1..9000 total turns")
	}
	if s.Strategy == scaleMigrationStrategy && (s.Sessions < 24 || s.Sessions%2 != 0 || s.Rounds < 10) {
		return errors.New("scale-migration requires even sessions >= 24 and rounds >= 10")
	}
	if redisFault(s.Strategy) && (s.Sessions%2 != 0 || s.Sessions < 3*s.Rate || (s.Rounds-6)*s.Sessions < 66*s.Rate) {
		return errors.New("Redis faults require even sessions, at least 3s per round and 66s plus six rounds")
	}
	if (runtimeExperiment(s.Strategy) || s.Strategy == stickyStall) && (s.Rounds < 4 || s.Sessions < 2*s.Rate) {
		return errors.New("runtime experiments and sticky-stall require at least four rounds of two seconds each")
	}
	if traceSticky(s.Strategy) && (s.Rounds < 2 || s.Sessions%2 != 0) {
		return errors.New("sticky measurements require even sessions and at least two rounds")
	}
	return nil
}

func (s *suite) localityPlan() (*suite, error) {
	if err := s.validateLocalityArgs(); err != nil {
		return nil, err
	}
	rng := rand.New(rand.NewPCG(s.Seed, 17))
	half := s.Sessions / 2
	for i := range s.Sessions {
		turns := s.Rounds
		if s.Strategy == scaleMigrationStrategy && i >= half {
			turns = s.Rounds - 3
		}
		p := task(fmt.Sprintf("%016x", rng.Uint64()), "baseline", turns)
		p.Locality = true
		s.Tasks = append(s.Tasks, p)
	}
	return s, nil
}

func globalQueueOverlay(dir string, files map[string]string) error {
	const path = "internal/harnessworker/input.go"
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	const anchor = "if allowDirect && q.tryDirectDispatch("
	if strings.Count(string(raw), anchor) != 1 {
		return errors.New("missing direct dispatch anchor")
	}
	files[path] = filepath.Join(dir, "global-input.go")
	return os.WriteFile(files[path], []byte(strings.Replace(string(raw), anchor, "allowDirect=false;"+anchor, 1)), 0600)
}

type localityRow struct {
	Turn                                         string `json:",omitempty"`
	SubmitUS                                     int64  `json:",omitempty"`
	CPUUS, GCCycles                              int64
	Round, PID, Claims, RemoteRows, HistoryReads int
	Route, Source                                string
	Due, Sent, End                               time.Time
	SetupUS, HistoryUS, TTFTUS, ElapsedUS        int64
}

type localityLatency struct {
	Count                      int
	P50US, P95US, P99US, MaxUS int64
}

type localityReport struct {
	Stalls                   []pgStall             `json:",omitempty"`
	Sticky                   *stickyReport         `json:",omitempty"`
	Redis                    *redisOutageReport    `json:"redis_outage,omitempty"`
	Scale                    *scaleMigrationReport `json:"scale_migration,omitempty"`
	CPUUS, GCCycles          int64
	WarmDirect, HistoryReads int

	Rate, Sessions, Rounds, Direct, RemoteRows int
	Start, End                                 time.Time
	Sources                                    map[string]int
	Replacements                               []replacement
	Setup, TTFT, Elapsed, Lag, History         localityLatency
}

func (p *localityReport) markdown() string {
	return p.Sticky.markdown() + p.Redis.markdown() + p.Scale.markdown() + fmt.Sprintf("\n### Session locality\n\n%d sessions × %d turns at %d RPS. Direct claims %d (%d after the first turn), history range reads %d, remote history rows %d. Cache loads %v. Setup, first worker text and completion P99 in microseconds %d / %d / %d.\n", p.Sessions, p.Rounds, p.Rate, p.Direct, p.WarmDirect, p.HistoryReads, p.RemoteRows, p.Sources, p.Setup.P99US, p.TTFT.P99US, p.Elapsed.P99US)
}

func (p *localityReport) expectedRows() int {
	if p.Scale != nil && p.Scale.ExpectedRows > 0 {
		return p.Scale.ExpectedRows
	}
	return p.Sessions * p.Rounds
}

func (p *localityReport) summarize(rows []localityRow) error {
	if len(rows) == 0 || len(rows) != p.expectedRows() {
		return errors.New("missing locality samples")
	}
	first, last := map[int]localityRow{}, map[int]localityRow{}
	lag, history := []int64{}, []int64{}
	setup, ttft, elapsed := []int64{}, []int64{}, []int64{}
	for _, r := range rows {
		if r.CPUUS <= 0 || r.End.IsZero() {
			return errors.New("incomplete locality turn")
		}
		if r.End.After(p.End) {
			p.End = r.End
		}
		if r.Route == "direct" {
			p.Direct++
			if r.Round > 1 {
				p.WarmDirect++
			}
		}
		if _, ok := first[r.PID]; !ok || r.CPUUS < first[r.PID].CPUUS {
			first[r.PID] = r
		}
		if r.CPUUS > last[r.PID].CPUUS {
			last[r.PID] = r
		}
		lag = append(lag, r.Sent.Sub(r.Due).Microseconds())
		history = append(history, r.HistoryUS)
		p.Sources[r.Source]++
		p.RemoteRows += r.RemoteRows
		p.HistoryReads += r.HistoryReads
		setup = append(setup, r.SetupUS)
		ttft = append(ttft, r.TTFTUS)
		elapsed = append(elapsed, r.ElapsedUS)
	}
	for pid, lo := range first {
		p.CPUUS += last[pid].CPUUS - lo.CPUUS
		p.GCCycles += last[pid].GCCycles - lo.GCCycles
	}
	p.Setup, p.TTFT, p.Elapsed = latencyUS(summarize(setup)), latencyUS(summarize(ttft)), latencyUS(summarize(elapsed))
	p.Lag, p.History = latencyUS(summarize(lag)), latencyUS(summarize(history))
	return nil
}

func (b *bench) runLocality(ctx context.Context, s *suite) (retErr error) {
	sessions := make([]*stormTurn, s.Sessions)
	ids := make([][]string, s.Sessions)
	for i, p := range s.Tasks {
		sessions[i] = &stormTurn{trial: newTrial(p)}
	}
	if err := stormParallel(sessions, func(_ int, t *stormTurn) error { return b.prepareStorm(ctx, t) }); err != nil {
		return err
	}
	if err := b.sample(ctx, s, "warmup"); err != nil {
		return err
	}
	rows := make([]localityRow, s.Sessions*s.Rounds)
	p := &localityReport{Sessions: s.Sessions, Rounds: s.Rounds, Rate: s.Rate, Start: time.Now().Add(time.Second), Sources: map[string]int{}}
	s.Locality = p
	if wireExperiment(b.strategy) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		monitor, probeErr := b.activityProbe(ctx, wireScript(p))
		if probeErr != nil {
			return probeErr
		}
		defer func() { cancel(); <-monitor.done }()
		p.Start = time.Now().Add(time.Second)
		defer func() {
			if retErr == nil {
				retErr = b.recordWireActivity(monitor, p)
			}
		}()
	}
	if err := b.runtimeWindow(p); err != nil {
		return err
	}
	if redisFault(s.Strategy) {
		p.Redis = &redisOutageReport{}
	}
	load := &localityLoad{sessions: sessions, rows: rows, ids: ids}
	var err error
	if s.Strategy == scaleMigrationStrategy {
		err = b.runScaleMigration(ctx, s, load)
	} else if redisCrashFault(s.Strategy) {
		err = b.runRedisCrash(ctx, s, load)
	} else {
		err = b.runLocalityRounds(ctx, s, load, 0, s.Rounds, p.Start, func(run context.Context) error {
			if s.Strategy == stickyStall {
				return b.stallPG(run, p)
			}
			if p.Redis != nil {
				return b.interruptRedis(run, p, sessions)
			}
			return nil
		})
	}
	if err != nil {
		return err
	}
	if err = p.summarize(compactLocalityRows(rows)); err != nil {
		return err
	}
	if p.Redis != nil {
		if err = b.checkRedis(ctx, p, sessions, rows); err != nil {
			return err
		}
	}
	if s.Strategy == "rotate" && !p.observedRotation(rows) {
		return errors.New("incomplete rotation")
	}
	s.Results = make([]outcome, s.Sessions)
	if err = stormParallel(sessions, func(i int, t *stormTurn) error {
		if e := b.verify(ctx, t.trial, t.session, ids[i]); e != nil {
			return e
		}
		s.Results[i] = outcome{ID: t.ID, Fault: t.Fault}
		return nil
	}); err != nil {
		return err
	}
	if err = b.drain(ctx); err != nil {
		return err
	}
	if traceSticky(s.Strategy) {
		return b.auditSticky(p, rows)
	}
	return nil
}

func (b *bench) monitorLocality(ctx context.Context, s *suite, stop <-chan struct{}) {
	p := s.Locality
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			n := len(p.Replacements)
			if s.Strategy == "rotate" && n < 3 && now.Sub(p.Start) >= time.Duration(n+1)*time.Second*time.Duration(s.Sessions*s.Rounds)/time.Duration(4*s.Rate) {
				step, err := b.replaceWorker(ctx, newTrial(task("rotation", "rolling", 1)), fmt.Sprintf("w%d", n+1), probe.Event{})
				if err != nil {
					b.sim.log.fail(err)
					return
				}
				p.Replacements = append(p.Replacements, step)
				b.sim.log.add("rotations", step.Name, step)
			}
			if err := b.sample(ctx, s, "locality"); err != nil {
				b.sim.log.fail(err)
				return
			}
		}
	}
}

func (b *bench) localityTurn(ctx context.Context, t *stormTurn, round int, input string, due time.Time) (string, localityRow, error) {
	r := localityRow{Round: round, Due: due, Sent: time.Now()}
	id, err := b.submit(ctx, "/v1/sessions/"+t.session.ExternalID, input)
	if err != nil {
		return "", r, err
	}
	if redisFault(b.strategy) || traceSticky(b.strategy) {
		r.SubmitUS = time.Since(r.Sent).Microseconds()
	}
	timeout := time.NewTimer(90 * time.Second)
	defer timeout.Stop()
	var claim, commit probe.Event
	commits := 0
	for {
		select {
		case <-ctx.Done():
			return "", r, ctx.Err()
		case <-timeout.C:
			return "", r, errors.New("missing completed turn")
		case e := <-t.events:
			switch e.Point {
			case "claim":
				claim = e
				r.Claims++
			case "model-commit":
				commit = e
				commits++
			case "global-ack", "direct-end":
				if e.Point == "direct-end" && e.SettledState != "completed" {
					continue
				}
				if redisFault(b.strategy) && !validRedisClaim(r.Claims, commits, claim, commit, e) {
					return "", r, errors.New("invalid Redis routing evidence")
				}
				if commit.Setup == nil || claim.PID != commit.PID || e.PID != claim.PID || claim.Lease.Ref.UUID != e.Lease.Ref.UUID || claim.Lease.Ref.UUID != commit.Lease.Ref.UUID {
					return "", r, errors.New("inconsistent claim/commit evidence")
				}
				if traceSticky(b.strategy) {
					r.Turn = claim.Lease.Ref.UUID
				}
				r.CPUUS, r.GCCycles = commit.Setup.CPUUS, commit.Setup.GCCycles
				r.PID, r.Route, r.End = claim.PID, claim.Route, e.At
				r.ElapsedUS = r.End.Sub(r.Sent).Microseconds()
				r.TTFTUS = commit.Setup.FirstTextUS - r.Sent.UnixMicro()
				r.Source, r.RemoteRows = commit.Setup.HistorySource, commit.Setup.RemoteRows
				t.mu.Lock()
				var provider time.Time
				for _, v := range t.eventsSeen {
					if v.Point == "provider-in" {
						provider = v.At
					}
				}
				t.eventsSeen = nil
				t.mu.Unlock()
				var measured stageRow
				if err = measured.measureSetup(commit.Setup, claim.At, provider); err != nil {
					return "", r, err
				}
				r.SetupUS = provider.Sub(claim.At).Microseconds()
				r.HistoryUS = measured.SetupUS["history"]
				for _, op := range measured.SetupDB {
					if strings.HasSuffix(op.Operation, ".LoadSequencedHistoryRange") {
						r.HistoryReads++
					}
				}
				if r.Source == "" || r.TTFTUS <= 0 || r.TTFTUS > r.ElapsedUS || r.SetupUS < 0 {
					return "", r, fmt.Errorf("invalid locality sample %+v", r)
				}
				return id, r, nil
			}
		}
	}
}

func latencyUS(s sample) localityLatency {
	return localityLatency{s.Count, s.P50MS, s.P95MS, s.P99MS, s.MaxMS}
}

func (p *localityReport) observedRotation(rows []localityRow) bool {
	if len(p.Replacements) == 0 || !validRoll(p.Replacements, p.Replacements[0].Old) {
		return false
	}
	for _, step := range p.Replacements {
		var before, after bool
		for _, r := range rows {
			before = before || r.PID == step.Old && r.End.Before(step.Signal)
			after = after || r.PID == step.New && r.Sent.After(step.Ready)
		}
		if !before || !after {
			return false
		}
	}
	return true
}

type localityLoad struct {
	sessions []*stormTurn
	rows     []localityRow
	ids      [][]string
}

func (b *bench) runLocalityRounds(ctx context.Context, s *suite, load *localityLoad, start, end int, base time.Time, inject func(context.Context) error) error {
	sessions, rows, ids := load.sessions, load.rows, load.ids
	p := s.Locality
	g, run := errgroup.WithContext(ctx)
	if inject != nil {
		g.Go(func() error { return inject(run) })
	}
	stop := make(chan struct{})
	var monitor sync.WaitGroup
	monitor.Go(func() { b.monitorLocality(ctx, s, stop) })
	for i, t := range sessions {
		g.Go(func() error {
			for j := start; j < end; j++ {
				input := t.Inputs[j]
				k := j*s.Sessions + i
				slot := k - start*s.Sessions
				if p.Redis != nil || traceSticky(s.Strategy) {
					slot -= slot % 2
				}
				due := base.Add(time.Second * time.Duration(slot) / time.Duration(s.Rate))
				select {
				case <-run.Done():
					return run.Err()
				case <-time.After(time.Until(due)):
				}
				id, row, err := b.localityTurn(run, t, j+1, input, due)
				if err != nil {
					return fmt.Errorf("session %d round %d: %w", i, j+1, err)
				}
				if s.Strategy == "global-only" && row.Route != "global" {
					return errors.New("unexpected direct claim")
				}
				ids[i] = append(ids[i], id)
				rows[k] = row
				b.sim.log.add("locality", t.ID, row)
			}
			return nil
		})
	}
	err := g.Wait()
	close(stop)
	monitor.Wait()
	return err
}
