package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	harnessMCPLargeOutputRunes = 100_000
	HarnessMCPDeniedToolText   = "Tool call is no longer allowed by the session policy."
)

type HarnessMCPExecutionTarget struct {
	ServerName     string
	ServerURL      string
	Headers        map[string]string
	RemoteToolName string
	Arguments      json.RawMessage
}

func (h *Handler) authenticateHarnessMCPWorkerProxy(r *http.Request, codeSessionID string) (SessionCredentialClaims, db.HarnessMCPProxyCredential, bool, error) {
	callID := strings.TrimSpace(r.Header.Get(sessioncontract.HeaderHarnessMCPCallID))
	if callID == "" {
		return SessionCredentialClaims{}, db.HarnessMCPProxyCredential{}, false, nil
	}
	if h.db == nil || h.brainClaims.authorizeWith(r, mcpWorkerUnauthenticated) != nil {
		return SessionCredentialClaims{}, db.HarnessMCPProxyCredential{}, true, errRuntimeCredentialInvalid
	}
	if _, err := uuid.Parse(callID); err != nil {
		return SessionCredentialClaims{}, db.HarnessMCPProxyCredential{}, true, errRuntimeCredentialInvalid
	}
	cred, found, err := h.db.LookupHarnessMCPCallProxyCredential(r.Context(), callID)
	if err != nil {
		return SessionCredentialClaims{}, db.HarnessMCPProxyCredential{}, true, err
	}
	if !found || (codeSessionID != "" && cred.CodeSessionExternalID != codeSessionID) {
		return SessionCredentialClaims{}, db.HarnessMCPProxyCredential{}, true, errRuntimeCredentialInvalid
	}
	return SessionCredentialClaims{
		SessionID: cred.CodeSessionExternalID, PublicSessionID: cred.SessionExternalID,
		OrganizationUUID: cred.OrganizationUUID, WorkspaceUUID: cred.WorkspaceUUID, WorkerEpoch: 1,
	}, cred, true, nil
}

func ResolveHarnessMCPExecutionTarget(snapshot json.RawMessage, toolName, decision string, arguments json.RawMessage) (HarnessMCPExecutionTarget, bool, error) {
	permission, identity := resolveToolPermissionFromAgentSnapshot(snapshot, toolName)
	if identity.Kind != "mcp" || !harnessPermissionAllowsExecution(permission, decision) {
		return HarnessMCPExecutionTarget{}, false, nil
	}
	specs, err := parseHarnessMCPServers(snapshot)
	if err != nil {
		return HarnessMCPExecutionTarget{}, false, err
	}
	for _, spec := range specs {
		if spec.Name == identity.ServerName && spec.allowsTool(identity.ToolName) {
			return HarnessMCPExecutionTarget{
				ServerName: spec.Name, ServerURL: spec.URL, Headers: spec.Headers,
				RemoteToolName: identity.ToolName, Arguments: arguments,
			}, true, nil
		}
	}
	return HarnessMCPExecutionTarget{}, false, nil
}

func (h *Handler) handleHarnessMCPToolEvent(ctx context.Context, sink harnessToolEventSettler, inspection db.HarnessToolEventInspection, event db.HarnessToolEvent) HarnessToolEventDecision {
	call, err := h.db.GetHarnessMCPToolCallByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.ToolUUID)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "load mcp tool call failed", "tool_uuid", event.ToolUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !db.HarnessMCPCallDone(call.State) {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventInFlightDelay}
	}
	code, found, err := h.db.GetScopedCodeSessionByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CodeSessionUUID)
	if err != nil {
		h.logger.WarnContext(ctx, "load code session for mcp tool event failed", "code_session_uuid", event.CodeSessionUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !found {
		return HarnessToolEventDecision{}
	}
	threadExternalID := "root"
	if event.ThreadUUID != event.SessionUUID {
		if thread, err := h.db.GetSessionThreadByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.SessionUUID, event.ThreadUUID); err == nil {
			threadExternalID = thread.ExternalID
		}
	}
	result := FormatHarnessMCPResult(call.State, nil, "")
	if call.ResultText != "" || len(call.ResultMedia) > 0 || call.State == db.HarnessMCPCallStateSucceeded || call.State == db.HarnessMCPCallStateFailed {
		result = sessioncontract.HarnessToolResult{Text: call.ResultText, Media: call.ResultMedia, Failed: call.ResultFailed}
	}
	payload, err := marshalHarnessToolResultPayload(code.ExternalID, threadExternalID, inspection.Tool, result)
	if err != nil {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, inspection.Turn, inspection.Tool.UUID, result, payload)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "settle waiting mcp tool failed", "session_uuid", event.SessionUUID, "tool_uuid", event.ToolUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if settlement.Status == db.HarnessToolEventSettled && (call.State == db.HarnessMCPCallStateAuthFailed || call.State == db.HarnessMCPCallStateConnectionFailed) {
		errThread := ""
		if threadExternalID != "root" {
			errThread = threadExternalID
		}
		h.publishHarnessMCPErrorEventAt(ctx, code, errThread, call.ServerName, call.State, "tool_call", time.Now().UTC().Truncate(time.Microsecond), nil)
	}
	h.notifyHarnessBatchReady(ctx, event.SessionUUID, event.ThreadUUID, settlement)
	decision, _ := h.resolveToolEventStatus(ctx, event, settlement.Status, settlement.Wake)
	return decision
}

