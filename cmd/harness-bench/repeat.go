package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	repeatGlobal   = "repeat-global"
	repeatDirect   = "repeat-direct"
	interruptions  = 4
	repeatDuration = 15 * time.Second
)

func repeatDrain(name string) bool { return name == repeatGlobal || name == repeatDirect }

func (s *simulator) repeatAttempt(ctx context.Context, t *trial) bool {
	n := t.attempts.Add(1)
	start := time.Now()
	t.events <- probe.Event{Point: "partial", At: start}
	select {
	case <-ctx.Done():
		s.log.add("observations", t.ID, fmt.Sprintf("attempt %d cancelled after %s", n, time.Since(start)))
		return false
	case <-time.After(repeatDuration):
		s.log.add("observations", t.ID, fmt.Sprintf("attempt %d finished", n))
		return true
	}
}

func (b *bench) repeatRoll(ctx context.Context, t *trial, s db.Session, ids []string, first probe.Event) (time.Time, error) {
	var at time.Time
	owner := first
	for i := 0; i <= interruptions; i++ {
		part, err := t.wait(ctx, "partial", 20*time.Second)
		if err != nil || part.At.Before(owner.At) || t.attempts.Load() != int32(i+1) {
			return at, errors.Join(err, fmt.Errorf("missing attempt %d", i+1))
		}
		if i == interruptions {
			break
		}
		if i == 0 {
			at = time.Now()
		}
		owner, err = b.rollOwner(ctx, t, owner)
		if err != nil {
			return at, fmt.Errorf("interruption %d: %w", i+1, err)
		}
		if err = b.canary(ctx, t, i); err != nil {
			return at, err
		}
	}
	ack, err := t.wait(ctx, "global-ack", 25*time.Second)
	if err != nil || ack.PID != owner.PID || ack.Lease.Ref != owner.Lease.Ref {
		return at, errors.Join(err, errors.New("missing final ACK"))
	}
	if err = b.verify(ctx, t, s, ids); err != nil {
		return at, err
	}
	t.infra = &infraProof{Completed: ack.At}
	if err = t.verifyWriter(first); err != nil {
		return at, err
	}
	if t.attempts.Load() != interruptions+1 || t.infra.Claims != interruptions+1 || t.infra.FinalEpoch != t.finalEpoch || t.finalTurn != owner.Lease.Ref.UUID {
		return at, errors.New("unexpected attempts, claims or final turn")
	}
	return at, nil
}

func (b *bench) rollOwner(ctx context.Context, t *trial, owner probe.Event) (probe.Event, error) {
	child := b.children[owner.PID]
	if child == nil {
		return owner, errors.New("missing rolling owner")
	}
	step := replacement{Name: child.name, Old: owner.PID, Signal: time.Now()}
	if err := b.retire(ctx, t, owner.PID); err != nil {
		return owner, err
	}
	step.Exit = time.Now()
	if err := b.confirmHandoff(ctx, t, owner, step.Signal, step.Exit); err != nil {
		state, epoch, readErr := b.database.HarnessTurnStateAndEpoch(ctx, owner.Lease.Ref)
		return owner, fmt.Errorf("handoff state=%s epoch=%d: %w", state, epoch, errors.Join(err, readErr))
	}
	if err := checkGrace(t.shutdown.Stages, false); err != nil {
		return owner, err
	}
	b.sim.log.add("faults", t.ID, t.shutdown)
	t.replacements = append(t.replacements, step)
	if err := b.restoreWave(ctx, t.replacements[len(t.replacements)-1:]); err != nil {
		return owner, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, e := range t.eventsSeen {
		if e.Point == "claim" && e.PID == t.shutdown.Next && isTakeover(owner, e) {
			return e, nil
		}
	}
	return owner, errors.New("missing takeover")
}
