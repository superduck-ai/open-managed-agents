package main

import (
	"context"
	"errors"
	"time"
)

type commitWriter struct {
	Turn      string
	PID       int
	Epoch     int64
	Recovered bool
	Exit      *time.Time `json:",omitempty"`
}

func (s *simulator) beforeInput(ctx context.Context) error {
	gate := make(chan struct{})
	select {
	case s.inputReady <- gate:
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gate:
			return nil
		}
	default:
		return nil
	}
}

func (b *bench) killAtInput(ctx context.Context, t *trial, steps []replacement) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if t.Fault == "crash-all" {
		select {
		case t.withheld = <-b.sim.holdCommit:
		case <-ctx.Done():
			return errors.Join(ctx.Err(), errors.New("missing commit window"))
		}
	}
	select {
	case gate := <-b.sim.inputReady:
		defer close(gate)
	case <-ctx.Done():
		return errors.Join(ctx.Err(), errors.New("missing prepared input"))
	}
	if err := b.killWave(ctx, t, steps); err != nil {
		return err
	}
	for _, step := range steps {
		b.sim.killed.Store(step.Old, step.Exit)
	}
	return nil
}

func (s *simulator) writerExit(pid int) time.Time {
	v, _ := s.killed.Load(pid)
	at, _ := v.(time.Time)
	return at
}

func (t *trial) awaitCrashCommit(ctx context.Context, s *simulator) (int, error) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case e := <-t.events:
		if e.Point != "model-commit" {
			return 0, errors.New("unexpected traffic event")
		}
		return t.commitEvidence(nil)
	case <-timer.C:
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return t.commitEvidence(s.writerExit)
	}
}

func verifiedGap(r outcome, rows []arrival) bool {
	if r.Fault != "crash-all" || r.Withheld == "" {
		return false
	}
	for _, a := range rows {
		if a.ID != r.Withheld || a.Writer == nil || !a.Writer.Recovered || a.Writer.Exit == nil || a.Failure != "" {
			continue
		}
		for _, step := range r.Replacements {
			if step.Old == a.Writer.PID && step.Exit.Equal(*a.Writer.Exit) {
				return true
			}
		}
	}
	return false
}
