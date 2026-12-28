package codesessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxmount"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	spillToolResultMediaType     = "text/plain; charset=utf-8"
	spillToolResultRetrievalHint = "Use Read with start_line/end_line, or Grep this path to search within it."
	spillToolSegmentMaxBytes     = 48
	spillCallIDSegmentMaxBytes   = 64
)

type filestoreToolSpillStore struct {
	attachments       SessionAttachmentStore
	workspaceUUID     string
	sessionExternalID string
	logger            *slog.Logger
}

func NewFilestoreToolSpillStore(attachments SessionAttachmentStore, workspaceUUID, sessionExternalID string, logger *slog.Logger) toolpolicy.SpillStore {
	if attachments == nil || workspaceUUID == "" || sessionExternalID == "" {
		return nil
	}
	return &filestoreToolSpillStore{
		attachments:       attachments,
		workspaceUUID:     workspaceUUID,
		sessionExternalID: sessionExternalID,
		logger:            logging.LoggerOrDefault(logger),
	}
}

func (s *filestoreToolSpillStore) SaveText(ctx context.Context, input toolpolicy.SaveTextSpill) (toolpolicy.SpillRef, error) {
	if s == nil || s.attachments == nil {
		return toolpolicy.SpillRef{}, errors.New("filestore spill store is not configured")
	}
	ext, hint := toolpolicy.TextFormat(input.Content)
	if hint == "" {
		hint = spillToolResultRetrievalHint
	}
	filename := spillToolResultFilename(input.Source.ToolName, input.Source.CallID, input.Content) + ext
	namespacePath := sandboxmount.ToolResultsRoot + "/" + filename
	target := filestore.SessionAttachmentTarget{
		WorkspaceUUID:     s.workspaceUUID,
		SessionExternalID: s.sessionExternalID,
		Path:              namespacePath,
	}
	if err := s.attachments.PutSessionAttachment(ctx, target, spillToolResultMediaType, strings.NewReader(input.Content)); err != nil {
		s.logger.WarnContext(ctx, "spill tool output to filestore failed",
			"workspace_id", s.workspaceUUID,
			"session_id", s.sessionExternalID,
			"tool_name", input.Source.ToolName,
			"call_id", input.Source.CallID,
			"path", namespacePath,
			"error", err,
		)
		return toolpolicy.SpillRef{}, err
	}
	return toolpolicy.SpillRef{
		Locator:       sandboxmount.SandboxPath(namespacePath),
		Bytes:         len(input.Content),
		RetrievalHint: hint,
	}, nil
}

func spillToolResultFilename(toolName, callID, content string) string {
	toolPart := sanitizeSpillSegment(strings.ToLower(toolName), spillToolSegmentMaxBytes)
	if toolPart == "" {
		toolPart = "tool"
	}
	idPart := sanitizeSpillSegment(callID, spillCallIDSegmentMaxBytes)
	if idPart == "" {
		sum := sha256.Sum256([]byte(content))
		idPart = hex.EncodeToString(sum[:8])
	}
	return toolPart + "-" + idPart
}

func sanitizeSpillSegment(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxBytes))
	for i := 0; i < len(raw) && b.Len() < maxBytes; i++ {
		ch := raw[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if isAlphaNum || ch == '-' || ch == '_' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_-")
}

func (h *Handler) toolSpillStore(code db.CodeSession) toolpolicy.SpillStore {
	if h == nil || h.service == nil || h.service.attachments == nil {
		return nil
	}
	return NewFilestoreToolSpillStore(h.service.attachments, code.WorkspaceUUID, code.SessionExternalID, h.logger)
}

func HarnessSnapshotCanReadSpill(snapshot json.RawMessage) bool {
	if len(snapshot) == 0 {
		return false
	}
	tools, err := harnessSandboxToolsForSnapshot(snapshot, true)
	if err != nil {
		return false
	}
	for _, tool := range tools {
		switch strings.ToLower(tool.RemoteName) {
		case "read", "grep", "bash":
			return true
		}
	}
	return false
}

func SpillHarnessToolPreview(ctx context.Context, toolName, callID, text string, spillStore toolpolicy.SpillStore, sessionExternalID string, budget int) (string, bool) {
	if strings.EqualFold(toolName, "read") {
		return "", false
	}
	if spillStore == nil || sessionExternalID == "" {
		return "", false
	}
	if toolName == "" {
		toolName = "tool"
	}
	ref, err := spillStore.SaveText(ctx, toolpolicy.SaveTextSpill{
		Owner: toolpolicy.SpillOwner{SessionID: sessionExternalID},
		Source: toolpolicy.SpillSource{
			Kind:     "tool",
			ToolName: toolName,
			CallID:   callID,
			Label:    "result",
		},
		SuggestedName: toolName + ".txt",
		Content:       text,
	})
	if err != nil {
		return "", false
	}
	return toolpolicy.FormatSpilledText(text, budget, ref)
}

func applyHarnessToolOutputLimit(ctx context.Context, toolName, callID, text string, spillStore toolpolicy.SpillStore, sessionExternalID string) string {
	if len(text) <= sessioncontract.HarnessToolResultMaxBytes {
		return text
	}
	if spilled, ok := SpillHarnessToolPreview(ctx, toolName, callID, text, spillStore, sessionExternalID, sessioncontract.HarnessToolResultSpillPreviewMaxBytes); ok {
		return spilled
	}
	return toolpolicy.TruncateToolOutput(text, sessioncontract.HarnessToolResultMaxBytes, 0, "\n[Tool result truncated]")
}

func truncateHarnessMCPOutput(value string) string {
	return toolpolicy.TruncateToolOutput(value, sessioncontract.HarnessToolResultMaxBytes, 0, "\n[Tool result truncated]")
}
