package codesessions

import (
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessToolPolicyChecks(t *testing.T) {
	lease := &db.HarnessTurnLease{}
	askReq := &ModelRequest{harnessLease: lease}
	bashTool := ModelRequestToolUse{Name: "Bash"}
	if !harnessToolAsks(askReq, bashTool, resolvedToolPermissionAsk) {
		t.Fatal("expected ask permission on sandbox tool to require confirmation")
	}
	if harnessToolAsks(askReq, bashTool, resolvedToolPermissionAllow) {
		t.Fatal("expected allow permission on sandbox tool not to require confirmation")
	}
	if harnessToolAsks(askReq, bashTool, resolvedToolPermissionDeny) {
		t.Fatal("expected deny permission on sandbox tool not to require confirmation")
	}
	if harnessPermissionAllowsExecution(resolvedToolPermissionAsk, "") {
		t.Fatal("allowed unapproved ask tool")
	}
	if !harnessPermissionAllowsExecution(resolvedToolPermissionAsk, "allow") {
		t.Fatal("rejected explicitly approved ask tool")
	}
	if harnessPermissionAllowsExecution(resolvedToolPermissionDeny, "allow") {
		t.Fatal("allowed denied tool")
	}
}

func TestHarnessToolResultNormalizationAndPools(t *testing.T) {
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
