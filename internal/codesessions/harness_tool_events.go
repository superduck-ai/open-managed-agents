package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	harnessToolEventPublishTimeout = 5 * time.Second
	harnessToolEventInFlightDelay  = 500 * time.Millisecond
	harnessToolEventRetryDelay     = 2 * time.Second
)

type HarnessToolEventDecision struct {
	Retry bool
	Delay time.Duration
}

type HarnessToolEventConsumer func(context.Context, *slog.Logger, func(context.Context, db.HarnessToolEvent) HarnessToolEventDecision)

type harnessToolEventSettler interface {
	SettleWaitingHarnessTool(context.Context, db.CodeSession, db.HarnessTurnRef, string, sessioncontract.HarnessToolResult, json.RawMessage) (db.HarnessToolEventSettlement, error)
}

func (h *Handler) publishHarnessToolEvent(call db.SandboxToolCall) {
	if h.service == nil || h.service.harnessToolEventPublisher == nil {
		h.service.TriggerHarnessWake()
		return
	}
	if h.db == nil {
		h.service.TriggerHarnessWake()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), harnessToolEventPublishTimeout)
	defer cancel()
	event, ok, err := h.db.ResolveHarnessToolEvent(ctx, call)
	if err != nil {
		h.logger.WarnContext(ctx, "resolve harness tool event failed", "call_uuid", call.UUID, "error", err)
		h.service.TriggerHarnessWake()
		return
	}
	if !ok {
		return
	}
	if err := h.service.harnessToolEventPublisher(ctx, event); err != nil {
		h.logger.WarnContext(ctx, "publish harness tool event failed",
			"session_uuid", event.SessionUUID,
			"thread_uuid", event.ThreadUUID,
			"call_uuid", event.CallUUID,
			"tool_uuid", event.ToolUUID,
			"error", err,
		)
		h.service.TriggerHarnessWake()
	}
}

func (h *Handler) RunHarnessToolEventConsumer(ctx context.Context) {
	if h == nil || h.service == nil || h.service.harnessToolEventConsumer == nil {
		return
	}
	h.service.harnessToolEventConsumer(ctx, h.logger, h.handleHarnessToolEvent)
}

func (h *Handler) handleHarnessToolEvent(ctx context.Context, event db.HarnessToolEvent) HarnessToolEventDecision {
	if event.Kind != db.HarnessToolEventKindTerminal {
		return HarnessToolEventDecision{}
	}
	if h.service == nil || h.db == nil {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	sink, ok := h.service.sink.(harnessToolEventSettler)
	if !ok {
		h.logger.WarnContext(ctx, "harness tool event sink unavailable",
			"session_uuid", event.SessionUUID,
			"thread_uuid", event.ThreadUUID,
			"call_uuid", event.CallUUID,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	inspection, err := h.db.InspectHarnessToolEvent(ctx, event)
	if err != nil {
		h.logger.WarnContext(ctx, "inspect harness tool event failed",
			"session_uuid", event.SessionUUID,
			"thread_uuid", event.ThreadUUID,
			"call_uuid", event.CallUUID,
			"tool_uuid", event.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if decision, handled := h.resolveToolEventStatus(ctx, event, inspection.Status, inspection.Wake); handled {
		return decision
	}
	if event.Pool == sessioncontract.HarnessToolPoolMCP {
		return h.handleHarnessMCPToolEvent(ctx, sink, inspection, event)
	}
	call, err := h.db.GetSandboxToolCallByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CallUUID)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "load sandbox tool call failed", "call_uuid", event.CallUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !toolCallDone(call.State) {
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventInFlightDelay}
	}
	if err := h.restoreToolCallResult(ctx, &call); err != nil {
		h.logger.WarnContext(ctx, "restore sandbox tool call result failed", "call_uuid", event.CallUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	code, found, err := h.db.GetScopedCodeSessionByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CodeSessionUUID)
	if err != nil {
		h.logger.WarnContext(ctx, "load code session for harness tool event failed", "code_session_uuid", event.CodeSessionUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	if !found {
		return HarnessToolEventDecision{}
	}
	result := harnessSandboxResultWithSpill(ctx, call, h.toolSpillStore(code), code.SessionExternalID)
	payload, err := marshalHarnessToolResultPayload(code.ExternalID, call.ThreadID, inspection.Tool, result)
	if err != nil {
		h.logger.WarnContext(ctx, "marshal harness tool result payload failed", "call_uuid", event.CallUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, inspection.Turn, inspection.Tool.UUID, result, payload)
	if errors.Is(err, db.ErrNotFound) {
		return HarnessToolEventDecision{}
	}
	if err != nil {
		h.logger.WarnContext(ctx, "settle waiting harness tool failed",
			"session_uuid", event.SessionUUID,
			"thread_uuid", event.ThreadUUID,
			"call_uuid", event.CallUUID,
			"tool_uuid", event.ToolUUID,
			"error", err,
		)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	end := call.UpdatedAt
	if call.FinishedAt != nil && !call.FinishedAt.IsZero() {
		end = *call.FinishedAt
	}
	errCode := ""
	if call.ErrorCode != nil {
		errCode = *call.ErrorCode
	}
	h.emitSettledHarnessToolSpan(ctx, code, settlement, inspection.Tool, call.ThreadID, "", call.CreatedAt, end, result, errCode, true)
	h.notifyHarnessBatchReady(ctx, event.SessionUUID, event.ThreadUUID, settlement)
	decision, _ := h.resolveToolEventStatus(ctx, event, settlement.Status, settlement.Wake)
	return decision
}

func (h *Handler) notifyHarnessBatchReady(ctx context.Context, sessionUUID, threadUUID string, settlement db.HarnessToolEventSettlement) {
	if !settlement.BatchReady || settlement.MessageID == "" || h.service == nil || h.service.harnessBatchReadyPublisher == nil {
		return
	}
	if err := h.service.harnessBatchReadyPublisher(sessionUUID, threadUUID, settlement.MessageID); err != nil {
		h.logger.WarnContext(ctx, "publish harness tool batch ready failed",
			"session_uuid", sessionUUID,
			"thread_uuid", threadUUID,
			"message_id", settlement.MessageID,
			"error", err,
		)
	}
}

func (h *Handler) resolveToolEventStatus(ctx context.Context, event db.HarnessToolEvent, status db.HarnessToolEventStatus, wake *db.HarnessWake) (HarnessToolEventDecision, bool) {
	switch status {
	case db.HarnessToolEventReady:
		return HarnessToolEventDecision{}, false
	case db.HarnessToolEventIgnored:
		return HarnessToolEventDecision{}, true
	case db.HarnessToolEventInFlight:
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventInFlightDelay}, true
	case db.HarnessToolEventSettled, db.HarnessToolEventNeedsWake:
		if wake == nil {
			return HarnessToolEventDecision{}, true
		}
		if h.service.harnessInputs == nil {
			h.service.TriggerHarnessWake()
			return HarnessToolEventDecision{}, true
		}
		if err := h.service.publishHarnessWake(ctx, *wake, true); err != nil {
			h.logger.WarnContext(ctx, "publish harness resume wake from tool event failed",
				"session_uuid", event.SessionUUID,
				"thread_uuid", event.ThreadUUID,
				"call_uuid", event.CallUUID,
				"tool_uuid", event.ToolUUID,
				"error", err,
			)
			return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}, true
		}
		return HarnessToolEventDecision{}, true
	default:
		return HarnessToolEventDecision{}, true
	}
}
