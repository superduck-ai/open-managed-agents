package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"
)

const scaleMigrationStrategy = "scale-migration"

type scaleMigrationReport struct {
	ExpectedRows      int            `json:"expected_rows"`
	WorkersInitial    int            `json:"workers_initial"`
	WorkersPeak       int            `json:"workers_peak"`
	WorkersFinal      int            `json:"workers_final"`
	OverflowMigrated  int            `json:"overflow_migrated"`
	ScaledOutSessions int            `json:"scaled_out_sessions"`
	GracefulRetired   []string       `json:"graceful_retired"`
	KilledWorker      string         `json:"killed_worker"`
	KilledRecoveries  int            `json:"killed_recoveries"`
	PostScaleInDirect int            `json:"post_scale_in_direct"`
	PostScaleInL1     int            `json:"post_scale_in_l1"`
	Phase1Owners      map[string]int `json:"phase1_owners"`
	Phase2Owners      map[string]int `json:"phase2_owners"`
	Phase3Owners      map[string]int `json:"phase3_owners"`
}

func (p *scaleMigrationReport) markdown() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("\n### Scale migration (%d → %d → %d workers)\n\nWarm overflow migrated %d, peak sessions on new workers %d, graceful retired %v, SIGKILL %s (%d recoveries). Post-scale-in migrated sessions achieved %d warm direct and %d L1 cache hits. Owners phase1=%v phase2=%v phase3=%v.\n",
		p.WorkersInitial, p.WorkersPeak, p.WorkersFinal,
		p.OverflowMigrated, p.ScaledOutSessions,
		p.GracefulRetired, p.KilledWorker, p.KilledRecoveries,
		p.PostScaleInDirect, p.PostScaleInL1,
		p.Phase1Owners, p.Phase2Owners, p.Phase3Owners,
	)
}

func compactLocalityRows(rows []localityRow) []localityRow {
	out := make([]localityRow, 0, len(rows))
	for _, r := range rows {
		if !r.End.IsZero() {
			out = append(out, r)
		}
	}
	return out
}

func scaleWorkerNames(count int) []string {
	names := make([]string, count)
	for i := range count {
		names[i] = fmt.Sprintf("w%d", i+1)
	}
	return names
}

func openScaleRedis(rawURL string) (*redis.Client, error) {
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, err
	}
	opts.DialTimeout = time.Second
	opts.ReadTimeout = time.Second
	return redis.NewClient(opts), nil
}

func (b *bench) pollScaleDirectory(ctx context.Context, c *redis.Client, workers []string, sessions []*stormTurn) (map[int]string, []int, error) {
	pidToName := make(map[int]string, len(workers))
	for _, name := range workers {
		state, err := b.runtime(name)
		if err != nil || !state.Ready {
			return nil, nil, fmt.Errorf("worker %s not ready: %v", name, err)
		}
		pidToName[state.PID] = name
	}
	var ids []int
	err := poll(ctx, 3*time.Second, func() (bool, error) {
		got, e := b.directoryForWorkers(ctx, c, workers, sessions)
		if e != nil {
			return false, nil
		}
		ids = got
		return true, nil
	})
	if err != nil {
		ids, err = b.directoryForWorkers(ctx, c, workers, sessions)
		return pidToName, ids, err
	}
	return pidToName, ids, nil
}

func summarizeOwnerPIDs(pids []int, pidToName map[int]string) map[string]int {
	counts := make(map[string]int)
	for _, pid := range pids {
		name := pidToName[pid]
		if name == "" {
			name = fmt.Sprintf("pid-%d", pid)
		}
		counts[name]++
	}
	return counts
}

type scaleSlice struct {
	sessStart, sessEnd   int
	roundStart, roundEnd int
	roundOffset          int
	rps                  int
}

