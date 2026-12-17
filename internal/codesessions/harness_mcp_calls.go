package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	HarnessMCPDeniedToolText = "Tool call is no longer allowed by the session policy."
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
	mcpEnd := time.Time{}
	if call.FinishedAt != nil {
		mcpEnd = *call.FinishedAt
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
	return runMCPResultPipeline(state, rawJSON, errMsg)
}

func FormatHarnessMCPResultWithSpill(ctx context.Context, state string, rawJSON json.RawMessage, errMsg, toolName, callID string, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	return runMCPResultPipelineWithSpill(ctx, state, rawJSON, errMsg, toolName, callID, spillStore, sessionExternalID)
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
