package codesessions

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (s *Service) modelToolUsePayloads(ctx context.Context, request *ModelRequest, tools []ModelRequestToolUse, at time.Time, completion *harness.Transition) ([]json.RawMessage, error) {
	if !slices.ContainsFunc(tools, func(tool ModelRequestToolUse) bool {
		return tool.Name != sessioncontract.HarnessSkillTool
	}) {
		return nil, nil
	}
	external, err := s.selfHostedCodeSession(ctx, request.CodeSessionID)
	if err != nil {
		return nil, err
	}
	var payloads []json.RawMessage
	var approvalIDs []harness.ToolCallID
	for _, tool := range tools {
		if tool.Name == sessioncontract.HarnessSkillTool {
			continue
		}
		if request.toolThreadID != "" && isDelegationTool(tool.Name) {
			continue
		}
		permission, identity, err := s.resolveToolPermission(ctx, request.CodeSessionID, tool.Name, request.toolThreadID)
		if err != nil {
			return nil, err
		}
		if completion != nil && harnessToolAsks(request, tool, permission) {
			approvalIDs = append(approvalIDs, harness.ToolCallID(tool.ID))
		}
		event, err := modelToolUsePayload(request, tool, identity, permission, external, at)
		if err != nil {
			return nil, err
		}
		if len(event) > 0 {
			payloads = append(payloads, event)
		}
	}
	if completion != nil && len(approvalIDs) > 0 {
		switch pending := completion.Pending.(type) {
		case harness.ToolWork:
			completion.Pending = harness.ApprovalWork{Calls: pending.Calls, ApprovalIDs: approvalIDs}
		case harness.UserChoiceWork:
			pending.ApprovalIDs = approvalIDs
			completion.Pending = pending
		}
	}
	return payloads, nil
}

func harnessToolAsks(request *ModelRequest, tool ModelRequestToolUse, permission resolvedToolPermission) bool {
	if request.harnessLease == nil {
		return false
	}
	var pool harness.ToolPool
	switch {
	case isSandboxToolName(managedAgentToolName(tool.Name)):
		pool = harness.ToolPoolSandbox
	case isWebToolName(managedAgentToolName(tool.Name)):
		pool = harness.ToolPoolHost
	case sessioncontract.IsMCPToolName(tool.Name):
		pool = harness.ToolPoolMCP
	default:
		return false
	}
	return evaluateHarnessToolBeforeDispatch(context.Background(), tool.Name, pool, permission).Kind == harness.PreToolAsk
}

func modelToolUsePayload(request *ModelRequest, tool ModelRequestToolUse, identity toolIdentity, permission resolvedToolPermission, external bool, at time.Time) (json.RawMessage, error) {
	question := identity.Kind == "agent_toolset" && identity.ToolName == "ask_user_question"
	if question && (request.harnessLease == nil || permission == resolvedToolPermissionDeny || tool.InputRejected) {
		return nil, nil
	}
	if tool.InputRejected {
		eventType, _ := toolPermissionPublicIdentity(tool.Name, identity)
		if identity.Kind != "agent_toolset" || eventType != "agent.tool_use" {
			return nil, nil
		}
		permission = resolvedToolPermissionDeny
	} else if !question && !harnessToolAsks(request, tool, permission) && (permission != resolvedToolPermissionAllow || (external && identity.Kind == "agent_toolset")) {
		return nil, nil
	}
	var input map[string]any
	if err := json.Unmarshal(tool.Input, &input); err != nil {
		return nil, err
	}
	call := toolPermissionRequest{ToolName: tool.Name, ToolUseID: tool.ID, Input: input, SessionThreadID: request.toolThreadID}
	_, event, err := toolCallPublicPayload(request.CodeSessionID, call, identity, permission, at)
	return event, err
}

func (s *Service) modelToolTurnPending(ctx context.Context, record db.CodeSession) (bool, error) {
	events, _, err := s.eventPayloads.ListSessionEventsPage(ctx, db.ListSessionEventsPageParams{
		WorkspaceUUID: record.WorkspaceUUID, SessionExternalID: record.SessionExternalID,
		PrimaryOnly: true, Order: "desc", Limit: 1,
		Types: []string{"span.model_request_end", "user.interrupt", "session.error"},
	})
	if err != nil || len(events) == 0 || events[0].EventType != "span.model_request_end" {
		return false, err
	}
	var end modelRequestEvent
	if err := json.Unmarshal(events[0].Payload, &end); err != nil {
		return false, err
	}
	return end.Error == nil && len(end.ToolUseIDs) > 0, nil
}
