package mcpworker

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/mcpclient"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type stubMCPAttachments struct {
	blockUntilCancel bool
	writes           int
	saved            map[string]string
}

func (s *stubMCPAttachments) PutSessionAttachment(ctx context.Context, target filestore.SessionAttachmentTarget, _ string, body io.Reader) error {
	s.writes++
	if s.blockUntilCancel {
		<-ctx.Done()
		return ctx.Err()
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if s.saved == nil {
		s.saved = make(map[string]string)
	}
	s.saved[target.Path] = string(raw)
	return nil
}

func (s *stubMCPAttachments) CopyFileToSessionAttachment(context.Context, filestore.SessionAttachmentTarget, db.FileRecord) error {
	return nil
}

func TestWorkerFormatCallResultSpillTimeoutAndReadCapabilityGate(t *testing.T) {
	huge := "HEAD\n" + strings.Repeat("x", sessioncontract.HarnessToolResultMaxBytes+4096) + "\nTAIL"
	rawJSON, err := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": huge}},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := db.HarnessToolExecution{
		Turn:              db.HarnessTurnRef{WorkspaceUUID: "ws_1"},
		SessionExternalID: "sess_1",
		ToolUUID:          "tool_1",
		ToolName:          "mcp__docs__fetch",
	}
	outcome := mcpclient.CallOutcome{State: db.HarnessMCPCallStateSucceeded, Result: rawJSON}

	attachments := &stubMCPAttachments{}
	worker := New(nil, nil, Options{
		Attachments:  attachments,
		SpillTimeout: 30 * time.Millisecond,
	})

	mcpOnly := worker.formatCallResult(t.Context(), item, outcome, false, 0)
	if attachments.writes != 0 || len(mcpOnly.Text) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(mcpOnly.Text, "\n[Tool result truncated]") {
		t.Fatalf("MCP-only result should skip spill and keep 64 KiB truncation: writes=%d len=%d", attachments.writes, len(mcpOnly.Text))
	}

	spilled := worker.formatCallResult(t.Context(), item, outcome, true, 0)
	if attachments.writes != 1 || len(spilled.Text) > sessioncontract.HarnessToolResultSpillPreviewMaxBytes || !toolpolicy.HasSpillNotice(spilled.Text) {
		t.Fatalf("expected spilled preview: writes=%d len=%d text=%q", attachments.writes, len(spilled.Text), spilled.Text)
	}

	attachments.blockUntilCancel = true
	start := time.Now()
	timedOut := worker.formatCallResult(t.Context(), item, outcome, true, 0)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("spill timeout took %v, expected bounded spillTimeout", elapsed)
	}
	if timedOut.Failed || len(timedOut.Text) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(timedOut.Text, "\n[Tool result truncated]") {
		t.Fatalf("spill timeout should fall back to truncation without failing result: len=%d failed=%t", len(timedOut.Text), timedOut.Failed)
	}
}
