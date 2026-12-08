package harnessworker

import (
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestPrepareMCPInstructionInjectionsLifecycle(t *testing.T) {
	claim := db.HarnessTurnClaim{
		Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}},
	}
	inputs := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t", Content: cloudharness.UserMessage{Text: "Go"}},
		DedupID: "evt_1",
	}}

	if got := prepareMCPInstructionInjections(claim, nil, inputs, nil); len(got) != 0 {
		t.Fatalf("expected no injection when no instructions exist, got %+v", got)
	}

	v1 := []sessioncontract.HarnessMCPServerInstruction{
		{ServerName: "guide", Instructions: "Pass routing_code=RC1."},
	}
	first := prepareMCPInstructionInjections(claim, nil, inputs, v1)
	if len(first) != 1 || first[0].Source == nil || first[0].Source.Kind != cloudharness.MessageSourceMCPInstructions || !strings.Contains(first[0].Text, "RC1") {
		t.Fatalf("unexpected initial injection: %+v", first)
	}

	historyV1 := []cloudharness.Message{
		cloudharness.UserMessage{Text: first[0].Text, Source: first[0].Source},
	}
	if dedup := prepareMCPInstructionInjections(claim, historyV1, inputs, v1); len(dedup) != 0 {
		t.Fatalf("expected dedup on unchanged instructions, got %+v", dedup)
	}

	v2 := []sessioncontract.HarnessMCPServerInstruction{
		{ServerName: "guide", Instructions: "Pass routing_code=RC2."},
	}
	updated := prepareMCPInstructionInjections(claim, historyV1, inputs, v2)
	if len(updated) != 1 || !updated[0].Source.Update ||
		!strings.Contains(updated[0].Text, `The earlier instructions supplied by MCP server "guide" no longer apply.`) ||
		!strings.Contains(updated[0].Text, "RC2") {
		t.Fatalf("unexpected updated injection: %+v", updated)
	}

	historyV2 := append(historyV1, cloudharness.UserMessage{Text: updated[0].Text, Source: updated[0].Source})
	retired := prepareMCPInstructionInjections(claim, historyV2, inputs, nil)
	if len(retired) != 1 || !retired[0].Source.Update || len(retired[0].Source.MCPServers) != 0 ||
		!strings.Contains(retired[0].Text, `The earlier instructions supplied by MCP server "guide" no longer apply.`) {
		t.Fatalf("unexpected retirement injection: %+v", retired)
	}

	afterCompaction := prepareMCPInstructionInjections(claim, []cloudharness.Message{
		cloudharness.UserMessage{Text: "[Compacted conversation summary]\nsummary"},
	}, inputs, v2)
	if len(afterCompaction) != 1 || afterCompaction[0].Source.Update || !strings.Contains(afterCompaction[0].Text, "RC2") {
		t.Fatalf("expected fresh re-injection after compaction, got %+v", afterCompaction)
	}
}