func (b *bench) runScaleSlice(ctx context.Context, s *suite, load *localityLoad, sl scaleSlice, inject func(context.Context) error) error {
	count := sl.sessEnd - sl.sessStart
	base := time.Now().Add(200 * time.Millisecond)
	g, run := errgroup.WithContext(ctx)
	if inject != nil {
		g.Go(func() error { return inject(run) })
	}
	for i := sl.sessStart; i < sl.sessEnd; i++ {
		t := load.sessions[i]
		g.Go(func() error {
			for j := sl.roundStart; j < sl.roundEnd; j++ {
				inputIdx := j - sl.roundOffset
				slot := (j-sl.roundStart)*count + (i - sl.sessStart)
				due := base.Add(time.Second * time.Duration(slot) / time.Duration(sl.rps))
				select {
				case <-run.Done():
					return run.Err()
				case <-time.After(time.Until(due)):
				}
				id, row, err := b.localityTurn(run, t, inputIdx+1, t.Inputs[inputIdx], due)
				if err != nil {
					return fmt.Errorf("session %d round %d: %w", i, j+1, err)
				}
				load.ids[i] = append(load.ids[i], id)
				load.rows[j*s.Sessions+i] = row
				b.sim.log.add("locality", t.ID, row)
			}
			return nil
		})
	}
	return g.Wait()
}

func (b *bench) scaleOutWorkers(ctx context.Context, from, to int) error {
	for i := from; i <= to; i++ {
		if err := b.start(ctx, fmt.Sprintf("w%d", i)); err != nil {
			return err
		}
	}
	return b.membership(ctx, to)
}

func (b *bench) retireScaledWorkers(ctx context.Context, report *scaleMigrationReport, graceful []string, killed string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(1500 * time.Millisecond):
	}
	if state, err := b.runtime(killed); err != nil {
		return err
	} else if proc := b.children[state.PID]; proc == nil {
		return fmt.Errorf("missing worker %s", killed)
	} else {
		if err := proc.cmd.Process.Signal(syscall.SIGKILL); err != nil {
			return err
		}
		select {
		case <-proc.done:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return fmt.Errorf("killed worker %s did not exit", killed)
		}
		delete(b.children, state.PID)
		report.KilledWorker = killed
		b.sim.log.add("faults", scaleMigrationStrategy, fmt.Sprintf("%s killed pid=%d", killed, state.PID))
	}
	for _, name := range graceful {
		state, err := b.runtime(name)
		if err != nil {
			return err
		}
		t := newTrial(task("scale-"+name, scaleMigrationStrategy, 1))
		if err := b.retire(ctx, t, state.PID); err != nil {
			return fmt.Errorf("retire %s: %w", name, err)
		}
		report.GracefulRetired = append(report.GracefulRetired, name)
	}
	return b.membership(ctx, 3)
}

