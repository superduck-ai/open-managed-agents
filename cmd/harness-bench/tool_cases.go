package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func checkEffects(p plan, rows []effect) error {
	counts := map[string]int{}
	applied := map[string]int{}
	for _, r := range rows {
		id := r.Operation.ID
		if r.Tool != p.toolName() {
			return errors.New("wrong MCP tool in ledger")
		}
		if p.Fault != "F09-idempotent" && r.Operation.Key != "" {
			return errors.New("unexpected idempotency key")
		}
		counts[id]++
		if r.Attempt != counts[id] {
			return errors.New("invalid effect attempt sequence")
		}
		if r.Applied {
			applied[id]++
		}
		if p.Fault == "F09-idempotent" && (r.Operation.Key != "once-"+p.ID || r.Applied != (r.Attempt == 1)) {
			return errors.New("idempotency contract violated")
		}
	}
	a, b := p.ID+"-a", p.ID+"-b"
	switch p.Fault {
	case "F08-deny":
		if len(rows) == 0 {
			return nil
		}
	case "F10":
		if len(rows) == 2 && counts[a] == 1 && counts[b] == 1 && len(applied) == 0 {
			return nil
		}
	case "F09-idempotent":
		if counts[a] == 2 && len(rows) == 2 && applied[a] == 1 {
			return nil
		}
	default:
		if len(rows) == 1 && applied[a] == 1 {
			return nil
		}
	}
	return fmt.Errorf("wrong external effects for %s: %d attempts", p.Fault, len(rows))
}

func checkTools(p plan, events []event) error {
	expected := 1
	if p.Fault == "F10" || p.Fault == "F09-idempotent" {
		expected = 2
	}
	uses := map[string]int{}
	complete := map[string]bool{}
	approved := ""
	for _, e := range events {
		switch e.Type {
		case "agent.mcp_tool_use":
			if e.ID == "" || uses[e.ID] != 0 {
				return errors.New("duplicate MCP use")
			}
			uses[e.ID] = len(uses) + 1
		case "user.tool_confirmation":
			if approved != "" || uses[e.ToolUse] != 1 {
				return errors.New("invalid confirmation")
			}
			approved = e.Result
		case "agent.mcp_tool_result":
			n := uses[e.MCPUse]
			if strings.HasPrefix(p.Fault, "F08") && approved == "" {
				return errors.New("MCP result preceded approval")
			}
			if n == 0 || complete[e.MCPUse] || len(e.Content) == 0 {
				return errors.New("unpaired MCP result")
			}
			complete[e.MCPUse] = true
			if err := checkToolResult(p, e, n); err != nil {
				return err
			}
		}
	}
	if len(uses) != expected || len(complete) != expected || p.Fault == "F08" && approved != "allow" || p.Fault == "F08-deny" && approved != "deny" {
		return fmt.Errorf("incomplete MCP history uses=%d results=%d confirmation=%q", len(uses), len(complete), approved)
	}
	return nil
}

func checkToolResult(p plan, e event, n int) error {
	unknown := unknownToolResult(p.Fault) && n == 1
	if e.Failed != (unknown || p.Fault == "F08-deny") {
		return errors.New("wrong public MCP result status")
	}
	if unknown && !strings.Contains(e.Content[0].Text, "outcome is unknown") {
		return errors.New("lost call presented without uncertainty")
	}
	suffix := "-a"
	if p.Fault == "F10" && n == 2 {
		suffix = "-b"
	}
	if !e.Failed && e.Content[0].Text != p.resultText(p.ID+suffix) {
		return errors.New("wrong public MCP result")
	}
	return nil
}

func (b *bench) restart(ctx context.Context, t *trial, p *process) (time.Time, error) {
	if p == nil || p.name == "server" {
		return time.Time{}, errors.New("missing worker")
	}
	pid := p.cmd.Process.Pid
	if err := p.stop(); err != nil {
		return time.Time{}, err
	}
	at := time.Now()
	delete(b.children, pid)
	b.sim.log.add("faults", t.ID, fmt.Sprintf("%s killed %s pid=%d", t.Fault, p.name, pid))
	return at, b.start(ctx, p.name)
}

func (b *bench) control(ctx context.Context, path string, body map[string]string) error {
	_, err := b.call(ctx, path+"/events", "", map[string]any{"events": []map[string]string{body}})
	return err
}

func (b *bench) waitEvent(ctx context.Context, path, kind string) (event, error) {
	var found event
	err := poll(ctx, 20*time.Second, func() (bool, error) {
		res, err := b.call(ctx, path+"/events?order=asc&limit=100", "", nil)
		if err != nil {
			return false, err
		}
		for _, e := range res.Data {
			if e.Type == kind {
				found = e
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return found, fmt.Errorf("waiting for %s: %w", kind, err)
	}
	return found, nil
}

func (b *bench) toolFault(ctx context.Context, t *trial, s db.Session) (time.Time, error) {
	var zero time.Time
	if t.Fault == "preflight" {
		return zero, nil
	}
	path := "/v1/sessions/" + s.ExternalID
	claim, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	owner := b.children[claim.PID]
	if strings.HasPrefix(t.Fault, "F08") {
		if err = poll(ctx, 15*time.Second, func() (bool, error) {
			state, e := b.database.HarnessTurnState(ctx, claim.Lease.Ref)
			return state == db.HarnessWaitingChoice, e
		}); err != nil {
			return zero, err
		}
		use, err := b.waitEvent(ctx, path, "agent.mcp_tool_use")
		if err != nil {
			return zero, err
		}
		at, err := b.restart(ctx, t, owner)
		if err != nil {
			return at, err
		}
		decision := "deny"
		if t.Fault == "F08" {
			decision = "allow"
			t.allowed.Store(true)
		}
		return at, b.control(ctx, path, map[string]string{"type": "user.tool_confirmation", "tool_use_id": use.ID, "result": decision})
	}
	if t.Fault == "F10" {
		return b.parallelFault(ctx, t, path, owner)
	}
	if _, err = t.wait(ctx, "effect", 20*time.Second); err != nil {
		return zero, err
	}
	for _, p := range b.children {
		if p.name == "tool" {
			return b.restart(ctx, t, p)
		}
	}
	return zero, errors.New("tool worker missing")
}
