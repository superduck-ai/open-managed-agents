package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	pgFailoverStrategy = "pg-failover"
	pgFailoverFault    = "pg-failover"
	pgStandbyService   = "postgres-standby"
)

type pgFailoverProof struct {
	BeforeTimeline, AfterTimeline int
	StandbySyncState              string
	Disconnected, Rejected        int
	ServerReadOnly                int
	ReadOnlyStart, PromotedAt     time.Time
	OldPrimaryExited              bool
}

func (s *suite) pgFailover() bool {
	return s.Profile == "infra-load" && s.Strategy == pgFailoverStrategy
}

func (s *stack) activePG() string {
	if s.pgPrimary != "" {
		return s.pgPrimary
	}
	return "postgres"
}

func (s *stack) pgExec(ctx context.Context, service, query string) (string, error) {
	return s.compose(ctx, "exec", "-T", service, "psql", "-U", "bench", "-d", "bench", "-Atc", query)
}

func (s *stack) pgInt(ctx context.Context, service, query string) (int, error) {
	v, err := s.pgExec(ctx, service, query)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

func (s *stack) enablePGSyncReplication(ctx context.Context) error {
	addr, err := s.compose(ctx, "port", pgStandbyService, "5432")
	if err != nil || !strings.HasPrefix(addr, "127.0.0.1:") {
		return errors.Join(err, errors.New("missing standby postgres port"))
	}
	s.standbyAddr = addr
	if err = poll(ctx, 20*time.Second, func() (bool, error) {
		n, e := s.pgInt(ctx, "postgres", "SELECT count(*) FROM pg_stat_replication WHERE application_name = 'standby1' AND state = 'streaming'")
		return e == nil && n == 1, nil
	}); err != nil {
		return fmt.Errorf("standby replication not streaming: %w", err)
	}
	if _, err = s.pgExec(ctx, "postgres", "ALTER SYSTEM SET synchronous_standby_names = 'standby1'"); err != nil {
		return err
	}
	if _, err = s.pgExec(ctx, "postgres", "SELECT pg_reload_conf()"); err != nil {
		return err
	}
	return poll(ctx, 15*time.Second, func() (bool, error) {
		state, e := s.pgExec(ctx, "postgres", "SELECT sync_state FROM pg_stat_replication WHERE application_name = 'standby1' AND state = 'streaming'")
		return e == nil && state == "sync", nil
	})
}

func (p *infraProof) validPGFailover() bool {
	f := p.PGFailover
	if f == nil {
		return false
	}
	repl := f.BeforeTimeline >= 1 && f.AfterTimeline > f.BeforeTimeline && f.StandbySyncState == "sync"
	cutover := f.Disconnected > 0 && f.Rejected > 0 && f.ServerReadOnly > 0 && f.OldPrimaryExited
	timeline := f.ReadOnlyStart.After(p.Down) && p.RestartRequested.After(f.ReadOnlyStart) && f.PromotedAt.After(p.RestartRequested) && !p.Restored.Before(f.PromotedAt)
	recovery := p.Claims == 2 && p.FinalEpoch > p.FirstEpoch && p.BeforePG > 0 && p.AfterPG > p.BeforePG && p.Completed.After(p.RestartRequested)
	return repl && cutover && timeline && recovery
}

func (b *bench) verifyPGReplicationBeforeFailover(ctx context.Context, p *infraProof, f *pgFailoverProof) error {
	var err error
	if p.BeforePG, err = b.pg(ctx, boot); err != nil {
		return err
	}
	if f.BeforeTimeline, err = b.pgInt(ctx, "postgres", "SELECT timeline_id FROM pg_control_checkpoint()"); err != nil {
		return err
	}
	if rec, e := b.pgExec(ctx, "postgres", "SELECT pg_is_in_recovery()"); e != nil || rec != "f" {
		return errors.Join(e, fmt.Errorf("expected primary not in recovery, got %q", rec))
	}
	if f.StandbySyncState, err = b.pgExec(ctx, "postgres", "SELECT sync_state FROM pg_stat_replication WHERE application_name = 'standby1' AND state = 'streaming'"); err != nil || f.StandbySyncState != "sync" {
		return errors.Join(err, fmt.Errorf("expected sync standby, got %q", f.StandbySyncState))
	}
	if rec, e := b.pgExec(ctx, pgStandbyService, "SELECT pg_is_in_recovery()"); e != nil || rec != "t" {
		return errors.Join(e, fmt.Errorf("expected standby in recovery, got %q", rec))
	}
	return nil
}

func (b *bench) failoverPG(ctx context.Context, t *trial) error {
	if b.standbyAddr == "" {
		return errors.New("missing standby address")
	}
	p := t.infra
	f := &pgFailoverProof{}
	p.PGFailover = f
	if err := b.verifyPGReplicationBeforeFailover(ctx, p, f); err != nil {
		return err
	}
	link := b.services["postgres"]
	f.Disconnected = link.cut()
	if _, err := b.compose(ctx, "kill", "-s", "SIGKILL", "postgres"); err != nil {
		return err
	}
	if stopped, err := b.compose(ctx, "ps", "--status", "exited", "--services", "postgres"); err != nil || stopped != "postgres" {
		return errors.Join(err, errors.New("unconfirmed primary postgres exit"))
	}
	p.Down = time.Now()
	t.confirm(p.Down)
	b.sim.log.add("faults", t.ID, fmt.Sprintf("primary postgres killed, %d proxy connections cut", f.Disconnected))
	if err := waitCombined(ctx, 4*time.Second); err != nil {
		return err
	}
	f.Rejected = link.denied()
	link.mu.Lock()
	link.target = b.standbyAddr
	link.mu.Unlock()
	link.heal()
	f.ReadOnlyStart = time.Now()
	b.sim.log.add("faults", t.ID, "proxy pointed to read-only standby")
	if err := waitCombined(ctx, time.Until(p.Down.Add(6500*time.Millisecond))); err != nil {
		return err
	}
	readOnlyCount, err := countFileOccurrences(filepath.Join(b.dir, "server.log"), "read-only transaction")
	if err != nil {
		return err
	}
	f.ServerReadOnly = readOnlyCount
	p.RestartRequested = time.Now()
	if _, err = b.pgExec(ctx, pgStandbyService, "SELECT pg_promote(true, 30)"); err != nil {
		return err
	}
	if err = poll(ctx, 30*time.Second, func() (bool, error) {
		rec, e := b.pgExec(ctx, pgStandbyService, "SELECT pg_is_in_recovery()")
		if e != nil || rec != "f" {
			return false, nil
		}
		_, _ = b.pgExec(ctx, pgStandbyService, "CHECKPOINT")
		tl, e := b.pgInt(ctx, pgStandbyService, "SELECT timeline_id FROM pg_control_checkpoint()")
		if e != nil || tl <= f.BeforeTimeline {
			return false, nil
		}
		f.AfterTimeline = tl
		f.PromotedAt = time.Now()
		return true, nil
	}); err != nil {
		return fmt.Errorf("standby promotion did not complete: %w", err)
	}
	b.pgPrimary = pgStandbyService
	if p.AfterPG, err = b.pg(ctx, boot); err != nil || p.AfterPG <= p.BeforePG {
		return errors.Join(err, errors.New("no promoted standby postmaster"))
	}
	if stopped, e := b.compose(ctx, "ps", "--status", "exited", "--services", "postgres"); e != nil || stopped != "postgres" {
		return errors.Join(e, errors.New("old primary did not remain exited"))
	}
	f.OldPrimaryExited = true
	p.Restored = time.Now()
	b.sim.log.add("faults", t.ID, fmt.Sprintf("standby promoted timeline %d -> %d, read_only=%d", f.BeforeTimeline, f.AfterTimeline, f.ServerReadOnly))
	if b.resumeLoad != nil {
		b.resumeLoad()
	}
	return b.canary(ctx, t, 0)
}