func (b *bench) runScaleMigration(ctx context.Context, s *suite, load *localityLoad) error {
	half := s.Sessions / 2
	rep := &scaleMigrationReport{
		ExpectedRows:   half*s.Rounds + half*(s.Rounds-3),
		WorkersInitial: 3,
		WorkersPeak:    9,
		WorkersFinal:   3,
	}
	s.Locality.Scale = rep
	rdb, err := openScaleRedis(b.redisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	if err = b.runScaleSlice(ctx, s, load, scaleSlice{sessStart: 0, sessEnd: half, roundStart: 0, roundEnd: 3, roundOffset: 0, rps: s.Rate}, nil); err != nil {
		return err
	}
	p1Names, p1PIDs, err := b.pollScaleDirectory(ctx, rdb, scaleWorkerNames(3), load.sessions[:half])
	if err != nil {
		return fmt.Errorf("phase 1 directory: %w", err)
	}
	rep.Phase1Owners = summarizeOwnerPIDs(p1PIDs, p1Names)
	if warmDirectInRange(load.rows, s.Sessions, 0, half, 1, 3) == 0 {
		return errors.New("expected warm direct hits during phase 1")
	}

	if err = b.scaleOutWorkers(ctx, 4, 9); err != nil {
		return err
	}
	if err = b.sample(ctx, s, "scale-out-ready"); err != nil {
		return err
	}
	burstRPS := min(maxRate, max(s.Rate*2, 48))
	g, p2Ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return b.runScaleSlice(p2Ctx, s, load, scaleSlice{sessStart: 0, sessEnd: half, roundStart: 3, roundEnd: 7, roundOffset: 0, rps: burstRPS}, nil)
	})
	g.Go(func() error {
		return b.runScaleSlice(p2Ctx, s, load, scaleSlice{sessStart: half, sessEnd: s.Sessions, roundStart: 3, roundEnd: 7, roundOffset: 3, rps: burstRPS}, nil)
	})
	if err = g.Wait(); err != nil {
		return err
	}
	p2Names, p2PIDs, err := b.pollScaleDirectory(ctx, rdb, scaleWorkerNames(9), load.sessions)
	if err != nil {
		return fmt.Errorf("phase 2 directory: %w", err)
	}
	rep.Phase2Owners = summarizeOwnerPIDs(p2PIDs, p2Names)
	scaledSet := make(map[int]bool)
	for i, pid := range p2PIDs {
		name := p2Names[pid]
		if !slices.Contains([]string{"w1", "w2", "w3"}, name) {
			scaledSet[i] = true
			rep.ScaledOutSessions++
			if i < half {
				rep.OverflowMigrated++
			}
		}
	}
	for _, wName := range []string{"w4", "w5", "w6", "w7", "w8", "w9"} {
		if rep.Phase2Owners[wName] == 0 {
			return fmt.Errorf("scaled-out worker %s owns 0 sessions after scale-out", wName)
		}
	}
	if rep.OverflowMigrated == 0 {
		return errors.New("expected at least one warm cohort A session to overflow onto w4..w9")
	}

	g3, p3Ctx := errgroup.WithContext(ctx)
	g3.Go(func() error {
		return b.retireScaledWorkers(p3Ctx, rep, []string{"w4", "w5", "w6", "w7", "w8"}, "w9")
	})
	g3.Go(func() error {
		return b.runScaleSlice(p3Ctx, s, load, scaleSlice{sessStart: 0, sessEnd: half, roundStart: 7, roundEnd: s.Rounds, roundOffset: 0, rps: s.Rate}, nil)
	})
	g3.Go(func() error {
		return b.runScaleSlice(p3Ctx, s, load, scaleSlice{sessStart: half, sessEnd: s.Sessions, roundStart: 7, roundEnd: s.Rounds, roundOffset: 3, rps: s.Rate}, nil)
	})
	if err = g3.Wait(); err != nil {
		return err
	}
	if err = b.sample(ctx, s, "scale-in-converged"); err != nil {
		return err
	}

	p3Names, p3PIDs, err := b.pollScaleDirectory(ctx, rdb, scaleWorkerNames(3), load.sessions)
	if err != nil {
		return fmt.Errorf("phase 3 directory convergence failed: %w", err)
	}
	rep.Phase3Owners = summarizeOwnerPIDs(p3PIDs, p3Names)
	return auditScaleMigration(rep, load.rows, s.Sessions, s.Rounds, scaledSet, p3Names)
}

func warmDirectInRange(rows []localityRow, stride, sessStart, sessEnd, rStart, rEnd int) int {
	hits := 0
	for i := sessStart; i < sessEnd; i++ {
		for j := rStart; j < rEnd; j++ {
			if rows[j*stride+i].Route == "direct" {
				hits++
			}
		}
	}
	return hits
}

func auditScaleMigration(rep *scaleMigrationReport, rows []localityRow, sessions, rounds int, scaledSet map[int]bool, liveNames map[int]string) error {
	for _, r := range rows {
		if r.End.IsZero() {
			continue
		}
		if r.Claims > 1 {
			rep.KilledRecoveries++
		}
	}
	for i := range scaledSet {
		finalRow := rows[(rounds-1)*sessions+i]
		if liveNames[finalRow.PID] == "" {
			return fmt.Errorf("migrated session %d final round %d ran on retired PID %d", i, rounds, finalRow.PID)
		}
		for j := rounds - 2; j < rounds; j++ {
			r := rows[j*sessions+i]
			if r.Route == "direct" {
				rep.PostScaleInDirect++
			}
			if strings.HasPrefix(r.Source, "l1") && r.HistoryReads == 0 {
				rep.PostScaleInL1++
			}
		}
	}
	if rep.PostScaleInDirect == 0 || rep.PostScaleInL1 == 0 {
		return fmt.Errorf("migrated sessions failed to restore warm locality after scale-in: direct=%d l1=%d", rep.PostScaleInDirect, rep.PostScaleInL1)
	}
	return nil
}
