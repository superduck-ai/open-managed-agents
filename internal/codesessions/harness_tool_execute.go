package codesessions

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type HarnessToolExecuteConsumer func(context.Context, *slog.Logger, func(context.Context, db.HarnessToolExecution) HarnessToolEventDecision)

func (h *Handler) publishDispatchableHarnessToolExecutions(ctx context.Context) error {
	if h == nil || h.service == nil {
		return nil
	}
	return h.service.publishDispatchableHarnessToolExecutions(ctx)
}

func (s *Service) publishDispatchableHarnessToolExecutions(ctx context.Context) error {
	if s == nil || s.db == nil || s.harnessToolExecutePublisher == nil {
		return nil
	}
	items, err := s.db.ListDispatchableHarnessToolExecutions(ctx, 64)
	if err != nil {
		return err
	}
	var publishErr error
	for _, item := range items {
		if err := s.harnessToolExecutePublisher(ctx, item); err != nil {
			publishErr = errors.Join(publishErr, err)
		} else if err := s.db.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID); err != nil {
			publishErr = errors.Join(publishErr, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return publishErr
}

func (h *Handler) replayUnsettledHarnessToolEvents(ctx context.Context) error {
	if h == nil || h.db == nil || h.service == nil {
		return nil
	}
	var replayErr error
	if h.service.harnessToolEventPublisher != nil {
		events, err := h.db.ListUnsettledHarnessSandboxToolEvents(ctx, 64)
		if err != nil {
			replayErr = errors.Join(replayErr, err)
		} else {
			for _, event := range events {
				if err := h.service.harnessToolEventPublisher(ctx, event); err != nil {
					replayErr = errors.Join(replayErr, err)
				}
				if ctx.Err() != nil {
					break
				}
			}
		}
	}
	return errors.Join(replayErr, h.maintainHarnessMCPToolCalls(ctx))
}

func (h *Handler) RunHarnessToolExecuteConsumer(ctx context.Context) {
	if h == nil || h.service == nil || h.service.harnessToolExecuteConsumer == nil {
		return
	}
	h.service.harnessToolExecuteConsumer(ctx, h.logger, h.handleSandboxToolExecution)
}

func (h *Handler) handleSandboxToolExecution(ctx context.Context, exec db.HarnessToolExecution) HarnessToolEventDecision {
	if h == nil || h.service == nil || h.db == nil {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if exec.Pool != sessioncontract.HarnessToolPoolSandbox {
		return HarnessToolEventDecision{}
	}
	inspection, err := h.db.InspectHarnessToolExecution(ctx, exec.Turn, exec.ToolUUID)
	if err != nil {
		h.logger.WarnContext(ctx, "inspect harness tool execution failed",
			"session_uuid", exec.Turn.SessionUUID,
			"thread_uuid", exec.Turn.ThreadUUID,
			"turn_id", exec.Turn.UUID,
			"tool_uuid", exec.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if inspection.Status != db.HarnessToolExecutionReady {
		return HarnessToolEventDecision{}
	}
	item := inspection.Execution
	code, found, err := h.db.GetScopedCodeSessionByUUID(ctx, item.Turn.OrganizationUUID, item.Turn.WorkspaceUUID, item.CodeSessionUUID)
	if err != nil {
		h.logger.WarnContext(ctx, "load code session for harness tool execute failed",
			"code_session_uuid", item.CodeSessionUUID,
			"tool_uuid", item.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !found {
		return HarnessToolEventDecision{}
	}
	name := managedAgentToolName(item.ToolName)
	threadID := item.SandboxThreadID()
	policyThread := item.ThreadExternalID
	allowed, err := h.service.harnessSandboxToolAllowed(ctx, code, policyThread, name, item.Decision)
	if err != nil {
		h.logger.WarnContext(ctx, "check harness tool execution policy failed",
			"session_uuid", item.Turn.SessionUUID,
			"tool_uuid", item.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !allowed {
		return h.settleDeniedHarnessToolExecution(ctx, code, item)
	}
	if err := h.ensureSessionSandbox(ctx, code, true); err != nil {
		h.logger.WarnContext(ctx, "ensure sandbox for harness tool execute failed",
			"session_uuid", item.Turn.SessionUUID,
			"tool_uuid", item.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	scope := db.SandboxToolCallScope{
		OrganizationUUID: item.Turn.OrganizationUUID,
		WorkspaceUUID:    item.Turn.WorkspaceUUID,
		CodeSessionID:    code.ExternalID,
		ThreadID:         threadID,
		CallID:           item.ToolUUID,
	}
	request := toolCallSubmission{
		CallID:    item.ToolUUID,
		Tool:      name,
		Input:     item.Arguments,
		TimeoutMS: harnessToolTimeout(name, item.Arguments),
	}
	timeout := min(max(request.TimeoutMS, 180000), 630000)
	dispatch, err := h.db.DispatchHarnessSandboxToolCall(ctx, item.Turn, item.ToolUUID, db.SandboxToolCallSubmission{
		Scope:        scope,
		Tool:         request.Tool,
		Input:        request.Input,
		QueueTimeout: toolCallQueueTimeout,
		Timeout:      time.Duration(timeout) * time.Millisecond,
		Validate: func(validateCtx context.Context) (db.SandboxToolCallValidation, error) {
			failure, finalizer, state, valErr := h.prepareToolCallMemory(validateCtx, code, request)
			return db.SandboxToolCallValidation{
				Failure: failure, Finalizer: finalizer, FinalizerState: state, FinalizeAfter: 30 * time.Second,
			}, valErr
		},
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrToolCallConflict) {
			return HarnessToolEventDecision{}
		}
		h.logger.WarnContext(ctx, "dispatch sandbox tool call from execute queue failed",
			"session_uuid", item.Turn.SessionUUID,
			"tool_uuid", item.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if dispatch.Status != db.HarnessToolExecutionReady {
		return HarnessToolEventDecision{}
	}
	h.notifyToolCall(dispatch.Call)
	return HarnessToolEventDecision{}
}

func (h *Handler) settleDeniedHarnessToolExecution(ctx context.Context, code db.CodeSession, item db.HarnessToolExecution) HarnessToolEventDecision {
	sink, ok := h.service.sink.(harnessToolEventSettler)
	if !ok {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	result := sessioncontract.HarnessToolResult{
		Text:   "Tool call is no longer allowed by the session policy.",
		Failed: true,
	}
	tool := db.HarnessTool{UUID: item.ToolUUID, CallID: item.CallID, Name: item.ToolName}
	payload, err := marshalHarnessToolResultPayload(code.ExternalID, item.SandboxThreadID(), tool, result)
	if err != nil {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, item.Turn, item.ToolUUID, result, payload)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "settle denied harness tool execution failed",
			"session_uuid", item.Turn.SessionUUID,
			"tool_uuid", item.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	h.notifyHarnessBatchReady(ctx, item.Turn.SessionUUID, item.Turn.EffectiveThreadUUID(), settlement)
	event := db.HarnessToolEvent{
		SessionUUID: item.Turn.SessionUUID,
		ThreadUUID:  item.Turn.EffectiveThreadUUID(),
		ToolUUID:    item.ToolUUID,
	}
	decision, _ := h.resolveToolEventStatus(ctx, event, settlement.Status, settlement.Wake)
	return decision
}
