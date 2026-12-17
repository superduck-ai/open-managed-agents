package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const settlementProfile = "settlement"

func (s *suite) directSettlement() bool {
	return s.Strategy == "direct" && (s.Profile == settlementProfile || s.ledgerProfile())
}

const rollbackLimit = "rollback-limit"

var settlementCases = []string{"baseline", "model-reply", "rollback-once", "rollback-sustained", rollbackLimit}

type settlementProof struct {
	Direct        bool         `json:"direct,omitempty"`
	Ledger        *ledgerProof `json:"ledger,omitempty"`
	Input         int64        `json:"input_tokens"`
	Output        int64        `json:"output_tokens"`
	Epochs        []int64
	Deliveries    []uint64
	Rollbacks     int32
	FailedCommits int
}

func rollbackCount(fault string) int32 {
	switch fault {
	case "rollback-once", closeRollback:
		return 1
	case rollbackLimit:
		return 4
	case "rollback-sustained":
		return 3
	}
	return 0
}

func settlementOverlay(path, src string) (string, error) {
	var anchor, replacement string
	switch path {
	case "internal/db/cloud_harness_turns.go":
		anchor = "stored, txErr = recordHarnessEventsTx(ctx, tx, lease, codeSession, phase, events, completion, d.RuntimeUSDPerHour())"
		replacement = anchor + `
 if txErr==nil && phase==HarnessModelEnd && ctx.Value(BenchRollbackKey{})==true {return ErrBenchRollback}`
		src = strings.Replace(src, "import (", `import (
 "github.com/jackc/pgx/v5/pgconn"`, 1)
		src += `
 type BenchRollbackKey struct{}
 var ErrBenchRollback=&pgconn.PgError{Code:"40001",Message:"benchmark settlement rollback"}
 `
	case "internal/harnessworker/worker.go":
		anchor = `if state=="completed" && probe.DropReply("ack-confirmed",proofLease)`
		replacement = `if state=="failed"{probe.Send("failed-ack",proofLease,0)}
 ` + anchor
	case outageCommitPath:
		anchor = "stored,saveErr:=h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)"
		replacement = `if phase==db.HarnessModelEnd && probe.DropReply("rollback-arm",lease) {
 ctx=context.WithValue(ctx,db.BenchRollbackKey{},true)
 }
 ` + anchor + `
 if errors.Is(saveErr,db.ErrBenchRollback){probe.Send("model-rollback",lease,0)}
 if saveErr==nil&&phase==db.HarnessModelTerminalError{probe.Send("terminal-commit",lease,0)}`
	default:
		return src, nil
	}
	if strings.Count(src, anchor) != 1 {
		return "", fmt.Errorf("missing settlement anchor in %s", path)
	}
	return strings.Replace(src, anchor, replacement, 1), nil
}

func (p *settlementProof) readUsage(raw json.RawMessage) error {
	type counters struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	var c counters
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	p.Input, p.Output = c.Input, c.Output
	return nil
}

func (p *lossProof) auditSettlement(fault, turn string, events []probe.Event) error {
	q := p.Settlement
	var owner probe.Event
	for _, e := range events {
		switch e.Point {
		case "claim":
			if !validSettlementClaim(owner, e, p.Claims) {
				return errors.New("invalid settlement redelivery")
			}
			q.Direct = e.Route == "direct"
			owner = e
			p.Claims++
			p.StreamSequence = e.StreamSequence
			q.Epochs = append(q.Epochs, e.Lease.Epoch)
			q.Deliveries = append(q.Deliveries, e.Delivery)
		case "terminal-commit", "model-rollback", "model-commit", "model-reply-lost":
			if e.Lease != owner.Lease || e.PID != owner.PID {
				return errors.New("unexpected settlement writer")
			}
			if e.Point == "model-rollback" {
				q.Rollbacks++
			} else if e.Point == "terminal-commit" {
				q.FailedCommits++
			} else if e.Point == "model-commit" {
				p.Commits++
			}
		case "direct-end":
			if !q.Direct || e.Route != "direct" || e.PID != owner.PID || e.SettledState != settlementState(fault) {
				return errors.New("invalid direct completion")
			}
		case "failed-ack", "F07", "ack-confirmed":
			if q.Direct || e.PID != owner.PID {
				return errors.New("unexpected settlement ACK owner")
			}
		case "claim_error", "settled", "superseded", "busy":
			return fmt.Errorf("unexpected settlement event %s", e.Point)
		default:
			continue
		}
		if e.Lease.Ref.UUID != turn || turn == "" {
			return errors.New("settlement turn changed")
		}
		p.Sequence = append(p.Sequence, e.Point)
	}
	if !p.validSettlement(fault) {
		return fmt.Errorf("inconsistent settlement evidence: %+v calls=%d sequence=%v", q, p.ModelCalls, p.Sequence)
	}
	return nil
}

