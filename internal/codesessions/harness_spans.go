package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
)

type harnessToolSpanInput struct {
	Code             db.CodeSession
	Tool             db.HarnessTool
	TurnNumber       int
	StepNumber       int
	TraceAnchor      db.HarnessTraceAnchor
	AgentExternalID  string
	AgentVersion     int
	ThreadExternalID string
	AgentSnapshot    json.RawMessage
	MCPServerName    string
	RemoteToolName   string
	Start            time.Time
	End              time.Time
	Result           sessioncontract.HarnessToolResult
	ErrorType        string
	ExportCustomer   bool
}

func (s *Service) primaryThreadExternalID(ctx context.Context, workspaceUUID, sessionUUID, sessionExternalID string) string {
	if s == nil || s.db == nil || sessionUUID == "" || workspaceUUID == "" || sessionExternalID == "" {
		return ""
	}
	if cached, ok := s.primaryThreadIDs.Load(sessionUUID); ok {
		if id, valid := cached.(string); valid && id != "" {
			return id
		}
	}
	primary, found, err := s.db.GetPrimarySessionThreadExternalID(ctx, workspaceUUID, sessionExternalID)
	if err != nil || !found || primary == "" {
		return ""
	}
	s.primaryThreadIDs.Store(sessionUUID, primary)
	return primary
}

func (s *Service) emitHarnessInterruptedTurnSpans(ctx context.Context, turns []db.HarnessInterruptedTurnSpan) {
	if s == nil || s.agentSpans == nil || len(turns) == 0 {
		return
	}
	for _, turn := range turns {
		if turn.TraceAnchor.TraceID == "" || turn.TraceAnchor.TurnSpanID == "" {
			continue
		}
		end := turn.EndedAt.UTC()
		if end.IsZero() {
			end = time.Now().UTC()
		}
		start := spanTimeFromMillis(turn.TraceAnchor.TurnStartedAt, turn.TraceAnchor.SegmentStartedAt, end)
		customerStart := spanTimeFromMillis(turn.TraceAnchor.SegmentStartedAt, 0, start)
		primary := s.primaryThreadExternalID(ctx, turn.WorkspaceUUID, turn.SessionExternalID, turn.SessionExternalID)
		threadID := primary
		segmentID := turn.CodeSessionExternalID
		var subagentIDs []string
		if turn.IsChild && turn.ThreadExternalID != "" {
			threadID = turn.ThreadExternalID
			segmentID = turn.ThreadExternalID
			subagentIDs = []string{turn.ThreadExternalID}
		}
		s.agentSpans.Emit(agentspans.Record{
			Scope: agentspans.Scope{
				OrganizationUUID:  turn.OrganizationUUID,
				WorkspaceUUID:     turn.WorkspaceUUID,
				SessionID:         turn.SessionExternalID,
				CodeSessionID:     turn.CodeSessionExternalID,
				PrimaryThreadID:   primary,
				ThreadID:          threadID,
				SegmentID:         segmentID,
				SubagentThreadIDs: subagentIDs,
				AgentID:           turn.AgentExternalID,
				AgentVersion:      turn.AgentVersion,
				IsChild:           turn.IsChild,
				AgentName:         turn.AgentName,
			},
			Span: agentspans.Span{
				Kind:            agentspans.KindTurn,
				TraceID:         turn.TraceAnchor.TraceID,
				SpanID:          turn.TraceAnchor.TurnSpanID,
				ParentSpanID:    turn.TraceAnchor.ParentSpanID,
				TraceState:      turn.TraceAnchor.TraceState,
				Sampled:         turn.TraceAnchor.Sampled,
				Name:            "oma.session.turn",
				Start:           start,
				CustomerStart:   customerStart,
				End:             end,
				Status:          agentspans.StatusUnset,
				Turn:            turn.TurnNumber,
				TurnSegmentKind: "final",
				StopReason:      "interrupted",
				ExportCustomer:  true,
			},
		})
	}
}

func (h *Handler) emitHarnessToolSpan(ctx context.Context, input harnessToolSpanInput) {
	sink := h.agentSpanSink()
	if sink == nil || input.TraceAnchor.TraceID == "" || input.TraceAnchor.TurnSpanID == "" {
		return
	}
	end := input.End.UTC()
	if end.IsZero() {
		end = time.Now().UTC()
	}
	start := input.Start.UTC()
	if start.IsZero() && input.Tool.DispatchedAt != nil {
		start = input.Tool.DispatchedAt.UTC()
	}
	if start.IsZero() {
		start = input.Tool.CreatedAt.UTC()
	}
	if start.IsZero() || start.After(end) {
		start = end
	}
	if end.Before(start) {
		end = start
	}
	toolName, rawName, mcpServer, spanName := resolveToolSpanNames(input.Tool.Name, input.MCPServerName, input.RemoteToolName)
	status := agentspans.StatusOK
	errorType := ""
	if input.Result.Failed {
		status = agentspans.StatusError
		errorType = cmp.Or(input.ErrorType, "tool_error")
	}
	permission := ""
	switch input.Tool.Decision {
	case "allow", "deny":
		permission = input.Tool.Decision
	}
	var primary string
	if h.service != nil {
		primary = h.service.primaryThreadExternalID(ctx, input.Code.WorkspaceUUID, input.Code.SessionUUID, input.Code.SessionExternalID)
	}
	scope := agentspans.Scope{
		OrganizationUUID: input.Code.OrganizationUUID,
		WorkspaceUUID:    input.Code.WorkspaceUUID,
		SessionID:        input.Code.SessionExternalID,
		CodeSessionID:    input.Code.ExternalID,
		PrimaryThreadID:  primary,
		ThreadID:         primary,
		SegmentID:        input.Code.ExternalID,
		AgentID:          input.AgentExternalID,
		AgentVersion:     input.AgentVersion,
	}
	if input.ThreadExternalID != "" && input.ThreadExternalID != "root" {
		scope.IsChild = true
		scope.ThreadID = input.ThreadExternalID
		scope.SegmentID = input.ThreadExternalID
		scope.SubagentThreadIDs = []string{input.ThreadExternalID}
		scope.AgentName, scope.InlineAgent = parseToolChildIdentity(input.AgentSnapshot)
	}
	sink.Emit(agentspans.Record{
		Scope: scope,
		Span: agentspans.Span{
			Kind:                agentspans.KindToolUse,
			TraceID:             input.TraceAnchor.TraceID,
			SpanID:              tracecontext.SpanIDFromUUID(input.Tool.UUID),
			ParentSpanID:        input.TraceAnchor.TurnSpanID,
			TraceState:          input.TraceAnchor.TraceState,
			Sampled:             input.TraceAnchor.Sampled,
			Name:                spanName,
			Start:               start,
			End:                 end,
			Status:              status,
			ErrorType:           errorType,
			Turn:                input.TurnNumber,
			Step:                input.StepNumber,
			ToolCallID:          input.Tool.CallID,
			ToolName:            toolName,
			ToolRawName:         rawName,
			MCPServerName:       mcpServer,
			EvaluatedPermission: permission,
			ToolArguments:       string(input.Tool.Arguments),
			ToolResultText:      input.Result.Text,
			ExportCustomer:      input.ExportCustomer,
		},
	})
}

