package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const toolWorkerPath = "internal/mcpworker/worker.go"

var toolLossCases = []string{"tool-disconnect", "tool-before-save", "tool-after-save", "F09", "F09-idempotent"}

func toolLossEdits(edits map[string]string) {
	start := "w.completeCall(ctx, item, target.ServerName, w.callThroughProxy(callCtx, item, target, onDelta), canSpill)"
	edits[start] = `probe.ToolPoint("tool-start",item,"")
 ` + start
	save := "updated, err := w.database.CompleteHarnessMCPToolCall(writeCtx, db.HarnessMCPToolCallCompletion{"
	edits[save] = `probe.ToolPoint("tool-before-save",item,outcome.State)
 ` + save
	publish := "w.publishToolEvent(writeCtx, mcpCallFromExecution(item, serverName, outcome.State))"
	edits[publish] = `probe.ToolPoint("tool-after-save",item,outcome.State)
 ` + publish
}

func unknownToolResult(fault string) bool {
	switch fault {
	case "tool-before-save", "tool-disconnect", "F09", "F09-idempotent":
		return true
	}
	return false
}

type toolLossProof struct {
	ToolUUID                string
	PID                     int
	AppliedAt, FaultAt      time.Time
	StateAtKill, FinalState string
	Attempts, Applied       int
}

func (b *bench) runSerialFaults(ctx context.Context, s *suite) error {
	var all error
	for _, p := range s.Tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r, err := b.runOne(ctx, p)
		s.Results = append(s.Results, r)
		if err != nil {
			all = errors.Join(all, fmt.Errorf("%s: %w", p.Fault, err))
		}
	}
	return errors.Join(all, b.drain(ctx))
}

func (b *bench) toolLossFault(ctx context.Context, t *trial, session db.Session, id string) (time.Time, error) {
	defer t.release()
	start, err := t.wait(ctx, "tool-start", 20*time.Second)
	if err != nil {
		return time.Time{}, err
	}
	p := &toolLossProof{PID: start.PID, ToolUUID: start.ToolUUID}
	t.toolLoss = p
	if start.ToolUUID == "" || start.Lease.Ref.SessionUUID != session.UUID {
		return time.Time{}, errors.New("wrong tool dispatch")
	}
	err = b.interruptTool(ctx, t, start)
	t.release()
	t.confirm(p.FaultAt)
	if err == nil {
		err = b.verify(ctx, t, session, []string{id})
	}
	rows := b.sim.effects.forCase(t.ID)
	p.Attempts = len(rows)
	for _, r := range rows {
		if r.Applied {
			p.Applied++
		}
	}
	if err = errors.Join(err, checkEffects(t.plan, rows)); err != nil {
		return p.FaultAt, err
	}
	if !p.valid(t.Fault) {
		return p.FaultAt, fmt.Errorf("invalid tool loss proof %+v", p)
	}
	return p.FaultAt, nil
}

func (b *bench) interruptTool(ctx context.Context, t *trial, start probe.Event) error {
	p := t.toolLoss
	worker := b.children[p.PID]
	if worker == nil || worker.name != "tool" {
		return errors.New("missing executing tool worker")
	}
	point := "effect"
	if t.Fault == "tool-before-save" || t.Fault == "tool-after-save" {
		point = t.Fault
	}
	hit, err := t.wait(ctx, point, 20*time.Second)
	if err != nil {
		return err
	}
	rows := b.sim.effects.forCase(t.ID)
	if len(rows) != 1 || !rows[0].Applied || rows[0].Operation.ID != t.ID+"-a" {
		return errors.New("missing durable side effect")
	}
	p.AppliedAt = rows[0].At
	if t.Fault == "tool-disconnect" {
		p.FaultAt = hit.At
		b.sim.log.add("faults", t.ID, "MCP response disconnected after durable effect")
	} else {
		if point != "effect" && (hit.PID != p.PID || hit.ToolUUID != p.ToolUUID || hit.SettledState != db.HarnessMCPCallStateSucceeded || hit.At.Before(p.AppliedAt)) {
			return errors.New("wrong tool result barrier")
		}
		call, err := b.readToolCall(ctx, start)
		if err != nil {
			return err
		}
		p.StateAtKill = call.State
		p.FaultAt, err = b.restart(ctx, t, worker)
		if err != nil {
			return err
		}
	}
	return poll(ctx, 35*time.Second, func() (bool, error) {
		call, err := b.readToolCall(ctx, start)
		if err != nil {
			return false, err
		}
		p.FinalState = call.State
		return db.HarnessMCPCallDone(call.State), nil
	})
}

func (b *bench) readToolCall(ctx context.Context, start probe.Event) (db.HarnessMCPToolCall, error) {
	ref := start.Lease.Ref
	call, err := b.database.GetHarnessMCPToolCallByUUID(ctx, ref.OrganizationUUID, ref.WorkspaceUUID, start.ToolUUID)
	if err == nil && (call.SessionUUID != ref.SessionUUID || call.ExecutionTurnUUID != ref.UUID) {
		return call, errors.New("tool call belongs to another turn")
	}
	return call, err
}

func (p *toolLossProof) valid(fault string) bool {
	if p == nil || p.PID <= 0 || p.ToolUUID == "" || p.AppliedAt.IsZero() || p.FaultAt.Before(p.AppliedAt) || p.Applied != 1 {
		return false
	}
	switch fault {
	case "tool-after-save":
		return p.Attempts == 1 && p.StateAtKill == db.HarnessMCPCallStateSucceeded && p.FinalState == db.HarnessMCPCallStateSucceeded
	case "tool-disconnect":
		return p.Attempts == 1 && p.StateAtKill == "" && p.FinalState == db.HarnessMCPCallStateConnectionFailed
	case "F09", "F09-idempotent", "tool-before-save":
		want := 1
		if fault == "F09-idempotent" {
			want = 2
		}
		return p.Attempts == want && p.StateAtKill == db.HarnessMCPCallStateRunning && p.FinalState == db.HarnessMCPCallStateLost
	}
	return false
}

func (s *suite) checkToolLoss() error {
	if !s.MCPPreflight || s.ConvergedAt == nil || len(s.Results) != len(toolLossCases) {
		return errors.New("missing tool loss evidence")
	}
	for i, r := range s.Results {
		if r.Fault != toolLossCases[i] || !r.ToolLoss.valid(r.Fault) {
			return fmt.Errorf("invalid tool loss proof for %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) toolLossReport() string {
	if s.Profile != "tool-loss" {
		return ""
	}
	out := "\n## External MCP effects\n\n| Case | State at kill | First call terminal state | Attempts | Effects applied | Recovery ms |\n|---|---|---|---|---|---|\n"
	for _, r := range s.Results {
		if p := r.ToolLoss; p != nil {
			out += fmt.Sprintf("| %s | %s | %s | %d | %d | %d |\n", r.Fault, p.StateAtKill, p.FinalState, p.Attempts, p.Applied, r.RecoveryMS)
		}
	}
	return out
}
