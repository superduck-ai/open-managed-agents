package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var partitionCases = []string{"partition-both", "partition-pg", "partition-nats"}

type partitionProof struct {
	ReleaseObserved                            *time.Time `json:"release_observed_at,omitempty"`
	Owner, Next                                int
	Epoch, NextEpoch                           int64
	PGClosed, NATSClosed, PGDenied, NATSDenied int
	Cut, Restored, Takeover                    time.Time
	Busy, Commits                              int
	Released                                   bool
	Fenced                                     []string
}

func (s *simulator) fenceRequest(w http.ResponseWriter, r *http.Request) {
	v, ok := s.active.Load(strings.TrimPrefix(r.URL.Path, "/fence/"))
	if !ok || v.(*trial).fenceGate == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	t := v.(*trial)
	select {
	case <-t.fenceGate:
		w.WriteHeader(http.StatusNoContent)
	case <-r.Context().Done():
	case <-t.gate:
		w.WriteHeader(http.StatusConflict)
	}
}

func (w *workerLinks) isolate(ctx context.Context, t *trial) (func(), error) {
	p := t.partition
	pg, nats := t.Fault != "partition-nats", t.Fault != "partition-pg"
	if pg {
		p.PGClosed = w.pg.cut()
	}
	if nats {
		for _, n := range w.nats {
			p.NATSClosed += n.cut()
		}
	}
	p.Cut = time.Now()
	t.confirm(p.Cut)
	heal := func() {
		if !p.Restored.IsZero() {
			return
		}
		if pg {
			p.PGDenied = w.pg.denied()
			w.pg.heal()
		}
		if nats {
			for _, n := range w.nats {
				p.NATSDenied += n.denied()
				n.heal()
			}
		}
		p.Restored = time.Now()
	}
	if pg && p.PGClosed == 0 || nats && p.NATSClosed == 0 {
		return heal, errors.New("no established connection to partition")
	}
	return heal, w.waitBlocked(ctx, pg, nats)
}

func (b *bench) partition(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	owner, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	if _, err = t.wait(ctx, "partial", 15*time.Second); err != nil {
		return zero, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return zero, err
	}
	child := b.children[owner.PID]
	if child == nil || b.links[child.name] == nil {
		return zero, errors.New("missing partition target")
	}
	p := &partitionProof{Owner: owner.PID, Epoch: owner.Lease.Epoch}
	t.partition = p
	heal, err := b.links[child.name].isolate(ctx, t)
	defer heal()
	if err != nil {
		return p.Cut, err
	}
	b.sim.log.add("faults", t.ID, *p)
	pgOnly := t.Fault == "partition-pg"
	if err = b.waitOwner(ctx, s.UUID, child.name, pgOnly); err != nil {
		return p.Cut, err
	}
	if pgOnly {
		if _, err = t.wait(ctx, "claim_error", 15*time.Second); err != nil {
			return p.Cut, err
		}
		heal()
	}
	if t.Fault == "partition-nats" {
		if err = b.observeRelease(ctx, owner, p); err != nil {
			return p.Cut, err
		}
		b.sim.log.add("faults", t.ID, *p)
	}
	next, err := t.wait(ctx, "claim", 65*time.Second)
	if err != nil {
		return p.Cut, err
	}
	p.Next, p.NextEpoch, p.Takeover = next.PID, next.Lease.Epoch, next.At
	t.takeover = next.At
	if next.Lease.Ref != owner.Lease.Ref || next.Lease.CodeSessionUUID != owner.Lease.CodeSessionUUID || next.Delivery <= owner.Delivery || next.Lease.Epoch <= owner.Lease.Epoch || pgOnly != (next.PID == owner.PID) {
		return p.Cut, errors.New("unexpected takeover identity")
	}
	if _, err = t.wait(ctx, "partial", 15*time.Second); err != nil {
		return p.Cut, err
	}
	heal()
	if err = b.membership(ctx, 3); err != nil {
		return p.Cut, err
	}
	select {
	case <-child.done:
		return p.Cut, errors.New("old process exited")
	default:
	}
	close(t.fenceGate)
	if err = t.waitFences(ctx, owner); err != nil {
		return p.Cut, err
	}
	t.release()
	if _, err = t.wait(ctx, "F07", 20*time.Second); err != nil {
		return p.Cut, err
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return p.Cut, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	err = p.audit(t.Fault, t.eventsSeen, owner, next)
	b.sim.log.add("faults", t.ID, *p)
	return p.Cut, err
}

func (b *bench) observeRelease(ctx context.Context, owner probe.Event, p *partitionProof) error {
	err := poll(ctx, 10*time.Second, func() (bool, error) {
		task, state, err := b.database.HarnessTurnTask(ctx, owner.Lease.Ref)
		if err != nil || state != "pending" {
			return false, err
		}
		return b.database.HarnessModelReleased(ctx, db.HarnessTurnLease(owner.Lease), task)
	})
	if err != nil {
		return fmt.Errorf("missing PG release before NATS redelivery: %w", err)
	}
	p.ReleaseObserved = observed(time.Now())
	p.Released = true
	return nil
}

func (t *trial) waitFences(ctx context.Context, owner probe.Event) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, action := range []string{"renew", "commit", "release"} {
		for {
			select {
			case <-ctx.Done():
				return fmt.Errorf("missing stale %s: %w", action, ctx.Err())
			case e := <-t.events:
				if !strings.HasSuffix(e.Point, "-"+action) {
					continue
				}
				if e.Point != "fenced-"+action || e.Lease != owner.Lease || e.PID != owner.PID || e.At.Before(t.partition.Restored) || e.At.Before(t.partition.Takeover) {
					return fmt.Errorf("invalid stale %s result: %s pid=%d", action, e.Point, e.PID)
				}
				t.partition.Fenced = append(t.partition.Fenced, action)
			}
			break
		}
	}
	return nil
}