func resolveToolSpanNames(rawName, serverHint, remoteHint string) (toolName, raw, mcpServer, spanName string) {
	raw = rawName
	if serverHint != "" || sessioncontract.IsMCPToolName(rawName) {
		mcpServer = serverHint
		remote := remoteHint
		if sessioncontract.IsMCPToolName(rawName) {
			parts := strings.SplitN(strings.TrimPrefix(rawName, "mcp__"), "__", 2)
			if len(parts) == 2 {
				if mcpServer == "" {
					mcpServer = parts[0]
				}
				if remote == "" {
					remote = parts[1]
				}
			}
		}
		toolName = cmp.Or(remote, rawName)
		spanName = "oma.mcp_tool_use " + toolName
		return toolName, raw, mcpServer, spanName
	}
	toolName = rawName
	spanName = "oma.tool_use " + toolName
	return toolName, raw, "", spanName
}

func parseToolChildIdentity(snapshot json.RawMessage) (string, bool) {
	if len(snapshot) == 0 {
		return "", false
	}
	var parsed struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(snapshot, &parsed) != nil {
		return "", false
	}
	return parsed.Name, parsed.Type == "inline"
}

func (h *Handler) emitSettledHarnessToolSpan(
	ctx context.Context,
	code db.CodeSession,
	settlement db.HarnessToolEventSettlement,
	fallbackTool db.HarnessTool,
	threadExternalID string,
	mcpServerName string,
	start time.Time,
	end time.Time,
	result sessioncontract.HarnessToolResult,
	errorType string,
	exportCustomer bool,
) {
	if settlement.Status != db.HarnessToolEventSettled {
		return
	}
	tool := settlement.Tool
	if tool.UUID == "" {
		tool = fallbackTool
	}
	h.emitHarnessToolSpan(ctx, harnessToolSpanInput{
		Code:             code,
		Tool:             tool,
		TurnNumber:       settlement.TurnNumber,
		StepNumber:       settlement.StepNumber,
		TraceAnchor:      settlement.TraceAnchor,
		AgentExternalID:  settlement.AgentExternalID,
		AgentVersion:     settlement.AgentVersion,
		ThreadExternalID: threadExternalID,
		MCPServerName:    mcpServerName,
		Start:            start,
		End:              end,
		Result:           result,
		ErrorType:        errorType,
		ExportCustomer:   exportCustomer,
	})
}

func (h *Handler) emitCompletedHarnessToolSpan(
	ctx context.Context,
	code db.CodeSession,
	scope db.SandboxToolCallScope,
	lease db.HarnessTurnLease,
	tool db.HarnessTool,
	result sessioncontract.HarnessToolResult,
) {
	if h.agentSpanSink() == nil {
		return
	}
	trace, found, err := h.db.FindHarnessTurnTrace(ctx, lease.Ref)
	if err != nil || !found {
		return
	}
	session, _, _ := h.db.GetSessionByUUID(ctx, code.WorkspaceUUID, code.SessionUUID)
	var snapshot json.RawMessage
	if scope.ThreadID != "" && scope.ThreadID != "root" {
		if child, childErr := h.db.HarnessSubagent(ctx, lease); childErr == nil && child != nil {
			snapshot = child.AgentSnapshot
		}
	}
	exportCustomer := !isHarnessDelegationTool(tool.Name) &&
		tool.Decision != "deny" &&
		tool.Name != sessioncontract.HarnessAskUserQuestion
	h.emitHarnessToolSpan(ctx, harnessToolSpanInput{
		Code:             code,
		Tool:             tool,
		TurnNumber:       trace.TurnNumber,
		StepNumber:       trace.StepNumber,
		TraceAnchor:      trace.TraceAnchor,
		AgentExternalID:  session.AgentExternalID,
		AgentVersion:     session.AgentVersion,
		ThreadExternalID: scope.ThreadID,
		AgentSnapshot:    snapshot,
		End:              time.Now().UTC(),
		Result:           result,
		ExportCustomer:   exportCustomer,
	})
}

func spanTimeFromMillis(primary, secondary int64, fallback time.Time) time.Time {
	if primary > 0 {
		return time.UnixMilli(primary).UTC()
	}
	if secondary > 0 {
		return time.UnixMilli(secondary).UTC()
	}
	return fallback
}
