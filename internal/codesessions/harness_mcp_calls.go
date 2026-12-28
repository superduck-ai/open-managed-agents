package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	HarnessMCPDeniedToolText     = "Tool call is no longer allowed by the session policy."
	defaultHarnessMCPCallTimeout = 185 * time.Second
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
	if !matchesMCPCompletion(event, inspection, call) {
		return HarnessToolEventDecision{}
	}
	if !db.HarnessMCPCallDone(call.State) {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventInFlightDelay}
	}
	code, found, err := h.getScopedCodeSessionByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CodeSessionUUID)
	if err != nil {
		h.logger.WarnContext(ctx, "load code session for mcp tool event failed", "code_session_uuid", event.CodeSessionUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !found {
		return HarnessToolEventDecision{}
	}
	threadExternalID := "root"
	if event.ThreadUUID != event.SessionUUID {
		thread, err := h.db.GetSessionThreadByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.SessionUUID, event.ThreadUUID)
		if err != nil || thread.ExternalID == "" {
			return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
		}
		threadExternalID = thread.ExternalID
	}
	mcpEnd := time.Time{}
	if call.FinishedAt != nil {
		mcpEnd = *call.FinishedAt
	}
	var mcpElapsed time.Duration
	mcpStart := inspection.Tool.CreatedAt
	if inspection.Tool.DispatchedAt != nil && !inspection.Tool.DispatchedAt.IsZero() {
		mcpStart = *inspection.Tool.DispatchedAt
	}
	effectiveEnd := mcpEnd
	if effectiveEnd.IsZero() {
		effectiveEnd = time.Now().UTC()
	}
	if !mcpStart.IsZero() && !effectiveEnd.Before(mcpStart) {
		mcpElapsed = effectiveEnd.Sub(mcpStart)
	}
	result := FormatHarnessMCPResultWithTiming(context.Background(), call.State, nil, "", "", "", nil, "", mcpElapsed, defaultHarnessMCPCallTimeout)
	if call.ResultText != "" || len(call.ResultMedia) > 0 || call.State == db.HarnessMCPCallStateSucceeded || call.State == db.HarnessMCPCallStateFailed {
		result = sessioncontract.HarnessToolResult{Text: call.ResultText, Media: call.ResultMedia, Failed: call.ResultFailed}
	}
	outcome := newHarnessToolOutcome(threadExternalID, inspection.Tool, result)
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, inspection.Turn, outcome)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "settle waiting mcp tool failed", "session_uuid", event.SessionUUID, "tool_uuid", event.ToolUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	mcpErrType := ""
	switch call.State {
	case db.HarnessMCPCallStateAuthFailed:
		mcpErrType = "mcp_authentication_failed_error"
	case db.HarnessMCPCallStateConnectionFailed:
		mcpErrType = "mcp_connection_failed_error"
	}
	h.emitSettledHarnessToolSpan(ctx, code, settlement, inspection.Tool, threadExternalID, call.ServerName, time.Time{}, mcpEnd, result, mcpErrType, true)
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
	return FormatHarnessMCPResultWithSpill(context.Background(), state, rawJSON, errMsg, "", "", nil, "")
}

func FormatHarnessMCPResultWithSpill(ctx context.Context, state string, rawJSON json.RawMessage, errMsg, toolName, callID string, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	return FormatHarnessMCPResultWithTiming(ctx, state, rawJSON, errMsg, toolName, callID, spillStore, sessionExternalID, 0, 0)
}

func FormatHarnessMCPResultWithTiming(ctx context.Context, state string, rawJSON json.RawMessage, errMsg, toolName, callID string, spillStore toolpolicy.SpillStore, sessionExternalID string, elapsed, limit time.Duration) sessioncontract.HarnessToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	result, shouldTruncate := normalizeMCPToolResult(state, rawJSON, errMsg, elapsed, limit)
	if shouldTruncate {
		result.Text = applyHarnessToolOutputLimit(ctx, toolName, callID, result.Text, spillStore, sessionExternalID)
	}
	if state == db.HarnessMCPCallStateSucceeded || state == db.HarnessMCPCallStateFailed {
		result.Text = appendSlowToolWallTime(result.Text, elapsed)
	}
	return result
}