func (p *partitionProof) audit(fault string, events []probe.Event, old, next probe.Event) error {
	renewal := "partition-renew-failed"
	if fault == "partition-nats" {
		renewal = "partition-renew-ok"
	}
	claims := 0
	heartbeat := false
	for _, e := range events {
		if e.Lease.Ref != old.Lease.Ref {
			continue
		}
		switch e.Point {
		case "claim":
			claims++
		case renewal:
			heartbeat = e.Lease == old.Lease && e.PID == old.PID && !e.At.Before(p.Cut) && e.At.Before(p.Restored)
		case "busy":
			if e.RemainingMS > 0 {
				if err := verifyLeaseBlock(old, e, next); err != nil {
					return err
				}
				p.Busy++
			}
		case "model-commit":
			if e.PID != next.PID || e.Lease != next.Lease {
				return errors.New("unexpected model writer")
			}
			p.Commits++
		}
	}
	if !heartbeat || claims != 2 || !p.valid(fault) {
		return fmt.Errorf("partition proof incomplete: heartbeat=%t claims=%d proof=%+v", heartbeat, claims, p)
	}
	return nil
}

func (p *partitionProof) valid(fault string) bool {
	if p == nil || p.Cut.IsZero() || p.Restored.Before(p.Cut) || p.Takeover.Before(p.Cut) || p.Epoch != 1 || p.NextEpoch <= p.Epoch || p.Commits != 1 || strings.Join(p.Fenced, ",") != "renew,commit,release" {
		return false
	}
	pg := p.PGClosed > 0 && p.PGDenied > 0
	nats := p.NATSClosed > 0 && p.NATSDenied > 0
	if fault == "partition-pg" {
		return pg && !nats && p.Owner == p.Next && p.Restored.Before(p.Takeover) && p.Busy > 0
	}
	if !nats || p.Owner == p.Next || p.Takeover.After(p.Restored) {
		return false
	}
	if fault == "partition-both" {
		return pg && p.Busy > 0
	}
	return fault == "partition-nats" && !pg && p.Released && p.ReleaseObserved != nil && p.ReleaseObserved.After(p.Cut) && p.ReleaseObserved.Before(p.Takeover)
}

func (s *suite) checkPartitions() error {
	if len(s.Results) != len(partitionCases) || len(s.Samples) != len(partitionCases)+2 || s.Samples[len(s.Samples)-1].Messages != 0 {
		return errors.New("missing partition or drain evidence")
	}
	for i, r := range s.Results {
		if r.Fault != partitionCases[i] || !r.Partition.valid(r.Fault) || !r.Phases.validTakeover() {
			return fmt.Errorf("invalid partition proof: %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) partitionReport() string {
	if s.Profile != "partition" {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n### Live worker fencing\n\n| Case | PID | Epoch | PG cut / refused | NATS cut / refused | Lease conflicts | Old lease released before takeover | Stale operations rejected | Commits |\n|---|---|---|---|---|---:|---|---|---:|\n")
	for _, r := range s.Results {
		if p := r.Partition; p != nil {
			fmt.Fprintf(&out, "| %s | %d → %d | %d → %d | %d / %d | %d / %d | %d | %t | %s | %d |\n", r.Fault, p.Owner, p.Next, p.Epoch, p.NextEpoch, p.PGClosed, p.PGDenied, p.NATSClosed, p.NATSDenied, p.Busy, p.Released, strings.Join(p.Fenced, ", "), p.Commits)
		}
	}
	return out.String()
}
