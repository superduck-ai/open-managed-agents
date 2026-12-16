package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

type hookRun struct {
	receiver *hookReceiver
	queue    jetstream.Stream
}

func (b *bench) runHooks(ctx context.Context, s *suite) error {
	queue, err := b.js.Stream(ctx, webhooks.StreamName)
	if err != nil {
		return err
	}
	b.queues = append(b.queues, queue)
	sessions := make([]db.Session, len(s.Tasks))
	for i := range sessions {
		sessions[i], err = b.session(ctx, b.agent, "")
		if err != nil {
			return err
		}
	}
	h := &hookReceiver{routes: map[string]*hookDelivery{}, applied: map[string]bool{}}
	server := httptest.NewServer(h)
	defer server.Close()
	if err = b.subscribeHook(ctx, h, server.URL); err != nil {
		return err
	}
	run := hookRun{h, queue}
	for i, p := range s.Tasks {
		fmt.Println(p.ID, p.Fault)
		t := newTrial(p)
		r := outcome{ID: p.ID, Fault: p.Fault, Webhook: &hookProof{}}
		err = run.exercise(ctx, b, t, &r, sessions[i])
		r.DurationMS = time.Since(t.started).Milliseconds()
		if err != nil {
			r.Failure = err.Error()
		}
		s.Results = append(s.Results, r)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Fault, err)
		}
	}
	if err = b.drain(ctx); err != nil {
		return err
	}
	var failures error
	for i := range s.Results {
		r := &s.Results[i]
		p := r.Webhook
		snap, err := h.snapshot(p.Session)
		if err == nil && len(snap.Attempts) != len(p.Attempts) {
			err = errors.New("extra delivery after settlement")
		}
		if err == nil {
			err = p.validate(r.Fault)
		}
		if err != nil {
			r.Failure = err.Error()
			failures = errors.Join(failures, fmt.Errorf("%s: %w", r.Fault, err))
		}
	}
	return failures
}

func (h hookRun) exercise(ctx context.Context, b *bench, t *trial, r *outcome, s db.Session) error {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	p := r.Webhook
	p.Session = s.ExternalID
	h.receiver.add(p.Session, t.Fault)
	b.sim.active.Store(s.UUID, t)
	b.sim.active.Store(t.ID, t)
	defer b.sim.active.Delete(s.UUID)
	defer b.sim.active.Delete(t.ID)
	t.release()
	before, err := h.queue.Info(ctx)
	if err != nil || before.State.Msgs != 0 {
		return errors.Join(err, errors.New("unexpected initial webhook backlog"))
	}
	path := "/v1/sessions/" + s.ExternalID
	id, err := b.submit(ctx, path, t.Inputs[0])
	if err != nil {
		return err
	}
	commit, err := t.wait(ctx, "model-commit", 20*time.Second)
	if err != nil {
		return err
	}
	if t.Fault == hookGap {
		if err = readIdle(ctx, b, path, p); err != nil {
			return err
		}
		if err = b.stopBeforeEnqueue(ctx, t, p, commit.PID); err != nil {
			return err
		}
		r.Hit = true
	} else {
		if _, err = t.wait(ctx, "ack-confirmed", 20*time.Second); err != nil {
			return err
		}
		if err = readIdle(ctx, b, path, p); err != nil {
			return err
		}
		if t.Fault == hookRestart {
			if err = h.restartConsumer(ctx, b, p); err != nil {
				return err
			}
		}
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return err
	}
	if err = h.settled(ctx, b, p, before.State.LastSeq); err != nil {
		return err
	}
	if len(p.Attempts) > 0 {
		r.RecoveryMS = p.Attempts[len(p.Attempts)-1].Sub(p.Attempts[0]).Milliseconds()
		r.Hit = r.Hit || p.Statuses[0] != 204
	}
	b.sim.log.add("observations", t.ID, p)
	return nil
}

func readIdle(ctx context.Context, b *bench, path string, p *hookProof) error {
	history, err := b.eventHistory(ctx, path)
	if err != nil {
		return err
	}
	for _, e := range history {
		if e.Type == "session.status_idle" {
			if p.IdleEvent != "" {
				return errors.New("duplicate idle")
			}
			p.IdleEvent = e.ID
		}
	}
	if p.IdleEvent == "" {
		return errors.New("idle not committed")
	}
	return nil
}

