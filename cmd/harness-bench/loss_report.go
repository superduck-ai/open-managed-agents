package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func (l lossRun) audit(ctx context.Context, b *bench) error {
	t, p := l.t, l.proof
	if err := b.verify(ctx, t, l.session, []string{p.Receipt}); err != nil {
		return err
	}
	p.ModelCalls = t.attempts.Load()
	t.mu.Lock()
	events := slices.Clone(t.eventsSeen)
	t.mu.Unlock()
	if p.Settlement != nil {
		session, found, err := b.database.GetSession(ctx, b.workspace, l.session.ExternalID)
		if err != nil || !found {
			return errors.Join(err, errors.New("missing settlement session"))
		}
		if err = p.Settlement.readUsage(session.Usage); err != nil {
			return err
		}
		if q := p.Settlement.Ledger; q != nil {
			history, err := b.eventHistory(ctx, "/v1/sessions/"+l.session.ExternalID)
			if err != nil {
				return err
			}
			if err = q.record(t.finalTurn, events, history); err != nil {
				return err
			}
		}
		return p.auditSettlement(t.Fault, t.finalTurn, events)
	}
	return p.auditEvents(t.Fault, t.finalTurn, events)
}

func (p *lossProof) auditEvents(fault, turn string, events []probe.Event) error {
	var owner probe.Event
	var terminalPID int
	for _, e := range events {
		switch e.Point {
		case "claim":
			owner = e
			p.Claims++
			p.StreamSequence, p.ClaimDelivery = e.StreamSequence, e.Delivery
			if e.Delivery == 0 || e.StreamSequence == 0 || e.PID <= 0 || e.Lease.Epoch <= 0 {
				return errors.New("unexpected initial delivery")
			}
		case "model-commit", "model-reply-lost":
			if e.PID != owner.PID || e.Lease != owner.Lease {
				return errors.New("wrong model writer")
			}
			if e.Point == "model-commit" {
				p.Commits++
			}
		case "F07", "ack-lost", "ack-confirmed", "ack-reply-lost":
			if e.PID != owner.PID {
				return errors.New("wrong acknowledging worker")
			}
		case "settled":
			if !outageCompletion(e) || e.Delivery <= owner.Delivery || e.StreamSequence != owner.StreamSequence {
				return errors.New("unexpected terminal redelivery")
			}
			p.Delivery = e.Delivery
			terminalPID = e.PID
		case "settled-ack":
			if e.PID != terminalPID || terminalPID <= 0 {
				return errors.New("wrong terminal worker")
			}
		case "claim_error", "busy", "superseded":
			return fmt.Errorf("unexpected %s", e.Point)
		default:
			continue
		}
		if e.Lease.Ref.UUID != turn || e.Lease.Ref != owner.Lease.Ref {
			return errors.New("different turn")
		}
		p.Sequence = append(p.Sequence, e.Point)
	}
	if !p.valid(fault) {
		return fmt.Errorf("inconsistent loss evidence: %+v", p)
	}
	return nil
}

func (p *lossProof) valid(fault string) bool {
	if p == nil || p.FaultAt.IsZero() || p.RecoveredAt.Before(p.FaultAt) || p.Receipt == "" || p.ReceiptChecks != 2 || p.Claims != 1 || p.Commits != 1 || p.ModelCalls != 1 {
		return false
	}
	expected := []string{"claim", "model-commit"}
	if fault == "model-reply" || fault == "model-and-ack" {
		expected = append(expected, "model-reply-lost")
	}
	expected = append(expected, "F07")
	if p.ClaimDelivery == 0 || p.StreamSequence == 0 {
		return false
	}
	redelivered := false
	switch fault {
	case "ack-request", "model-and-ack":
		expected = append(expected, "ack-lost", "settled", "settled-ack")
		redelivered = true
	case "ack-reply":
		expected = append(expected, "ack-confirmed", "ack-reply-lost")
	case "api-reply", "model-reply":
		expected = append(expected, "ack-confirmed")
	default:
		return false
	}
	return slices.Equal(p.Sequence, expected) && ((redelivered && p.Delivery > p.ClaimDelivery) || (!redelivered && p.Delivery == 0))
}

func (s *suite) checkLoss() error {
	if s.ConvergedAt == nil || len(s.Results) != len(lossCases) {
		return errors.New("incomplete response loss suite")
	}
	for i, r := range s.Results {
		if r.Fault != lossCases[i] || !r.Loss.valid(r.Fault) || s.ConvergedAt.Before(r.Loss.RecoveredAt) {
			return fmt.Errorf("missing response loss evidence for %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) lossReport() string {
	if s.Profile != "response-loss" {
		return ""
	}
	out := "\n## Response loss\n\n| Case | Matching retries | Model calls | Commits | Loss to final ACK observation (ms) | Worker events |\n|---|---|---|---|---|---|\n"
	for _, r := range s.Results {
		if p := r.Loss; p != nil {
			out += fmt.Sprintf("| %s | %d | %d | %d | %d | %s |\n", r.Fault, p.ReceiptChecks, p.ModelCalls, p.Commits, r.RecoveryMS, strings.Join(p.Sequence, " → "))
		}
	}
	return out
}
