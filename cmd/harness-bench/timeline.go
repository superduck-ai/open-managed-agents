package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type timeline struct {
	shutdown                       *shutdownTrace
	mu                             sync.Mutex
	eventsSeen                     []probe.Event
	confirmed, takeover, completed time.Time
	finalTurn                      string
}

type phases struct {
	DirectClaims      int            `json:"direct_claims"`
	GlobalClaims      int            `json:"global_claims"`
	RecoveryClaims    int            `json:"recovery_claims"`
	RecoveryReceived  *time.Time     `json:"recovery_received_at,omitempty"`
	Shutdown          *shutdownTrace `json:"shutdown,omitempty"`
	TailApplied       int            `json:"shortened_retries"`
	Fault             *time.Time     `json:"fault_confirmed_at"`
	Redelivery        *time.Time     `json:"first_redelivery_at"`
	Takeover          *time.Time     `json:"takeover_at"`
	Progress          *time.Time     `json:"first_progress_at"`
	Completed         *time.Time     `json:"completed_at"`
	Attempts          int            `json:"claim_attempts"`
	Failures          map[string]int `json:"claim_failures"`
	TailOpportunities int            `json:"tail_opportunities"`
	MaxReductionMS    int64          `json:"max_local_delay_reduction_ms"`
}

func (t *timeline) observe(e probe.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.eventsSeen = append(t.eventsSeen, e)
}

func (t *timeline) sentImmediate(owner probe.Event) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, e := range t.eventsSeen {
		if e.Point == "immediate-nak" && e.Lease == owner.Lease && e.PID == owner.PID {
			return true
		}
	}
	return false
}

func (t *timeline) confirm(at time.Time) {
	if t.confirmed.IsZero() {
		t.confirmed = at
	}
}

func observed(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

func (t *trial) summary() *phases {
	if t.Fault == "baseline" || t.Fault == "preflight" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p := &phases{Shutdown: t.shutdown, Fault: observed(t.confirmed), Takeover: observed(t.takeover), Completed: observed(t.completed), Failures: map[string]int{}}
	owners := map[string]probe.Event{}
	for _, e := range t.eventsSeen {
		p.countClaim(e)
		p.observeOwner(e, owners)
		if p.Fault == nil || e.At.Before(*p.Fault) {
			continue
		}
		if e.ReceivedAt != nil && e.Delivery > 1 && !e.ReceivedAt.Before(*p.Fault) && (p.Redelivery == nil || e.ReceivedAt.Before(*p.Redelivery)) {
			p.Redelivery = e.ReceivedAt
		}
		if (e.Point == "F12-after" || e.Point == "model-commit" || e.Point == "F07" || e.Point == "direct-end") && (p.Progress == nil || e.At.Before(*p.Progress)) {
			p.Progress = observed(e.At)
		}
		if (e.Point == "F07" || e.Point == "direct-end") && e.Lease.Ref.UUID == t.finalTurn && p.Completed != nil && e.At.Before(*p.Completed) {
			p.Completed = observed(e.At)
		}
	}
	if p.Completed != nil && p.Progress != nil && p.Completed.Before(*p.Progress) {
		p.Progress = p.Completed
	}
	return p
}

func (p *phases) observeOwner(e probe.Event, owners map[string]probe.Event) {
	if e.Point != "claim" {
		return
	}
	switch e.Route {
	case "direct":
		p.DirectClaims++
	case "global":
		p.GlobalClaims++
	}
	if e.ResumeKind == db.HarnessTurnRecovery {
		p.RecoveryClaims++
		if p.Fault != nil && e.ReceivedAt != nil && !e.ReceivedAt.Before(*p.Fault) && p.RecoveryReceived == nil {
			p.RecoveryReceived = e.ReceivedAt
		}
	}
	if p.Fault != nil {
		key := e.Lease.Ref.UUID
		if e.At.Before(*p.Fault) {
			owners[key] = e
		} else if prior, ok := owners[key]; ok && p.Takeover == nil && isTakeover(prior, e) {
			p.Takeover = observed(e.At)
		}
	}
}

func isTakeover(prior, current probe.Event) bool {
	return current.Lease.Ref == prior.Lease.Ref && prior.Lease.Epoch > 0 && current.Lease.Epoch > prior.Lease.Epoch && prior.PID != current.PID && nextDelivery(prior, current)
}

func (p *phases) validTakeover() bool {
	if p == nil || p.Attempts < 2 {
		return false
	}
	var prev *time.Time
	received := p.Redelivery
	if received == nil {
		received = p.RecoveryReceived
	}
	for _, at := range []*time.Time{p.Fault, received, p.Takeover, p.Progress, p.Completed} {
		if at == nil || prev != nil && at.Before(*prev) {
			return false
		}
		prev = at
	}
	return true
}

func (p *phases) offset(at *time.Time) string {
	if at == nil || p.Fault == nil {
		return "—"
	}
	return fmt.Sprint(at.Sub(*p.Fault).Milliseconds())
}

func (s *suite) phaseReport() string {
	var out strings.Builder
	for _, r := range s.Results {
		p := r.Phases
		if p == nil {
			continue
		}
		if out.Len() == 0 {
			fmt.Fprintf(&out, "\n\n### Recovery stages · %s · recovery only %t\n\nMilliseconds after confirmed fault. Missing observations use —.\n\n", s.Strategy, s.RecoveryOnly)
			out.WriteString("| Case | Direct claims | Global claims | Recovery claims | Recovery received | Redelivery | Takeover | Progress | Completed | Claims | Failures | Shortened retries |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|\n")
		}
		fmt.Fprintf(&out, "| %s | %d | %d | %d | %s | %s | %s | %s | %s | %d | %v | %d |\n", r.Fault, p.DirectClaims, p.GlobalClaims, p.RecoveryClaims, p.offset(p.RecoveryReceived), p.offset(p.Redelivery), p.offset(p.Takeover), p.offset(p.Progress), p.offset(p.Completed), p.Attempts, p.failureCounts(), p.TailApplied)
	}
	s.writeShutdown(&out)
	if out.Len() > 0 && s.ConvergedAt != nil {
		fmt.Fprintf(&out, "\nSuite drain confirmed at %s.\n", s.ConvergedAt.Format(time.RFC3339Nano))
	}
	return out.String()
}

func (p *phases) countClaim(e probe.Event) {
	if e.ReceivedAt != nil {
		p.Attempts++
		if e.Failure != "" {
			p.Failures[e.Failure]++
		}
		if e.CandidateMS > 0 && e.FixedMS > e.CandidateMS {
			p.TailOpportunities++
			if e.DelayMS == e.CandidateMS {
				p.TailApplied++
			}
			p.MaxReductionMS = max(p.MaxReductionMS, e.FixedMS-e.CandidateMS)
		}
	}
}

func (p *phases) failureCounts() string {
	if len(p.Failures) == 0 {
		return "0"
	}
	var names []string
	for reason, count := range p.Failures {
		names = append(names, fmt.Sprintf("%s × %d", reason, count))
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}