func (p *lossProof) validSettlement(fault string) bool {
	if p == nil || p.Settlement == nil {
		return false
	}
	q := p.Settlement
	n := rollbackCount(fault)
	want := []string{"claim"}
	for range n {
		want = append(want, "model-rollback")
		if len(p.Sequence) > len(want) && p.Sequence[len(want)] == "claim" {
			want = append(want, "claim")
		}
	}
	if fault == rollbackLimit {
		if q.FailedCommits != 1 || p.Commits != 0 {
			return false
		}
		want = append(want, "terminal-commit")
	} else {
		if q.FailedCommits != 0 || p.Commits != 1 {
			return false
		}
		want = append(want, "model-commit")
		if fault == "model-reply" {
			want = append(want, "model-reply-lost")
		}
	}
	if q.Direct {
		want = append(want, "direct-end")
	} else if fault == rollbackLimit {
		want = append(want, "failed-ack")
	} else {
		want = append(want, "F07", "ack-confirmed")
	}
	return p.validSettlementRoute() && p.Claims == len(q.Epochs) && len(q.Deliveries) == p.Claims && p.Claims > 0 && p.Claims == countClaims(want) && p.ModelCalls >= 1 && p.ModelCalls <= n+1 && q.Rollbacks == n && (q.Ledger != nil || q.Input == 10*int64(p.ModelCalls) && q.Output == 5*int64(p.ModelCalls)) && slices.Equal(p.Sequence, want)
}

func countClaims(points []string) int {
	n := 0
	for _, point := range points {
		if point == "claim" {
			n++
		}
	}
	return n
}

func (s *suite) checkSettlement() error {
	if s.ConvergedAt == nil || len(s.Results) != len(s.fixedCases()) {
		return errors.New("incomplete settlement run")
	}
	var budget error
	for i, r := range s.Results {
		p := r.Loss
		if r.Fault != s.fixedCases()[i] || !p.validSettlement(r.Fault) || p.Receipt == "" || p.ReceiptChecks != 2 || p.RecoveredAt.IsZero() || p.RecoveredAt.Before(p.FaultAt) || s.ConvergedAt.Before(p.RecoveredAt) {
			return fmt.Errorf("missing settlement evidence for %s", r.Fault)
		}
		if s.directSettlement() && !p.Settlement.Direct {
			return fmt.Errorf("missing direct settlement for %s", r.Fault)
		}
		err := p.checkCallBudget()
		if p.ModelCalls != 1 || p.Claims != 1 {
			err = errors.Join(err, fmt.Errorf("expected one model request and claim, got %d and %d", p.ModelCalls, p.Claims))
		}
		if s.ledgerProfile() {
			q := p.Settlement
			err = errors.Join(err, q.Ledger.check(r.Fault, s.Profile == pricedProfile, int(p.ModelCalls), q.Input, q.Output))
		}
		if err != nil {
			s.Results[i].Failure = err.Error()
			budget = errors.Join(budget, fmt.Errorf("%s: %w", r.Fault, err))
		}
	}
	return budget
}

func (s *suite) settlementReport() string {
	if s.Profile != settlementProfile {
		return ""
	}
	out := "\n## Settlement\n\n| Case | Model calls | Rollbacks | Success/failure commits | Mock input/output | PG input/output | Epochs | Deliveries | First fault to completion (ms) |\n|---|---|---|---|---|---|---|---|---|\n"
	for _, r := range s.Results {
		if p := r.Loss; p != nil && p.Settlement != nil {
			q := p.Settlement
			out += fmt.Sprintf("| %s | %d | %d | %d/%d | %d/%d | %d/%d | %v | %v | %d |\n", r.Fault, p.ModelCalls, q.Rollbacks, p.Commits, q.FailedCommits, p.ModelCalls*10, p.ModelCalls*5, q.Input, q.Output, q.Epochs, q.Deliveries, r.RecoveryMS)
		}
	}
	return out
}

func (p *lossProof) checkCallBudget() error {
	if p.Settlement != nil && p.ModelCalls > db.HarnessModelAttempts {
		return fmt.Errorf("settlement model calls %d exceeded benchmark budget %d", p.ModelCalls, db.HarnessModelAttempts)
	}
	return nil
}

func checkFailedSettlement(events []event, thread bool) error {
	failures, exhausted := 0, 0
	for _, e := range events {
		switch e.Type {
		case "session.error":
			failures++
		case "session.status_idle":
			if e.Stop.Type == "retries_exhausted" {
				exhausted++
			}
		}
	}
	if !thread && (failures != 1 || exhausted != 1) {
		return fmt.Errorf("unexpected failed settlement errors=%d exhausted=%d", failures, exhausted)
	}
	return nil
}

func validSettlementClaim(owner, e probe.Event, claims int) bool {
	if e.PID <= 0 || e.Lease.Epoch <= owner.Lease.Epoch {
		return false
	}
	if e.Route == "direct" {
		return claims == 0 && e.StreamSequence == 0 && e.Delivery == 0
	}
	return (e.Route == "" || e.Route == "global") && e.StreamSequence > 0 && e.Delivery > owner.Delivery && (claims == 0 || owner.StreamSequence == e.StreamSequence && owner.Lease.Ref == e.Lease.Ref)
}
func settlementState(fault string) string {
	if fault == rollbackLimit {
		return "failed"
	}
	return "completed"
}

func (p *lossProof) validSettlementRoute() bool {
	q := p.Settlement
	if !q.Direct {
		return p.StreamSequence > 0
	}
	return p.StreamSequence == 0 && p.Claims == 1 && len(q.Deliveries) == 1 && q.Deliveries[0] == 0
}
