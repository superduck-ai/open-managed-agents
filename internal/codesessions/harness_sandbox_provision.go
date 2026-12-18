package codesessions

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	defaultAsyncSandboxProvisionTimeout = 4 * time.Minute
	sandboxProvisionRetryBaseDelay      = 2 * time.Second
	sandboxProvisionMinRemainingBudget  = 30 * time.Second
	sandboxProvisionMaintenanceLimit    = 64
)

type HarnessSandboxProvisionConsumer func(context.Context, *slog.Logger, func(context.Context, db.HarnessSandboxProvision, func()))

func (h *Handler) RunHarnessSandboxProvisionConsumer(ctx context.Context) {
	if h == nil || h.service == nil || h.service.harnessProvisionConsumer == nil || h.service.harnessProvisionHandler == nil {
		return
	}
	h.service.harnessProvisionConsumer(ctx, h.logger, h.service.harnessProvisionHandler)
}

func (h *Handler) OnSandboxProvisionReady(_ context.Context, _ string, _ int64) {
	if h == nil || h.service == nil {
		return
	}
	h.service.TriggerHarnessToolExecuteDispatch()
}

func (h *Handler) OnSandboxProvisionFailed(ctx context.Context, sessionUUID, _ string, generation int64, _ string) {
	if h == nil || h.db == nil || h.service == nil {
		return
	}
	items, err := h.db.ListFailedWaitingSandboxToolsForGeneration(ctx, sessionUUID, generation, sandboxProvisionMaintenanceLimit)
	if err != nil {
		h.logger.WarnContext(ctx, "list failed waiting sandbox tools failed",
			"session_uuid", sessionUUID, "generation", generation, "error", err)
		return
	}
	for _, item := range items {
		if settleErr := h.settleFailedWaitingSandboxTool(ctx, item); settleErr != nil {
			h.logger.WarnContext(ctx, "settle failed waiting sandbox tool failed",
				"session_uuid", item.SessionUUID, "tool_uuid", item.ToolUUID, "generation", item.Generation, "error", settleErr)
		}
	}
}

func (h *Handler) handleAsyncSandboxToolExecution(ctx context.Context, code db.CodeSession, item db.HarnessToolExecution) HarnessToolEventDecision {
	sandbox, err := h.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err == nil && sandbox.ProviderSandboxID != nil {
		renewErr := h.renewSandboxTimeout(ctx, sandbox)
		if renewErr == nil {
			return h.dispatchSandboxToolCall(ctx, code, item)
		}
		if !errors.Is(renewErr, sandboxruntime.ErrSandboxNotFound) {
			h.logger.WarnContext(ctx, "renew sandbox timeout for harness tool execute failed",
				"session_uuid", item.Turn.SessionUUID, "tool_uuid", item.ToolUUID, "error", renewErr)
			return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
		}
		h.sandboxRenewals.forget(*sandbox.ProviderSandboxID)
		now := time.Now().UTC()
		message := "provider sandbox not found"
		if updateErr := h.db.UpdateEnvironmentSandboxState(ctx, sandbox.WorkspaceUUID, sandbox.ExternalID, "failed", sandbox.ProviderSandboxID, &message, &now); updateErr != nil {
			h.logger.WarnContext(ctx, "mark missing sandbox failed before provision park",
				"session_uuid", item.Turn.SessionUUID, "tool_uuid", item.ToolUUID, "error", updateErr)
			return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
		}
	} else if err != nil && !errors.Is(err, db.ErrNotFound) {
		h.logger.WarnContext(ctx, "lookup resumable sandbox for harness tool execute failed",
			"session_uuid", item.Turn.SessionUUID, "tool_uuid", item.ToolUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}

	budget := h.service.sandboxProvisionTimeout
	if budget <= 0 {
		budget = defaultAsyncSandboxProvisionTimeout
	}
	park, err := h.db.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, code.UUID, budget, 3)
	if err != nil {
		h.logger.WarnContext(ctx, "park harness tool waiting sandbox failed",
			"session_uuid", item.Turn.SessionUUID, "tool_uuid", item.ToolUUID, "error", err)
		return HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
	}
	switch park.Outcome {
	case db.HarnessSandboxParkSandboxReady:
		return h.dispatchSandboxToolCall(ctx, code, item)
	case db.HarnessSandboxParkParked:
		if park.ShouldPublish {
			if pubErr := h.publishSandboxProvision(ctx, park.Provision); pubErr != nil {
				h.logger.WarnContext(ctx, "publish harness sandbox provision deferred to outbox",
					"session_uuid", park.Provision.SessionUUID,
					"code_session_uuid", park.Provision.CodeSessionUUID,
					"generation", park.Provision.Generation,
					"attempt", park.Provision.Attempt,
					"error", pubErr,
				)
			}
		}
		return HarnessToolEventDecision{}
	default:
		return HarnessToolEventDecision{}
	}
}

