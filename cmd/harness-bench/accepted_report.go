package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type acceptedProof struct {
	WarmTurn, Turn   string
	Receiver, Writer int
	Epochs           []int64
	ModelCalls       int32
	Commits          int
	Sequence         []string
	Fenced           []string
	Resumed, Done    time.Time
}

type acceptedEvents map[string][]probe.Event

func (e acceptedEvents) one(key string) probe.Event {
	if len(e[key]) != 1 {
		return probe.Event{}
	}
	return e[key][0]
}

func (r *acceptedRun) audit() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := &r.proof
	p.Receiver, p.Turn, p.ModelCalls = r.owner, r.turn, r.attempts.Load()
	warm, events := acceptedEvents{}, acceptedEvents{}
	for _, e := range r.eventsSeen {
		switch e.Lease.Ref.UUID {
		case p.WarmTurn:
			warm[e.Point] = append(warm[e.Point], e)
		case r.turn:
			events[e.Point] = append(events[e.Point], e)
			p.Sequence = append(p.Sequence, e.Point)
			if strings.HasPrefix(e.Point, "fenced-") {
				p.Fenced = append(p.Fenced, strings.TrimPrefix(e.Point, "fenced-"))
			}
			if strings.HasPrefix(e.Point, "error-") || strings.HasPrefix(e.Point, "accepted-") || e.Point == "claim_error" || e.Point == "superseded" {
				return fmt.Errorf("unexpected %s", e.Point)
			}
		default:
			return errors.New("unexpected turn identity")
		}
	}
	initial := warm.one("claim")
	if initial.PID != r.owner || initial.Route != "global" || initial.StreamSequence == 0 || initial.Delivery != 1 || initial.Lease.Epoch <= 0 || warm.one("model-commit").PID != r.owner || warm.one("model-commit").Lease != initial.Lease || warm.one("global-ack").PID != r.owner {
		return errors.New("invalid warmup")
	}
	for _, claim := range events["claim"] {
		p.Epochs = append(p.Epochs, claim.Lease.Epoch)
	}
	p.Commits = len(events["model-commit"])
	commit := events.one("model-commit")
	p.Writer = commit.PID
	if err := r.checkWindow(events); err != nil {
		return fmt.Errorf("%w: %v", err, p.Sequence)
	}
	if !p.valid(r.Fault) || p.Done.Before(r.confirmed) {
		return fmt.Errorf("incomplete accepted evidence: %+v", p)
	}
	return nil
}

func (r *acceptedRun) checkWindow(e acceptedEvents) error {
	slot, before := e.one("direct-slot"), e.one("before-direct-claim")
	if slot.PID != r.owner || before.PID != r.owner || before.At.Before(slot.At) {
		return errors.New("missing receiver")
	}
	if r.Fault == acceptedLost {
		return r.checkLost(e)
	}
	accepted := e.one("accepted")
	if accepted.At.Before(slot.At) || accepted.At.After(r.confirmed) || len(e["reply-suppressed"]) != 0 || len(e["busy"]) != 0 {
		return errors.New("unconfirmed Accepted")
	}
	if r.Fault == acceptedStale {
		return r.checkStale(e)
	}
	claim := e.one("claim")
	if len(e["direct-held"]) != 0 || len(e["direct-return"]) != 0 || before.At.After(r.confirmed) || len(e["F02"]) != 0 || e.one("scan-published").At.Before(r.confirmed) || claim.ResumeKind != "" {
		return errors.New("missing pending fallback")
	}
	return r.checkGlobal(e, claim)
}

func (r *acceptedRun) checkGlobal(e acceptedEvents, claim probe.Event) error {
	ack, commit := e.one("global-ack"), e.one("model-commit")
	if claim.PID <= 0 || claim.PID == r.owner || claim.Route != "global" || claim.StreamSequence == 0 || claim.Delivery != 1 || claim.At.Before(r.confirmed) {
		return errors.New("invalid global claim")
	}
	if commit.Lease != claim.Lease || commit.PID != claim.PID || ack.PID != claim.PID || commit.At.Before(claim.At) || ack.At.Before(commit.At) {
		return errors.New("invalid global commit or ACK")
	}
	r.proof.Done = ack.At
	return nil
}

