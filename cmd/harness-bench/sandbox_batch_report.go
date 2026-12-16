package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

func (p plan) batchCase() bool { return slices.Contains(batchCases, p.Fault) }

func (b *bench) auditBatch(ctx context.Context, t plan, p *batchProof) error {
	rows, err := b.database.ListHarnessTools(ctx, p.Turn)
	if err != nil || len(rows) != batchSize {
		return errors.Join(err, fmt.Errorf("final tool count %d", len(rows)))
	}
	for i, row := range rows {
		if row.Result == nil || row.Failed != t.batchFailed(i) {
			return fmt.Errorf("wrong result %d failed=%t", i, row.Failed)
		}
		if t.Fault == batchCancel && i > 0 {
			want := "TOOL_OUTCOME_UNKNOWN"
			if i == batchReads {
				want = "ABORTED_BEFORE_DISPATCH"
			}
			if !strings.HasPrefix(*row.Result, want) {
				return fmt.Errorf("wrong interrupt semantics %d %s", i, *row.Result)
			}
			if row.DispatchState != "cancelled" {
				return fmt.Errorf("tool %d not cancelled", i)
			}
		} else if !strings.Contains(*row.Result, t.value(i)) {
			return fmt.Errorf("wrong tool result %d: %s", i, *row.Result)
		}
		if row.SandboxCallUUID == nil {
			if i != batchReads || t.Fault != batchCancel {
				return fmt.Errorf("missing call %d", i)
			}
			p.Final[i] = "not dispatched"
			continue
		}
		scope := p.scope
		scope.CallID = row.UUID
		call, err := b.database.GetSandboxToolCall(ctx, scope)
		if err != nil {
			return err
		}
		if call.UUID != p.Calls[i] || call.Attempt != 1 || *row.SandboxCallUUID != call.UUID {
			return fmt.Errorf("replaced call %d", i)
		}
		p.Final[i] = call.State
	}
	more, err := b.database.ClaimSandboxToolCalls(ctx, p.scope, 1)
	if err != nil {
		return err
	}
	p.NoReclaim = len(more) == 0
	if p.Writes == 0 {
		for _, name := range []string{"output", "ledger"} {
			if _, err = os.Stat(p.dir + "/" + name); !errors.Is(err, os.ErrNotExist) {
				return errors.New("unexpected write after cancel")
			}
		}
	} else if err = readEffect(p.dir, t); err != nil {
		return err
	}
	if !p.valid(t) {
		return fmt.Errorf("invalid batch %v", p.Final)
	}
	return nil
}

func (p *batchProof) valid(t plan) bool {
	if p == nil || p.ReaderPID <= 0 || !p.Overlap || !p.Replayed || !p.NoReclaim || p.Histories != 2 || p.AtFault != partialBatch || p.Turn.UUID == "" {
		return false
	}
	want := [batchSize]string{"succeeded", "succeeded", "succeeded", "succeeded"}
	writes := 1
	switch t.Fault {
	case batchCancel:
		want = [batchSize]string{"succeeded", "cancelled", "cancelled", "not dispatched"}
		writes = 0
	case batchFailure:
		want[1] = "failed"
	case batchLoss:
		want[1] = "lost"
	case batchWorker:
		if p.WorkerPID <= 0 {
			return false
		}
	default:
		return false
	}
	for i, id := range p.Calls {
		if (id == "") != (i == batchReads && writes == 0) || slices.Contains(p.Calls[:i], id) {
			return false
		}
	}
	return p.Writes == writes && p.Final == want
}

func (s *suite) checkBatches() error {
	if s.ConvergedAt == nil || len(s.Results) != len(batchCases) || len(s.Tasks) != len(batchCases) {
		return errors.New("incomplete parallel sandbox suite")
	}
	for i, r := range s.Results {
		if r.Fault != batchCases[i] || !r.Batch.valid(s.Tasks[i]) {
			return fmt.Errorf("invalid batch %s", r.ID)
		}
	}
	return nil
}

func (s *suite) batchReport() string {
	if s.Profile != "sandbox-batch" {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Parallel Sandbox calls (local executor, simulated E2B)\n\n|Case|Read A|Read B|Read C|Write|Writes|Histories|\n|---|---|---|---|---|---|---|\n")
	for _, r := range s.Results {
		if p := r.Batch; p != nil {
			fmt.Fprintf(&out, "|%s|%s|%d|%d|\n", r.Fault, strings.Join(p.Final[:], "|"), p.Writes, p.Histories)
		}
	}
	return out.String()
}

func (p *batchProof) history(t plan, events []event) error {
	uses := map[string]int{}
	seen := map[string]bool{}
	for i := range batchSize {
		uses[maevents.ToolUseEventID(p.scope.CodeSessionID, t.batchID(i), "")] = i
	}
	started := map[string]bool{}
	for _, e := range events {
		switch e.Type {
		case "agent.tool_use":
			if _, ok := uses[e.ID]; !ok || started[e.ID] {
				return fmt.Errorf("unexpected public tool %s", e.ID)
			}
			started[e.ID] = true
		case "agent.tool_result":
			i := uses[e.ToolUse]
			if !started[e.ToolUse] || seen[e.ToolUse] || e.Failed != t.batchFailed(i) || len(e.Content) != 1 || !strings.Contains(e.Content[0].Text, t.value(i)) {
				return fmt.Errorf("wrong public result %d %+v", i, e)
			}
			seen[e.ToolUse] = true
		}
	}
	if len(seen) != batchSize {
		return fmt.Errorf("got %d public results", len(seen))
	}
	return nil
}