func (h *Handler) publishSandboxProvision(ctx context.Context, provision db.HarnessSandboxProvision) error {
	if h == nil || h.service == nil || h.service.harnessProvisionPublisher == nil {
		return nil
	}
	if err := h.service.harnessProvisionPublisher(ctx, provision); err != nil {
		return err
	}
	if h.db == nil {
		return nil
	}
	return h.db.MarkHarnessSandboxProvisionPublished(ctx, provision.CodeSessionUUID, provision.Generation, provision.Attempt)
}

func (h *Handler) maintainHarnessSandboxProvisions(ctx context.Context) error {
	if h == nil || h.db == nil || h.service == nil {
		return nil
	}
	return errors.Join(
		h.publishDispatchableSandboxProvisions(ctx),
		h.recoverExpiredSandboxProvisions(ctx),
		h.reconcileWaitingSandboxTools(ctx),
	)
}

func (h *Handler) publishDispatchableSandboxProvisions(ctx context.Context) error {
	if h.service.harnessProvisionPublisher == nil {
		return nil
	}
	items, err := h.db.ListDispatchableHarnessSandboxProvisions(ctx, sandboxProvisionMaintenanceLimit)
	if err != nil {
		return err
	}
	var publishErr error
	for _, item := range items {
		if err := h.publishSandboxProvision(ctx, item); err != nil {
			publishErr = errors.Join(publishErr, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return publishErr
}

func (h *Handler) recoverExpiredSandboxProvisions(ctx context.Context) error {
	recoveries, err := h.db.RecoverExpiredHarnessSandboxProvisions(
		ctx, sandboxProvisionMaintenanceLimit, sandboxProvisionRetryBaseDelay, sandboxProvisionMinRemainingBudget,
	)
	if err != nil {
		return err
	}
	var recoverErr error
	for _, rec := range recoveries {
		if rec.StaleProviderID != "" && h.service.harnessProvisionRetirer != nil {
			if retireErr := h.service.harnessProvisionRetirer(
				ctx, rec.Provision.WorkspaceUUID, "", rec.StaleProviderID, "provision worker lease expired",
			); retireErr != nil {
				recoverErr = errors.Join(recoverErr, retireErr)
			}
		}
		if rec.Outcome == db.HarnessSandboxProvisionOutcomeRetryScheduled {
			if pubErr := h.publishSandboxProvision(ctx, rec.Provision); pubErr != nil {
				recoverErr = errors.Join(recoverErr, pubErr)
			}
		} else if rec.Outcome == db.HarnessSandboxProvisionOutcomeFailed {
			h.OnSandboxProvisionFailed(ctx, rec.Provision.SessionUUID, rec.Provision.CodeSessionUUID, rec.Provision.Generation, rec.Provision.LastError)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return recoverErr
}

func (h *Handler) reconcileWaitingSandboxTools(ctx context.Context) error {
	released, releaseErr := h.db.ReleaseReadyWaitingSandboxTools(ctx, sandboxProvisionMaintenanceLimit)
	if released > 0 {
		h.service.TriggerHarnessToolExecuteDispatch()
	}
	items, listErr := h.db.ListFailedWaitingSandboxTools(ctx, sandboxProvisionMaintenanceLimit)
	if listErr != nil {
		return errors.Join(releaseErr, listErr)
	}
	var settleErr error
	for _, item := range items {
		if err := h.settleFailedWaitingSandboxTool(ctx, item); err != nil {
			settleErr = errors.Join(settleErr, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(releaseErr, settleErr)
}

func formatFailedSandboxProvisionToolText(reason string) string {
	if reason == "" {
		return "Sandbox provisioning failed."
	}
	return "Sandbox provisioning failed: " + reason
}

func (h *Handler) settleFailedWaitingSandboxTool(ctx context.Context, item db.HarnessFailedWaitingSandboxTool) error {
	sink, ok := h.service.sink.(harnessToolEventSettler)
	if !ok {
		return nil
	}
	code, found, err := h.db.GetScopedCodeSessionByUUID(ctx, item.OrganizationUUID, item.WorkspaceUUID, item.CodeSessionUUID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	result := sessioncontract.HarnessToolResult{
		Text:   formatFailedSandboxProvisionToolText(item.LastError),
		Failed: true,
	}
	tool := db.HarnessTool{UUID: item.ToolUUID, CallID: item.CallID, Name: item.ToolName}
	payload, err := marshalHarnessToolResultPayload(code.ExternalID, item.ThreadExternalID, tool, result)
	if err != nil {
		return err
	}
	settlement, err := sink.SettleWaitingHarnessTool(ctx, code, item.Turn, item.ToolUUID, result, payload)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	h.notifyHarnessBatchReady(ctx, item.SessionUUID, item.ThreadUUID, settlement)
	event := db.HarnessToolEvent{
		SessionUUID: item.SessionUUID,
		ThreadUUID:  item.ThreadUUID,
		ToolUUID:    item.ToolUUID,
	}
	_, _ = h.resolveToolEventStatus(ctx, event, settlement.Status, settlement.Wake)
	return nil
}