func (r *acceptedRun) checkLost(e acceptedEvents) error {
	claim, busy, settled := e.one("claim"), e.one("busy"), e.one("settled")
	if len(e["scan-published"]) != 0 || e.one("reply-suppressed").PID != r.owner || len(e["accepted"]) != 0 || e.one("F02").At.Before(r.confirmed) {
		return errors.New("missing lost reply fallback")
	}
	if !heldBy(e, claim, r.owner) || !leaseBlocked(busy, claim) {
		return errors.New("no overlapping global lease conflict")
	}
	commit, end := e.one("model-commit"), e.one("direct-end")
	if commit.PID != r.owner || commit.Lease != claim.Lease || commit.At.Before(busy.At) || end.PID != r.owner || end.SettledState != "completed" || end.At.Before(commit.At) {
		return errors.New("wrong direct writer")
	}
	ack := e.one("duplicate-ack")
	if settled.SettledState != "completed" || settled.Route != "global" || !nextDelivery(busy, settled) || settled.At.Before(end.At) || ack.PID != settled.PID || ack.At.Before(settled.At) {
		return errors.New("unconfirmed duplicate disposal")
	}
	r.proof.Done = ack.At
	return nil
}

func leaseBlocked(busy, claim probe.Event) bool {
	return busy.Route == "global" && busy.ResumeKind == "" && busy.RemainingMS > 0 && busy.Delivery == 1 && busy.StreamSequence > 0 && !busy.At.Before(claim.At) && (busy.Failure == "model_lease_held" || busy.Failure == "turn_lease_held")
}

func heldBy(e acceptedEvents, claim probe.Event, pid int) bool {
	held := e.one("direct-held")
	return claim.Route == "direct" && claim.StreamSequence == 0 && claim.Delivery == 0 && claim.PID == pid && held.PID == pid && held.Lease == claim.Lease
}

func (r *acceptedRun) checkStale(e acceptedEvents) error {
	if len(e["claim"]) != 2 {
		return errors.New("expected two claims")
	}
	old, next := e["claim"][0], e["claim"][1]
	if len(e["F02"]) != 0 || len(e["scan-published"]) != 0 || !heldBy(e, old, r.owner) || e.one("direct-held").At.After(r.confirmed) || !isTakeover(old, next) || next.ResumeKind != db.HarnessTurnRecovery || r.proof.Resumed.Before(next.At) {
		return errors.New("invalid suspended owner takeover")
	}
	last := r.proof.Resumed
	for _, action := range []string{"renew", "commit", "release"} {
		result := e.one("fenced-" + action)
		if result.PID != old.PID || result.Lease != old.Lease || result.At.Before(last) {
			return fmt.Errorf("stale %s not fenced", action)
		}
		last = result.At
	}
	returned := e.one("direct-return")
	if returned.PID != old.PID || returned.At.Before(last) || e.one("model-commit").At.Before(returned.At) {
		return errors.New("old worker did not return before successor commit")
	}
	return r.checkGlobal(e, next)
}

func (p *acceptedProof) valid(fault string) bool {
	if p == nil || p.Turn == "" || p.WarmTurn == "" || p.WarmTurn == p.Turn || p.Receiver <= 0 || p.Writer <= 0 || p.Commits != 1 || p.ModelCalls != 2 || p.Done.IsZero() || len(p.Epochs) == 0 || p.Epochs[0] <= 0 {
		return false
	}
	switch fault {
	case acceptedCrash:
		return p.Writer != p.Receiver && len(p.Epochs) == 1
	case acceptedLost:
		return p.Writer == p.Receiver && len(p.Epochs) == 1
	case acceptedStale:
		return p.Writer != p.Receiver && len(p.Epochs) == 2 && p.Epochs[1] > p.Epochs[0] && slices.Equal(p.Fenced, []string{"renew", "commit", "release"})
	}
	return false
}

func (s *suite) checkAccepted() error {
	if s.ConvergedAt == nil || len(s.Results) != len(acceptedCases) {
		return errors.New("incomplete Accepted suite")
	}
	for i, r := range s.Results {
		if r.Fault != acceptedCases[i] || !r.Accepted.valid(r.Fault) || r.Accepted.Done.After(*s.ConvergedAt) {
			return fmt.Errorf("invalid evidence for %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) acceptedReport() string {
	if s.Profile != acceptedProfile {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Accepted delivery\n\n| Case | Direct PID | Writer PID | Target epochs | Model calls incl. warmup | Target commits | Fenced writes | Fault to final ACK (ms) |\n|---|---:|---:|---|---:|---:|---|---:|\n")
	for _, r := range s.Results {
		if p := r.Accepted; p != nil {
			fmt.Fprintf(&out, "| %s | %d | %d | %v | %d | %d | %s | %d |\n", r.Fault, p.Receiver, p.Writer, p.Epochs, p.ModelCalls, p.Commits, strings.Join(p.Fenced, ", "), r.RecoveryMS)
		}
	}
	return out.String()
}
