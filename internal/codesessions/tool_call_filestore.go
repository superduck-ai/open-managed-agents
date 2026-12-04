package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
)

const (
	directFilestoreMaxReadBytes = 4 << 20
	directFilestoreDefaultLines = 2000
)

type SessionFilestoreToolStore interface {
	ReadSessionFile(context.Context, filestore.SessionFileTarget, int64) ([]byte, error)
	WriteSessionFile(context.Context, filestore.SessionFileTarget, []byte) error
}

func (s *Service) WithSessionFilestore(store SessionFilestoreToolStore) *Service {
	s.sessionFiles = store
	return s
}

type directFilestoreToolInput struct {
	FilePath   string `json:"file_path"`
	Content    string `json:"content"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
	Offset     int    `json:"offset"`
	Limit      int    `json:"limit"`
}

type directFilestoreToolResult struct {
	IsError bool                     `json:"isError,omitempty"`
	Content []sandboxMemoryErrorText `json:"content"`
}

func resolveDirectFilestorePath(rawPath string) (string, bool, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.ContainsRune(trimmed, 0) {
		return "", false, false
	}
	cleaned := path.Clean(trimmed)
	for _, mapping := range []struct {
		mountPrefix string
		storePrefix string
		readOnly    bool
	}{
		{"/mnt/user-data/outputs/", "/outputs/", false},
		{"/mnt/session/outputs/", "/outputs/", false},
		{"/mnt/session/uploads/", "/uploads/", true},
	} {
		if strings.HasPrefix(cleaned, mapping.mountPrefix) {
			rel := strings.TrimPrefix(cleaned, mapping.mountPrefix)
			if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
				return "", false, false
			}
			return mapping.storePrefix + rel, mapping.readOnly, true
		}
	}
	return "", false, false
}

func marshalDirectToolResult(isError bool, text string) ([]byte, error) {
	return json.Marshal(directFilestoreToolResult{
		IsError: isError,
		Content: []sandboxMemoryErrorText{{Type: "text", Text: text}},
	})
}

func formatDirectReadLines(data []byte, offset, limit int) string {
	text := string(data)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	startIdx := 0
	if offset > 1 {
		startIdx = offset - 1
	}
	if startIdx >= len(lines) {
		return ""
	}
	maxLines := limit
	if maxLines <= 0 {
		maxLines = directFilestoreDefaultLines
	}
	endIdx := startIdx + maxLines
	if endIdx > len(lines) {
		endIdx = len(lines)
	}
	var out strings.Builder
	for i := startIdx; i < endIdx; i++ {
		if i > startIdx {
			out.WriteByte('\n')
		}
		fmt.Fprintf(&out, "%d\t%s", i+1, lines[i])
	}
	return out.String()
}

func (h *Handler) tryExecuteDirectFilestoreToolCall(
	ctx context.Context,
	session db.CodeSession,
	request toolCallSubmission,
) (string, []byte, bool, error) {
	if h.service.sessionFiles == nil || !usesBrainClaimTransport(session) || session.SessionExternalID == "" {
		return "", nil, false, nil
	}
	if request.Tool != "read" && request.Tool != "write" && request.Tool != "edit" {
		return "", nil, false, nil
	}
	var input directFilestoreToolInput
	if err := json.Unmarshal(request.Input, &input); err != nil {
		return "", nil, false, nil
	}
	storePath, readOnly, ok := resolveDirectFilestorePath(input.FilePath)
	if !ok {
		return "", nil, false, nil
	}
	if work, workErr := h.db.GetLatestEnvironmentWorkForSession(ctx, session.WorkspaceUUID, session.EnvironmentExternalID, session.SessionUUID); workErr == nil {
		if _, found, sbxErr := h.db.GetPendingEnvironmentSandboxForWork(ctx, work); sbxErr != nil || found {
			return "", nil, false, nil
		}
	} else if !errors.Is(workErr, db.ErrNotFound) {
		return "", nil, false, nil
	}
	if _, err := h.db.GetResumableEnvironmentSandboxForCodeSession(ctx, session.ExternalID); err == nil || !errors.Is(err, db.ErrNotFound) {
		return "", nil, false, nil
	}
	target := filestore.SessionFileTarget{
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: session.SessionExternalID,
		Path:              storePath,
	}
	switch request.Tool {
	case "write":
		return h.execDirectFilestoreWrite(ctx, target, input, readOnly)
	case "read":
		return h.execDirectFilestoreRead(ctx, target, input)
	case "edit":
		return h.execDirectFilestoreEdit(ctx, target, input, readOnly)
	default:
		return "", nil, false, nil
	}
}

func (h *Handler) execDirectFilestoreWrite(
	ctx context.Context,
	target filestore.SessionFileTarget,
	input directFilestoreToolInput,
	readOnly bool,
) (string, []byte, bool, error) {
	if readOnly {
		payload, err := marshalDirectToolResult(true, fmt.Sprintf("Cannot write to read-only path: %s", input.FilePath))
		return "failed", payload, true, err
	}
	if err := h.service.sessionFiles.WriteSessionFile(ctx, target, []byte(input.Content)); err != nil {
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrLimitExceeded) {
			return "", nil, false, nil
		}
		payload, mErr := marshalDirectToolResult(true, fmt.Sprintf("Write file %s failed: %v", input.FilePath, err))
		return "failed", payload, true, mErr
	}
	payload, err := marshalDirectToolResult(false, fmt.Sprintf("Write file %s successfully", input.FilePath))
	return "succeeded", payload, true, err
}

func (h *Handler) execDirectFilestoreRead(
	ctx context.Context,
	target filestore.SessionFileTarget,
	input directFilestoreToolInput,
) (string, []byte, bool, error) {
	data, err := h.service.sessionFiles.ReadSessionFile(ctx, target, directFilestoreMaxReadBytes)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			payload, mErr := marshalDirectToolResult(true, fmt.Sprintf("File not found: %s", input.FilePath))
			return "failed", payload, true, mErr
		}
		return "", nil, false, nil
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "", nil, false, nil
	}
	payload, err := marshalDirectToolResult(false, formatDirectReadLines(data, input.Offset, input.Limit))
	return "succeeded", payload, true, err
}

func (h *Handler) execDirectFilestoreEdit(
	ctx context.Context,
	target filestore.SessionFileTarget,
	input directFilestoreToolInput,
	readOnly bool,
) (string, []byte, bool, error) {
	if readOnly {
		payload, err := marshalDirectToolResult(true, fmt.Sprintf("Cannot edit read-only path: %s", input.FilePath))
		return "failed", payload, true, err
	}
	if input.OldString == "" || input.OldString == input.NewString {
		payload, err := marshalDirectToolResult(true, "old_string must be non-empty and different from new_string")
		return "failed", payload, true, err
	}
	data, err := h.service.sessionFiles.ReadSessionFile(ctx, target, directFilestoreMaxReadBytes)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			payload, mErr := marshalDirectToolResult(true, fmt.Sprintf("File not found: %s", input.FilePath))
			return "failed", payload, true, mErr
		}
		return "", nil, false, nil
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "", nil, false, nil
	}
	content := string(data)
	occurrences := strings.Count(content, input.OldString)
	if occurrences == 0 {
		payload, mErr := marshalDirectToolResult(true, fmt.Sprintf("old_string not found in %s", input.FilePath))
		return "failed", payload, true, mErr
	}
	if occurrences > 1 && !input.ReplaceAll {
		payload, mErr := marshalDirectToolResult(true, fmt.Sprintf("old_string matched %d times in %s; set replace_all=true or provide a more specific string", occurrences, input.FilePath))
		return "failed", payload, true, mErr
	}
	var updated string
	if input.ReplaceAll {
		updated = strings.ReplaceAll(content, input.OldString, input.NewString)
	} else {
		updated = strings.Replace(content, input.OldString, input.NewString, 1)
	}
	if err := h.service.sessionFiles.WriteSessionFile(ctx, target, []byte(updated)); err != nil {
		return "", nil, false, nil
	}
	payload, err := marshalDirectToolResult(false, fmt.Sprintf("Edit file %s successfully", input.FilePath))
	return "succeeded", payload, true, err
}
