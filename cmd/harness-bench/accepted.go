package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	acceptedProfile = "accepted"
	acceptedCrash   = "accepted-before-claim"
	acceptedLost    = "accepted-reply-lost"
	acceptedStale   = "accepted-stale-owner"
)

var acceptedCases = []string{acceptedCrash, acceptedLost, acceptedStale}

type acceptedRun struct {
	*trial
	session db.Session
	ids     []string
	owner   int
	turn    string
	proof   acceptedProof
}

func (b *bench) runAccepted(ctx context.Context, s *suite) error {
	var runs []*acceptedRun
	var failures error
	for _, plan := range s.Tasks {
		session, err := b.session(ctx, b.agent, "")
		if err != nil {
			return errors.Join(failures, err)
		}
		r := &acceptedRun{trial: newTrial(plan), session: session}
		r.fenceGate = make(chan struct{})
		b.sim.active.Store(session.UUID, r.trial)
		b.sim.active.Store(r.ID, r.trial)
		defer b.sim.active.Delete(session.UUID)
		defer b.sim.active.Delete(r.ID)
		runs = append(runs, r)
		fmt.Println(r.ID, r.Fault)
		err = r.exercise(ctx, b)
		result := outcome{ID: r.ID, Fault: r.Fault, Accepted: &r.proof, DurationMS: time.Since(r.started).Milliseconds()}
		if err != nil {
			result.Failure = err.Error()
			failures = errors.Join(failures, fmt.Errorf("%s: %w", r.Fault, err))
		}
		s.Results = append(s.Results, result)
	}
	drain := b.drain(ctx)
	for i, r := range runs {
		result := &s.Results[i]
		result.Phases = r.summary()
		if result.Failure != "" {
			continue
		}
		if err := b.verify(ctx, r.trial, r.session, r.ids); err != nil {
			result.Failure = err.Error()
		} else if err = r.audit(); err != nil {
			result.Failure = err.Error()
		}
		if result.Failure != "" {
			failures = errors.Join(failures, fmt.Errorf("%s: %s", r.Fault, result.Failure))
			continue
		}
		result.Hit = true
		result.RecoveryMS = r.proof.Done.Sub(r.confirmed).Milliseconds()
	}
	return errors.Join(failures, drain)
}

func (r *acceptedRun) waitPoint(ctx context.Context, point string) (probe.Event, error) {
	var hit probe.Event
	err := poll(ctx, 50*time.Second, func() (bool, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range r.eventsSeen {
			if e.Lease.Ref.UUID == r.turn && e.Point == point {
				hit = e
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return hit, fmt.Errorf("missing %s: %w", point, err)
	}
	return hit, nil
}

func (r *acceptedRun) exercise(ctx context.Context, b *bench) error {
	defer r.release()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for i, input := range r.Inputs {
		id, err := b.submit(ctx, "/v1/sessions/"+r.session.ExternalID, input)
		if err != nil {
			return err
		}
		r.ids = append(r.ids, id)
		event, err := b.database.GetSessionEvent(ctx, b.workspace, r.session.ExternalID, id)
		if err != nil {
			return err
		}
		r.turn = event.UUID
		if i == 0 {
			ack, err := r.waitPoint(ctx, "global-ack")
			if err != nil {
				return err
			}
			r.owner = ack.PID
			r.proof.WarmTurn = r.turn
		}
	}
	entry, err := r.waitPoint(ctx, "before-direct-claim")
	if err != nil {
		return err
	}
	child := b.children[r.owner]
	if entry.PID != r.owner || child == nil {
		return errors.New("direct receiver differs from warm worker")
	}
	if r.Fault != acceptedLost {
		if _, err = r.waitPoint(ctx, "accepted"); err != nil {
			return err
		}
	}
	switch r.Fault {
	case acceptedCrash:
		err = r.crash(ctx, b, child)
	case acceptedLost:
		err = r.loseReply(ctx)
	case acceptedStale:
		err = r.resumeStale(ctx, b, child)
	}
	if err != nil {
		return err
	}
	return b.verify(ctx, r.trial, r.session, r.ids)
}

func (r *acceptedRun) crash(ctx context.Context, b *bench, child *process) error {
	steps := []replacement{{Name: child.name, Old: r.owner}}
	if err := b.killWave(ctx, r.trial, steps); err != nil {
		return err
	}
	_, err := r.waitPoint(ctx, "global-ack")
	if restart := b.start(ctx, child.name); restart != nil {
		return errors.Join(err, restart)
	}
	return errors.Join(err, b.membership(ctx, 3))
}

func (r *acceptedRun) loseReply(ctx context.Context) error {
	dropped, err := r.waitPoint(ctx, "reply-suppressed")
	if err != nil {
		return err
	}
	r.confirm(dropped.At)
	if _, err = r.waitPoint(ctx, "busy"); err != nil {
		return err
	}
	r.release()
	_, err = r.waitPoint(ctx, "duplicate-ack")
	return err
}

func (r *acceptedRun) resumeStale(ctx context.Context, b *bench, child *process) error {
	if _, err := r.waitPoint(ctx, "direct-held"); err != nil {
		return err
	}
	p := child.cmd.Process
	if err := p.Signal(syscall.SIGSTOP); err != nil {
		return err
	}
	resumed := false
	defer func() {
		if !resumed {
			_ = p.Signal(syscall.SIGCONT)
		}
	}()
	if err := poll(ctx, 3*time.Second, func() (bool, error) {
		out, err := exec.CommandContext(ctx, "ps", "-o", "stat=", "-p", fmt.Sprint(p.Pid)).Output()
		return strings.Contains(string(out), "T"), err
	}); err != nil {
		return fmt.Errorf("stop not confirmed: %w", err)
	}
	r.confirm(time.Now())
	b.sim.log.add("faults", r.ID, fmt.Sprintf("SIGSTOP confirmed pid=%d", p.Pid))
	if err := poll(ctx, 55*time.Second, func() (bool, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.ContainsFunc(r.eventsSeen, func(e probe.Event) bool {
			return e.Point == "claim" && e.Lease.Ref.UUID == r.turn && e.ResumeKind == db.HarnessTurnRecovery && e.PID != r.owner
		}), nil
	}); err != nil {
		return fmt.Errorf("no recovery claim: %w", err)
	}
	if err := p.Signal(syscall.SIGCONT); err != nil {
		return err
	}
	resumed = true
	r.proof.Resumed = time.Now()
	close(r.fenceGate)
	if _, err := r.waitPoint(ctx, "direct-return"); err != nil {
		return err
	}
	r.release()
	_, err := r.waitPoint(ctx, "global-ack")
	return err
}
