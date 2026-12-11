package codesessions

import (
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessToolPipelineRejectsDeniedAndEnforcesGuards(t *testing.T) {
	denied := evaluateHarnessToolBeforeDispatch(t.Context(), "Bash", harness.ToolPoolSandbox, resolvedToolPermissionDeny)
	if denied.Kind != harness.PreToolDeny {
		t.Fatalf("deny decision = %+v, want PreToolDeny", denied)
	}
	if checkHarnessToolExecutionGuard(t.Context(), "bash", harness.ToolPoolSandbox, resolvedToolPermissionAsk, "", true) {
		t.Fatal("guard allowed unapproved ask tool")
	}
	if checkHarnessToolExecutionGuard(t.Context(), "bash", harness.ToolPoolSandbox, resolvedToolPermissionAllow, "", false) {
		t.Fatal("guard allowed disabled tool")
	}
}

func TestHarnessToolPipelineEvaluatesAskAndNormalizesResults(t *testing.T) {
	ask := evaluateHarnessToolBeforeDispatch(t.Context(), "Bash", harness.ToolPoolSandbox, resolvedToolPermissionAsk)
	if ask.Kind != harness.PreToolAsk {
		t.Fatalf("ask decision = %+v, want PreToolAsk", ask)
	}
	if !checkHarnessToolExecutionGuard(t.Context(), "bash", harness.ToolPoolSandbox, resolvedToolPermissionAsk, "allow", true) {
		t.Fatal("guard rejected explicitly approved ask tool")
	}

	bashCall := db.SandboxToolCall{
		UUID:     "call_bash",
		ToolName: "bash",
		State:    "succeeded",
		Result: json.RawMessage(`{
			"content":[{"type":"text","text":"hello\n"}],
			"structuredContent":{"stdout":"hello\n","stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false}
		}`),
	}
	bashResult := harnessSandboxContent(bashCall)
	if bashResult.Failed || bashResult.Text != "hello\n" {
		t.Fatalf("bash result = %+v, want exact stdout", bashResult)
	}

	huge := strings.Repeat("x", sessioncontract.HarnessToolResultMaxBytes+512)
	rawMCP, err := json.Marshal(map[string]any{
		"content": []map[string]string{{"type": "text", "text": huge}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpResult := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, rawMCP, "")
	if mcpResult.Failed || len(mcpResult.Text) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(mcpResult.Text, "\n[Tool result truncated]") {
		t.Fatalf("mcp truncated result len=%d failed=%t", len(mcpResult.Text), mcpResult.Failed)
	}

	controlOut := harnessToolExecutorInstance().Settle(t.Context(), harness.ToolExecution{
		Call: harness.ToolCall{ID: "ctrl-1", Name: "skill"},
		Pool: harness.ToolPoolControl,
	}, harness.ToolResult{Text: huge})
	if controlOut.Result.Text != huge {
		t.Fatalf("control pool output was unexpectedly truncated: got len=%d want len=%d", len(controlOut.Result.Text), len(huge))
	}

	if got := harnessCompletionPool(sessioncontract.HarnessSkillTool); got != harness.ToolPoolControl {
		t.Fatalf("skill pool = %q, want control", got)
	}
	if got := harnessCompletionPool("subagent"); got != harness.ToolPoolControl {
		t.Fatalf("subagent pool = %q, want control", got)
	}
	if got := harnessCompletionPool("Bash"); got != harness.ToolPoolSandbox {
		t.Fatalf("bash pool = %q, want sandbox", got)
	}
}
