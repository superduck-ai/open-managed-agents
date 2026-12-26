package codesessions

import (
	"context"
	"log/slog"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessmemory"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (h *Handler) observeHarnessMemory(ctx context.Context, status db.HarnessToolEventStatus, turn db.HarnessTurnRef, tool db.HarnessTool, result sessioncontract.HarnessToolResult) {
	if status != db.HarnessToolEventSettled || h.logger == nil || !h.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	op, ok := harnessmemory.Parse(tool.Name, tool.Arguments)
	if !ok {
		return
	}
	h.logger.DebugContext(ctx, "harness memory tool settled",
		"session_uuid", turn.SessionUUID, "thread_uuid", turn.EffectiveThreadUUID(), "tool_uuid", tool.UUID,
		"tool", op.Tool, "stage", op.Stage, "failed", result.Failed, "result_bytes", len(result.Text), "write_input_bytes", len(op.Written))
}
