package main

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const stickyRecovery = "sticky-recovery"

func recoveryWake(old, next probe.Event) bool {
	if next.Route == "global" && next.ResumeKind == db.HarnessTurnRecovery && next.StreamSequence > 0 && next.Delivery > 0 &&
		(old.Route == "direct" || old.ResumeKind == "" || old.StreamSequence != next.StreamSequence) {
		return old.Lease.Ref == next.Lease.Ref && old.Lease.Epoch > 0 && next.Lease.Epoch > old.Lease.Epoch
	}
	return false
}

func nextDelivery(old, next probe.Event) bool {
	return recoveryWake(old, next) || redelivered(old, next)
}

func redelivered(old, next probe.Event) bool {
	return old.Route != "direct" && old.Route == next.Route && old.ResumeKind == next.ResumeKind && old.StreamSequence == next.StreamSequence && next.Delivery > old.Delivery
}

func (b *bench) stickyRecovery(ctx context.Context, t *trial, s db.Session) (time.Time, error) {
	var zero time.Time
	var ids []string
	var owner probe.Event
	var warm string
	for i, input := range t.Inputs {
		t.pauseDirect.Store(i == 2)
		id, err := b.submit(ctx, "/v1/sessions/"+s.ExternalID, input)
		if err != nil {
			return zero, err
		}
		ids = append(ids, id)
		claim, err := t.wait(ctx, "claim", 10*time.Second)
		if err != nil {
			return zero, err
		}
		row, err := b.database.GetSessionEvent(ctx, b.workspace, s.ExternalID, id)
		if err != nil || claim.Lease.Ref.UUID != row.UUID || claim.Lease.Epoch <= 0 || claim.ResumeKind != "" || b.children[claim.PID] == nil {
			return zero, errors.Join(err, errors.New("invalid initial claim"))
		}
		if i == 0 {
			if claim.Route != "global" || claim.StreamSequence == 0 || claim.Delivery != 1 {
				return zero, errors.New("missing cold global delivery")
			}
		} else if claim.Route != "direct" || claim.StreamSequence != 0 || claim.Delivery != 0 || claim.PID != owner.PID {
			return zero, errors.New("missing sticky direct delivery")
		}
		owner = claim
		if i < 2 {
			point := "global-ack"
			if i == 1 {
				warm = claim.Lease.Ref.UUID
				point = "direct-end"
			}
			end, err := t.wait(ctx, point, 10*time.Second)
			if err != nil || end.Lease.Ref.UUID != claim.Lease.Ref.UUID || end.PID != claim.PID || i == 1 && end.SettledState != "completed" {
				return zero, errors.Join(err, errors.New("missing warmup completion"))
			}
		}
	}
	return b.recoverDirect(ctx, t, s, ids, warm, owner)
}

func (b *bench) recoverDirect(ctx context.Context, t *trial, s db.Session, ids []string, warm string, owner probe.Event) (time.Time, error) {
	var zero time.Time
	if err := poll(ctx, 3*time.Second, func() (bool, error) {
		t.mu.Lock()
		defer t.mu.Unlock()
		accepted := map[string]bool{}
		for _, e := range t.eventsSeen {
			if e.Point == "accepted" {
				accepted[e.Lease.Ref.UUID] = true
			}
		}
		return len(accepted) == 2 && accepted[warm] && accepted[owner.Lease.Ref.UUID], nil
	}); err != nil {
		return zero, err
	}
	p := b.children[owner.PID]
	steps := []replacement{{Name: p.name, Old: owner.PID}}
	if err := b.killWave(ctx, t, steps); err != nil {
		return zero, err
	}
	at := steps[0].Exit
	if b.strategy == confirmedExit {
		if err := b.reclaimExited(ctx, []*process{p}, 1); err != nil {
			return at, err
		}
		b.sim.log.add("faults", t.ID, "confirmed exit compensation applied once")
	}
	if !b.recoveryOnly {
		if err := b.canary(ctx, t, 0); err != nil {
			return at, err
		}
	}
	next, err := t.redelivery(ctx, owner, "claim")
	if err != nil || next.ResumeKind != db.HarnessTurnRecovery || next.Route != "global" {
		return at, errors.Join(err, errors.New("missing recovery wake"))
	}
	end, err := t.wait(ctx, "global-ack", 15*time.Second)
	if err != nil || end.PID != next.PID || end.Lease.Ref.UUID != owner.Lease.Ref.UUID {
		return at, errors.Join(err, errors.New("wrong recovery completion"))
	}
	if t.attempts.Load() != 3 {
		return at, errors.New("unexpected number of model calls")
	}
	if err = b.start(ctx, p.name); err != nil {
		return at, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return at, err
	}
	return at, b.verify(ctx, t, s, ids)
}
