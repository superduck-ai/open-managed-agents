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
	published := make([]db.HarnessToolExecution, 0, len(items))
	for _, item := range items {
		if err := s.harnessToolExecutePublisher(ctx, item); err != nil {
			publishErr = errors.Join(publishErr, err)
		} else {
			published = append(published, item)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if len(published) > 0 {
		if err := s.db.MarkHarnessToolExecutionsPublishedBatch(ctx, published); err != nil {
			publishErr = errors.Join(publishErr, err)
		}
	}
	return publishErr
}

func (h *Handler) replayUnsettledHarnessToolEvents(ctx context.Context) error {
	if h == nil || h.db == nil || h.service == nil || h.service.harnessToolEventPublisher == nil {
		return nil
	}
	events, err := h.db.ListUnsettledHarnessSandboxToolEvents(ctx, 64)
	if err != nil {
		return err
	}
	var replayErr error
	for _, event := range events {
		if err := h.service.harnessToolEventPublisher(ctx, event); err != nil {
			replayErr = errors.Join(replayErr, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return replayErr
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
	inspection, err := h.db.InspectHarnessToolExecution(ctx, exec.Turn, exec.ToolUUID, exec.DispatchAttempt)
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
	code := inspection.CodeSession
	if code.UUID == "" {
		var found bool
		code, found, err = h.getScopedCodeSessionByUUID(ctx, item.Turn.OrganizationUUID, item.Turn.WorkspaceUUID, item.CodeSessionUUID)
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
	}
	name := managedAgentToolName(item.ToolName)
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
		return h.settleLocalHarnessToolExecution(ctx, code, item, sessioncontract.HarnessToolResult{
			Text:   "Tool call is no longer allowed by the session policy.",
			Failed: true,
		})
	}
	if result, handled := h.service.transcriptTool(ctx, item, name); handled {
		return h.settleLocalHarnessToolExecution(ctx, code, item, result)
	}
	return h.handleAsyncSandboxToolExecution(ctx, code, item)
}

func (h *Handler) dispatchSandboxToolCall(ctx context.Context, code db.CodeSession, item db.HarnessToolExecution) HarnessToolEventDecision {
	name := managedAgentToolName(item.ToolName)
	threadID := item.SandboxThreadID()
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
	dispatch, err := h.db.DispatchHarnessSandboxToolCall(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, db.SandboxToolCallSubmission{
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

func (h *Handler) settleLocalHarnessToolExecution(ctx context.Context, code db.CodeSession, item db.HarnessToolExecution, result sessioncontract.HarnessToolResult) HarnessToolEventDecision {
	sink, ok := h.service.sink.(harnessToolEventSettler)
	if !ok {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	tool := db.HarnessTool{UUID: item.ToolUUID, CallID: item.CallID, Name: item.ToolName}
	outcome := newHarnessToolOutcome(item.SandboxThreadID(), tool, result)
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, item.Turn, outcome)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "settle local harness tool execution failed",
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