func formatMCPExpiredMessage(elapsed, limit time.Duration) string {
	switch {
	case elapsed > 0 && limit > 0:
		return fmt.Sprintf("Tool call expired before completion after %s (limit %ds). Remote tool outcome is unknown; verify external state before repeating operations with side effects.", formatElapsedDuration(elapsed), int64(limit/time.Second))
	case elapsed > 0:
		return fmt.Sprintf("Tool call expired before completion after %s. Remote tool outcome is unknown; verify external state before repeating operations with side effects.", formatElapsedDuration(elapsed))
	default:
		return "Tool call expired before completion. Remote tool outcome is unknown; verify external state before repeating operations with side effects."
	}
}

func normalizeMCPToolResult(state string, rawJSON json.RawMessage, errMsg string, elapsed, limit time.Duration) (sessioncontract.HarnessToolResult, bool) {
	switch state {
	case db.HarnessMCPCallStateExpired:
		return sessioncontract.HarnessToolResult{Text: formatMCPExpiredMessage(elapsed, limit), Failed: true}, false
	case db.HarnessMCPCallStateCancelled:
		return sessioncontract.HarnessToolResult{Text: "Tool call interrupted.", Failed: true}, false
	case db.HarnessMCPCallStateLost:
		return sessioncontract.HarnessToolResult{Text: "Remote tool outcome is unknown. Verify external state before repeating operations with side effects.", Failed: true}, false
	case db.HarnessMCPCallStateAuthFailed:
		return sessioncontract.HarnessToolResult{Text: "MCP server authentication failed during tool execution.", Failed: true}, false
	case db.HarnessMCPCallStateConnectionFailed:
		if msg := strings.ReplaceAll(errMsg, "\x00", ""); msg != "" {
			return sessioncontract.HarnessToolResult{Text: "MCP tool call failed: " + msg, Failed: true}, false
		}
		return sessioncontract.HarnessToolResult{Text: "MCP server connection failed during tool execution.", Failed: true}, false
	}
	if len(rawJSON) == 0 {
		if state != db.HarnessMCPCallStateSucceeded {
			return sessioncontract.HarnessToolResult{Text: cmp.Or(strings.ReplaceAll(errMsg, "\x00", ""), "The MCP tool failed."), Failed: true}, false
		}
		return sessioncontract.HarnessToolResult{Text: "(no output)"}, false
	}
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
		IsError           bool                     `json:"isError"`
	}
	if err := json.Unmarshal(rawJSON, &output); err != nil {
		return sessioncontract.HarnessToolResult{Text: "The MCP tool result could not be read. Verify external state before repeating operations with side effects.", Failed: true}, false
	}
	var text strings.Builder
	var media []sessioncontract.HarnessToolMedia
	hasText := false
	for _, block := range output.Content {
		switch block.Type {
		case "audio", "resource", "resource_link":
			return sessioncontract.HarnessToolResult{Text: "MCP tool returned unsupported non-text content. The remote call completed and was not retried.", Failed: true}, false
		case messagemedia.BlockImage:
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return sessioncontract.HarnessToolResult{Text: "MCP tool returned an invalid or unsupported image. The remote call completed and was not retried.", Failed: true}, false
			}
			media = append(media, sessioncontract.HarnessToolMedia{
				MediaType: image.MediaType,
				Data:      image.Data,
				SizeBytes: image.SizeBytes,
				Width:     image.Width,
				Height:    image.Height,
			})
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
	return sessioncontract.HarnessToolResult{Text: value, Media: media, Failed: failed}, true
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
				event := db.ResolveHarnessMCPToolEvent(call)
				if pubErr := h.service.harnessToolEventPublisher(ctx, event); pubErr != nil {
					h.service.TriggerHarnessSessionWake(db.HarnessTurnRef{
						OrganizationUUID: event.OrganizationUUID,
						WorkspaceUUID:    event.WorkspaceUUID,
						SessionUUID:      event.SessionUUID,
					})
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
