package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func interruptedReply(p plan, messages []message) (string, string, error) {
	var inputs []string
	for _, m := range messages {
		markers := marker.FindAllString(string(m.Content), -1)
		if m.Role == "assistant" && len(markers) != 0 {
			return "", "", errors.New("cancelled turn produced a message")
		}
		inputs = append(inputs, markers...)
	}
	if !slices.Equal(inputs, p.Inputs[1:]) {
		return "", "", fmt.Errorf("wrong post-interrupt history %q", inputs)
	}
	return p.ID, fmt.Sprintf("OK-%.8x", sha256.Sum256([]byte(strings.Join(inputs, "/")))), nil
}

func (s *simulator) modelFault(w http.ResponseWriter, r *http.Request, t *trial, m []message) bool {
	switch t.Fault {
	case "F11":
		for _, msg := range m {
			if strings.Contains(string(msg.Content), t.Inputs[1]) {
				return false
			}
		}
		if t.attempts.Add(1) > 1 {
			s.log.fail(errors.New("interrupted turn restarted"))
		}
		t.events <- probe.Event{Point: "before-output", At: time.Now()}
		t.barrier(r.Context())
		w.WriteHeader(503)
		return true
	case "rate-limit", "exhausted":
		n := t.attempts.Add(1)
		if t.Fault == "rate-limit" && n > 1 {
			return false
		}
		t.events <- probe.Event{Point: "429", At: time.Now()}
		s.log.add("faults", t.ID, fmt.Sprintf("429 attempt %d", n))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"synthetic throttling"}}`))
		return true
	}
	return false
}

func (b *bench) throttle(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	first, err := t.wait(ctx, "429", 15*time.Second)
	if err != nil {
		return time.Time{}, err
	}
	t.release()
	if t.Fault == "rate-limit" {
		if err = b.verify(ctx, t, s, []string{id}); err == nil && t.attempts.Load() != 2 {
			err = errors.New("expected one retry")
		}
		return first.At, err
	}
	path := "/v1/sessions/" + s.ExternalID
	idle, err := b.waitEvent(ctx, path, "session.status_idle")
	if err != nil {
		return first.At, err
	}
	history, err := b.call(ctx, path+"/events?order=asc&limit=100", "", nil)
	if err != nil {
		return first.At, err
	}
	b.sim.log.add("observations", t.ID, history.Data)
	if idle.Stop.Type != "retries_exhausted" || t.attempts.Load() != 1+llm.DefaultMaxRetries || !slices.ContainsFunc(history.Data, func(e event) bool { return e.Type == "session.error" }) {
		return first.At, fmt.Errorf("expected exhausted retry budget, attempts=%d stop=%s", t.attempts.Load(), idle.Stop.Type)
	}
	_, err = checkHistory(t.plan, []string{id}, history.Data, false)
	return first.At, err
}

func (b *bench) interrupt(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	claim, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	p := b.children[claim.PID]
	if p == nil {
		return zero, errors.New("missing interrupt target")
	}
	point, state := "before-output", db.HarnessInterrupted
	if t.Fault == "F11-completed" {
		point, state = "F07", "completed"
	}
	hit, err := t.wait(ctx, point, 15*time.Second)
	if err != nil {
		return zero, err
	}
	if hit.PID != 0 && (hit.PID != claim.PID || hit.Lease.Ref.UUID != claim.Lease.Ref.UUID) {
		return zero, errors.New("unexpected interrupt target")
	}
	if err = p.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		return zero, err
	}
	defer p.cmd.Process.Signal(syscall.SIGCONT)
	at := time.Now()
	path := "/v1/sessions/" + s.ExternalID
	if err = b.control(ctx, path, map[string]string{"type": "user.interrupt"}); err != nil {
		return at, err
	}
	actual, err := b.database.HarnessTurnState(ctx, claim.Lease.Ref)
	if err != nil || actual != state {
		return at, errors.Join(err, fmt.Errorf("expected %s after interrupt, got %s", state, actual))
	}
	b.sim.log.add("faults", t.ID, hit)
	b.sim.log.add("observations", t.ID, state)
	if err = p.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		return at, err
	}
	t.release()
	next, err := b.submit(ctx, path, t.Inputs[1])
	if err != nil {
		return at, err
	}
	return at, b.verify(ctx, t, s, []string{id, next})
}