func (b *bench) stopBeforeEnqueue(ctx context.Context, t *trial, p *hookProof, pid int) error {
	worker := b.children[pid]
	if worker == nil || !strings.HasPrefix(worker.name, "w") {
		return errors.New("wrong model writer")
	}
	if err := worker.stop(); err != nil {
		return err
	}
	delete(b.children, pid)
	if err := b.start(ctx, worker.name); err != nil {
		return err
	}
	settled, err := t.wait(ctx, "settled", 2*b.ackWait+10*time.Second)
	if err != nil || !outageCompletion(settled) || settled.Delivery < 2 {
		return errors.Join(err, errors.New("missing completed redelivery"))
	}
	ack, err := t.wait(ctx, "settled-ack", 10*time.Second)
	if err != nil || ack.PID != settled.PID || ack.Lease.Ref != settled.Lease.Ref {
		return errors.Join(err, errors.New("missing terminal ack"))
	}
	p.Redelivered = true
	return nil
}

func (h hookRun) restartConsumer(ctx context.Context, b *bench, p *hookProof) error {
	if err := poll(ctx, 15*time.Second, func() (bool, error) {
		state, err := b.database.GetWebhookEndpoint(ctx, b.workspace, h.receiver.endpoint)
		return state.ConsecutiveFailures == 1, err
	}); err != nil {
		return err
	}
	for pid, proc := range b.children {
		if proc.name == "server" {
			if err := proc.stop(); err != nil {
				return err
			}
			p.OldPID = pid
			delete(b.children, pid)
			break
		}
	}
	if p.OldPID == 0 {
		return errors.New("missing webhook consumer")
	}
	snapshot, err := h.receiver.snapshot(p.Session)
	if err != nil || len(snapshot.Attempts) != 1 {
		return errors.Join(err, errors.New("missed restart window"))
	}
	if err = b.start(ctx, "server"); err != nil {
		return err
	}
	for pid, proc := range b.children {
		if proc.name == "server" {
			p.NewPID = pid
		}
	}
	return nil
}

func (h hookRun) settled(ctx context.Context, b *bench, p *hookProof, start uint64) error {
	return poll(ctx, 85*time.Second, func() (bool, error) {
		info, err := h.queue.Info(ctx)
		if err != nil {
			return false, err
		}
		snap, err := h.receiver.snapshot(p.Session)
		if err != nil {
			return false, err
		}
		p.Published = info.State.LastSeq - start
		p.Empty = info.State.Msgs == 0
		p.Attempts, p.EventID, p.Effects, p.Statuses = snap.Attempts, snap.EventID, snap.Effects, snap.Statuses
		if !p.Empty {
			return false, nil
		}
		endpoint, err := b.database.GetWebhookEndpoint(ctx, b.workspace, h.receiver.endpoint)
		if err != nil || endpoint.Status != "enabled" || endpoint.ConsecutiveFailures != 0 || endpoint.FailureStartedAt != nil {
			return false, errors.Join(err, errors.New("unexpected webhook failure window"))
		}
		return true, nil
	})
}

func (s *suite) checkHooks() error {
	if s.ConvergedAt == nil || len(s.Results) != len(hookCases) {
		return errors.New("incomplete webhook suite")
	}
	for i, r := range s.Results {
		if r.Fault != hookCases[i] {
			return errors.New("unexpected webhook scenario")
		}
		if err := r.Webhook.validate(r.Fault); err != nil {
			return err
		}
	}
	return nil
}

func (s *suite) hookReport() string {
	if s.Profile != hookProfile {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Webhook delivery · 0 indicates response loss\n\n|Case|Published|HTTP|Receiver effects|Retry span (ms)|Failure|\n|---|---|---|---|---|---|\n")
	for _, r := range s.Results {
		if p := r.Webhook; p != nil {
			fmt.Fprintf(&out, "|%s|%d|%v|%d|%d|%s|\n", r.Fault, p.Published, p.Statuses, p.Effects, r.RecoveryMS, r.Failure)
		}
	}
	return out.String()
}
