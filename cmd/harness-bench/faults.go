package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

func (t *trial) wait(ctx context.Context, point string, limit time.Duration) (probe.Event, error) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return probe.Event{}, ctx.Err()
		case <-timer.C:
			return probe.Event{}, fmt.Errorf("missed %s", point)
		case e := <-t.events:
			if e.Point == point || point == "outage-completion" && outageCompletion(e) {
				return e, nil
			}
		}
	}
}

func (b *bench) inject(ctx context.Context, t *trial, preview <-chan error) (time.Time, error) {
	var zero time.Time
	if t.Fault == "baseline" {
		return zero, nil
	}
	if t.Fault == "F01" || t.Fault == "F02" {
		e, err := t.wait(ctx, t.Fault, 15*time.Second)
		if err != nil {
			return zero, err
		}
		return b.killServer(ctx, t, e)
	}
	claim, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	p := b.children[claim.PID]
	if p == nil || p.name == "server" {
		return zero, errors.New("unrecognized claim owner")
	}
	switch t.Fault {
	case "F03":
	case "F04", "F06", "F07":
		hit, err := t.wait(ctx, t.Fault, 12*time.Second)
		if err == nil && t.Fault == "F07" && (hit.Lease.Ref.UUID != claim.Lease.Ref.UUID || hit.PID != claim.PID) {
			return zero, errors.New("wrong commit barrier")
		}
		if err != nil {
			return zero, err
		}
	default:
		if _, err = t.wait(ctx, "partial", 12*time.Second); err != nil {
			return zero, err
		}
		if t.Fault != "F05" {
			return b.pause(ctx, t, p, claim)
		}
		select {
		case err = <-preview:
			if err != nil {
				return zero, err
			}
		case <-time.After(8 * time.Second):
			return zero, errors.New("preview not observed")
		}
	}
	b.sim.log.add("faults", t.ID, "hit "+t.Fault)
	if err = p.stop(); err != nil {
		return zero, err
	}
	delete(b.children, claim.PID)
	at := time.Now()
	b.sim.log.add("faults", t.ID, claim)
	t.release()
	point := "claim"
	if t.Fault == "F07" {
		point = "settled"
	}
	next, err := t.redelivery(ctx, claim, point)
	if err != nil {
		return zero, err
	}
	b.sim.log.add("faults", t.ID, next)
	return at, b.start(ctx, p.name)
}

func (t *trial) redelivery(ctx context.Context, old probe.Event, point string) (probe.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, 155*time.Second)
	defer cancel()
	for {
		e, err := t.wait(ctx, point, 150*time.Second)
		if err != nil {
			return e, err
		}
		if e.Lease.Ref.UUID != old.Lease.Ref.UUID {
			continue
		}
		if e.PID == old.PID || e.Delivery <= old.Delivery || point == "claim" && !isTakeover(old, e) {
			return e, errors.New("invalid takeover evidence")
		}
		if point == "claim" {
			t.takeover = e.At
		}
		return e, nil
	}
}

func (b *bench) killServer(ctx context.Context, t *trial, e probe.Event) (time.Time, error) {
	p := b.children[e.PID]
	if p == nil || p.name != "server" {
		return time.Time{}, errors.New("wrong publisher")
	}
	turn, found, err := b.database.FindHarnessTurn(ctx, e.Lease.Ref)
	if err != nil || !found || turn.PublishedAt != nil {
		return time.Time{}, errors.Join(err, errors.New("expected committed unmarked turn"))
	}
	if err := p.stop(); err != nil {
		return time.Time{}, err
	}
	delete(b.children, e.PID)
	at := time.Now()
	b.sim.log.add("faults", t.ID, e)
	t.release()
	return at, b.start(ctx, p.name)
}

func (b *bench) pause(ctx context.Context, t *trial, p *process, claim probe.Event) (time.Time, error) {
	var zero time.Time
	if err := p.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		return zero, err
	}
	at := time.Now()
	b.sim.log.add("faults", t.ID, claim)
	resumed := false
	defer func() {
		if !resumed {
			_ = p.cmd.Process.Signal(syscall.SIGCONT)
		}
	}()
	busy, err := t.redelivery(ctx, claim, "busy")
	if err != nil {
		return zero, err
	}
	keys, err := b.kv.Keys(ctx)
	if err != nil || len(keys) != 2 || slices.Contains(keys, p.name) {
		return zero, errors.Join(err, errors.New("shard handoff not confirmed"))
	}
	b.sim.log.add("faults", t.ID, keys)
	b.sim.log.add("faults", t.ID, busy)
	if t.Fault == "after-lease" {
		next, err := t.redelivery(ctx, claim, "claim")
		if err != nil {
			return zero, err
		}
		b.sim.log.add("faults", t.ID, next)
		err = b.database.RenewHarnessTurn(ctx, db.HarnessTurnLease(claim.Lease), time.Now().Add(harnessworker.TurnLeaseDuration))
		if !errors.Is(err, db.ErrWorkerEpochMismatch) {
			return zero, fmt.Errorf("old lease not fenced: %v", err)
		}
		b.sim.log.add("faults", t.ID, "stale renewal rejected")
	} else if time.Since(claim.At) >= harnessworker.TurnLeaseDuration-time.Second {
		return zero, errors.New("missed valid lease window")
	}
	err = p.cmd.Process.Signal(syscall.SIGCONT)
	resumed = err == nil
	return at, err
}
