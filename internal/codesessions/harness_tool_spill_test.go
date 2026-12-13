package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type recordingToolSpillAttachments struct {
	targets []filestore.SessionAttachmentTarget
	bodies  map[string]string
	err     error
}

func (r *recordingToolSpillAttachments) PutSessionAttachment(_ context.Context, target filestore.SessionAttachmentTarget, _ string, body io.Reader) error {
	if r.err != nil {
		return r.err
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if r.bodies == nil {
		r.bodies = make(map[string]string)
	}
	r.targets = append(r.targets, target)
	r.bodies[target.Path] = string(raw)
	return nil
}

func (r *recordingToolSpillAttachments) CopyFileToSessionAttachment(context.Context, filestore.SessionAttachmentTarget, db.FileRecord) error {
	return nil
}

func TestHarnessToolPipelineSpillsOversizedSandboxAndMCPResults(t *testing.T) {
	attachments := &recordingToolSpillAttachments{}
	spillStore := NewFilestoreToolSpillStore(attachments, "ws_uuid_1", "sess_ext_1", nil)
	head := "HEAD_MARKER=12345\n"
	mid := "MIDDLE_SECRET=99999\n"
	tail := "TAIL_MARKER=54321\n"
	huge := head + strings.Repeat("A", 40<<10) + mid + strings.Repeat("B", 40<<10) + tail

	sandboxPayload, err := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": huge}},
	})
	if err != nil {
		t.Fatal(err)
	}
	bashCall := db.SandboxToolCall{
		UUID:     "call_bash_01",
		ToolName: "bash",
		State:    "succeeded",
		Result:   sandboxPayload,
	}
	bashRes := harnessSandboxResultWithSpill(t.Context(), bashCall, spillStore, "sess_ext_1")
	if bashRes.Failed {
		t.Fatalf("unexpected failed bash result: %+v", bashRes)
	}
	if len(bashRes.Text) > sessioncontract.HarnessToolResultSpillPreviewMaxBytes {
		t.Fatalf("spilled bash preview len = %d, want <= %d", len(bashRes.Text), sessioncontract.HarnessToolResultSpillPreviewMaxBytes)
	}
	if !strings.Contains(bashRes.Text, head) || !strings.Contains(bashRes.Text, tail) || strings.Contains(bashRes.Text, mid) {
		t.Fatalf("spilled bash preview missing head/tail or leaked mid: %q", bashRes.Text)
	}
	wantPath := "/tool_results/bash-call_bash_01.txt"
	if attachments.bodies[wantPath] != huge {
		t.Fatalf("spilled filestore body mismatch for %s (got len=%d, want len=%d)", wantPath, len(attachments.bodies[wantPath]), len(huge))
	}
	if !strings.Contains(bashRes.Text, "/mnt/user-data/tool_results/bash-call_bash_01.txt") || !toolpolicy.HasSpillNotice(bashRes.Text) {
		t.Fatalf("missing spill notice or sandbox locator in %q", bashRes.Text)
	}

	readCall := db.SandboxToolCall{
		UUID:     "call_read_01",
		ToolName: "read",
		State:    "succeeded",
		Result:   sandboxPayload,
	}
	readRes := harnessSandboxResultWithSpill(t.Context(), readCall, spillStore, "sess_ext_1")
	if len(readRes.Text) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(readRes.Text, "\n[Tool result truncated]") {
		t.Fatalf("read should skip spill and fall back to hard truncation, got len=%d", len(readRes.Text))
	}
	if len(attachments.targets) != 1 {
		t.Fatalf("read should not spill to filestore, got %d writes", len(attachments.targets))
	}

	mcpRes := FormatHarnessMCPResultWithSpill(t.Context(), db.HarnessMCPCallStateSucceeded, sandboxPayload, "", "mcp__docs__fetch", "call_mcp_01", spillStore, "sess_ext_1")
	if mcpRes.Failed || len(mcpRes.Text) > sessioncontract.HarnessToolResultSpillPreviewMaxBytes || !toolpolicy.HasSpillNotice(mcpRes.Text) {
		t.Fatalf("unexpected spilled mcp result: len=%d text=%q", len(mcpRes.Text), mcpRes.Text)
	}
	wantMCPPath := "/tool_results/mcp__docs__fetch-call_mcp_01.txt"
	if attachments.bodies[wantMCPPath] != huge {
		t.Fatalf("spilled mcp body mismatch for %s", wantMCPPath)
	}

	attachments.err = errors.New("filestore unavailable")
	fallback := harnessSandboxResultWithSpill(t.Context(), bashCall, spillStore, "sess_ext_1")
	if fallback.Failed || len(fallback.Text) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(fallback.Text, "\n[Tool result truncated]") {
		t.Fatalf("spill failure should fall back to truncation, got %+v", fallback)
	}
}

func TestHarnessSnapshotCanReadSpill(t *testing.T) {
	mcpOnly := json.RawMessage(`{"tools":[{"type":"mcp_toolset","mcp_server_name":"docs"}]}`)
	if HarnessSnapshotCanReadSpill(mcpOnly) {
		t.Fatal("expected MCP-only agent snapshot to disable spill")
	}
	if HarnessSnapshotCanReadSpill(nil) {
		t.Fatal("expected empty snapshot to disable spill")
	}
	writeOnly := json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"write","enabled":true}]}]}`)
	if HarnessSnapshotCanReadSpill(writeOnly) {
		t.Fatal("expected write-only agent snapshot to disable spill")
	}
	withRead := json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)
	if !HarnessSnapshotCanReadSpill(withRead) {
		t.Fatal("expected snapshot with read tool to enable spill")
	}
	withGrep := json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"grep","enabled":true}]}]}`)
	if !HarnessSnapshotCanReadSpill(withGrep) {
		t.Fatal("expected snapshot with grep tool to enable spill")
	}
}