func FormatHarnessMCPResult(state string, rawJSON json.RawMessage, errMsg string) sessioncontract.HarnessToolResult {
	switch state {
	case db.HarnessMCPCallStateExpired:
		return sessioncontract.HarnessToolResult{Text: "Tool call expired before completion. Remote tool outcome is unknown; verify external state before repeating operations with side effects.", Failed: true}
	case db.HarnessMCPCallStateCancelled:
		return sessioncontract.HarnessToolResult{Text: "Tool call interrupted.", Failed: true}
	case db.HarnessMCPCallStateLost:
		return sessioncontract.HarnessToolResult{Text: "Remote tool outcome is unknown. Verify external state before repeating operations with side effects.", Failed: true}
	case db.HarnessMCPCallStateAuthFailed:
		return sessioncontract.HarnessToolResult{Text: "MCP server authentication failed during tool execution.", Failed: true}
	case db.HarnessMCPCallStateConnectionFailed:
		if msg := strings.ReplaceAll(errMsg, "\x00", ""); msg != "" {
			return sessioncontract.HarnessToolResult{Text: "MCP tool call failed: " + msg, Failed: true}
		}
		return sessioncontract.HarnessToolResult{Text: "MCP server connection failed during tool execution.", Failed: true}
	}
	if len(rawJSON) == 0 {
		if state != db.HarnessMCPCallStateSucceeded {
			return sessioncontract.HarnessToolResult{Text: cmp.Or(strings.ReplaceAll(errMsg, "\x00", ""), "The MCP tool failed."), Failed: true}
		}
		return sessioncontract.HarnessToolResult{Text: "(no output)"}
	}
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
		IsError           bool                     `json:"isError"`
	}
	if err := json.Unmarshal(rawJSON, &output); err != nil {
		return sessioncontract.HarnessToolResult{Text: "The MCP tool result could not be read. Verify external state before repeating operations with side effects.", Failed: true}
	}
	var text strings.Builder
	var media []sessioncontract.HarnessToolMedia
	hasText := false
	for _, block := range output.Content {
		switch block.Type {
		case "audio", "resource", "resource_link":
			return sessioncontract.HarnessToolResult{Text: "MCP tool returned unsupported non-text content. The remote call completed and was not retried.", Failed: true}
		case messagemedia.BlockImage:
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return sessioncontract.HarnessToolResult{Text: "MCP tool returned an invalid or unsupported image. The remote call completed and was not retried.", Failed: true}
			}
			media = append(media, image)
		case "text":
			if block.Text == nil {
				continue
			}
			if hasText && text.Len() > 0 {
				text.WriteByte('\n')
			}
			hasText = true
			text.WriteString(*block.Text)
		}
	}
	value := text.String()
	if !hasText && len(media) == 0 && len(output.StructuredContent) > 0 && string(output.StructuredContent) != "null" {
		value = string(output.StructuredContent)
	}
	value = strings.ReplaceAll(value, "\x00", "")
	failed := state != db.HarnessMCPCallStateSucceeded || output.IsError
	if value == "" && !hasText && len(media) == 0 {
		if failed {
			value = cmp.Or(strings.ReplaceAll(errMsg, "\x00", ""), "The MCP tool failed.")
		} else {
			value = "(no output)"
		}
	}
	return sessioncontract.HarnessToolResult{Text: truncateHarnessMCPOutput(value), Media: media, Failed: failed}
}

func truncateHarnessMCPOutput(value string) string {
	const suffix = "\n[Tool result truncated]"
	if len(value) <= sessioncontract.HarnessToolResultMaxBytes && utf8.RuneCountInString(value) <= harnessMCPLargeOutputRunes {
		return value
	}
	limit := sessioncontract.HarnessToolResultMaxBytes - len(suffix)
	if len(value) > limit {
		end := limit
		for end > 0 && !utf8.RuneStart(value[end]) {
			end--
		}
		return value[:end] + suffix
	}
	return value
}

func (h *Handler) maintainHarnessMCPToolCalls(ctx context.Context) error {
	if h == nil || h.db == nil {
		return nil
	}
	var errs error
	expired, err := h.db.ExpireStaleHarnessMCPToolCalls(ctx, 64)
	if err != nil {
		errs = errors.Join(errs, err)
	} else {
		for _, call := range expired {
			if h.service != nil && h.service.harnessToolEventPublisher != nil {
				if pubErr := h.service.harnessToolEventPublisher(ctx, db.ResolveHarnessMCPToolEvent(call)); pubErr != nil {
					h.service.TriggerHarnessWake()
				}
			}
		}
	}
	if h.service == nil || h.service.harnessToolEventPublisher == nil {
		return errs
	}
	events, err := h.db.ListUnsettledHarnessMCPToolEvents(ctx, 64)
	if err != nil {
		return errors.Join(errs, err)
	}
	for _, event := range events {
		if err := h.service.harnessToolEventPublisher(ctx, event); err != nil {
			errs = errors.Join(errs, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errs
}

func marshalHarnessMCPToolResultPayload(codeSessionID, threadID string, tool db.HarnessTool, result sessioncontract.HarnessToolResult) (json.RawMessage, error) {
	return json.Marshal(struct {
		ID            string                `json:"id"`
		Type          string                `json:"type"`
		MCPToolUseID  string                `json:"mcp_tool_use_id"`
		Content       []ModelRequestContent `json:"content"`
		IsError       bool                  `json:"is_error"`
		ProcessedAt   time.Time             `json:"processed_at,omitzero"`
		OwnerThreadID string                `json:"_owner_session_thread_id,omitempty"`
	}{
		ID:            stablePublicEventID(codeSessionID, tool.UUID+":result"),
		Type:          "agent.mcp_tool_result",
		MCPToolUseID:  maevents.ToolUseEventID(codeSessionID, tool.CallID, threadID),
		OwnerThreadID: threadID,
		Content:       harnessToolResultContent(result),
		IsError:       result.Failed,
	})
}
