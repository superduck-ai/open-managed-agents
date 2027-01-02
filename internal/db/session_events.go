package db

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"math/big"
	"slices"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

type sessionEventBatchResult struct {
	Events               []SessionEvent
	SettledInputEventIDs []string
	SessionTerminated    bool
}

type sessionEventWriteResult struct {
	Event             SessionEvent
	Inserted          bool
	SessionTerminated bool
}

// The caller holds the Session lock. Lock the Worker second, decide acceptance,
// then persist each action's events and state in their public order.
func insertSessionEventsTx(ctx context.Context, executor yourbatis.Executor, session Session, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	primary, worker, err := lockSessionEventStateTx(ctx, executor, session)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	if err := rejectPausedSessionInput(ctx, executor, session, primary, events); err != nil {
		return sessionEventBatchResult{}, err
	}
	settledInterrupts, err := settledThreadInterruptsTx(ctx, executor, session, primary, worker, events)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	activeInputs := slices.DeleteFunc(slices.Clone(events), func(event SessionEvent) bool { return settledInterrupts[event.ExternalID] })
	acceptedID, err := validateSessionInputBatch(primary, worker, activeInputs)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	if err := rejectAcceptedToolControlsTx(ctx, executor, session, primary, worker, activeInputs); err != nil {
		return sessionEventBatchResult{}, err
	}
	result := sessionEventBatchResult{Events: make([]SessionEvent, 0, len(events)+2)}
	for _, event := range events {
		settled := settledInterrupts[event.ExternalID] || idleSessionInterrupt(primary, worker, event)
		var batch []SessionEvent
		if event.ExternalID == acceptedID {
			running := event
			running.EventType = "session.status_running"
			running.ExternalID = derivedStatusEventID(event.ExternalID, running.EventType)
			running.Payload = nil
			running.ProcessedAt = event.CreatedAt
			batch, err = sessionStatusEventsTx(ctx, executor, session, primary, &worker, running)
			batch = append(batch, event)
		} else {
			batch, err = sessionEventBatchTx(ctx, executor, session, primary, &worker, event)
		}
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		for _, next := range batch {
			write, err := insertSessionEventTx(ctx, executor, &session, primary, next, usdPerHour)
			if err != nil {
				return sessionEventBatchResult{}, err
			}
			if write.Inserted {
				result.Events = append(result.Events, write.Event)
				if settled {
					result.SettledInputEventIDs = append(result.SettledInputEventIDs, write.Event.ExternalID)
				}
				result.SessionTerminated = result.SessionTerminated || write.SessionTerminated
				trackPrimaryThreadStatus(&primary, next)
			}
		}
	}
	workerEvents := (SessionEventChanges{Events: result.Events, SettledInputEventIDs: result.SettledInputEventIDs}).WorkerInputEvents()
	if slices.ContainsFunc(workerEvents, func(event SessionEvent) bool { return maevents.IsPublicWorkerInputEvent(event.EventType) }) {
		newTurn := slices.ContainsFunc(result.Events, func(event SessionEvent) bool { return event.ExternalID == acceptedID })
		if err := NewCodeSessionMapper(executor).ResetIdleSinceForSession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, newTurn); err != nil {
			return sessionEventBatchResult{}, err
		}
		if err := requestAtomicWorkerClaimTx(ctx, executor, session, worker, workerEvents); err != nil {
			return sessionEventBatchResult{}, err
		}
	}
	result.SessionTerminated = result.SessionTerminated && session.Status == "terminated"
	return result, nil
}

func requestAtomicWorkerClaimTx(ctx context.Context, executor yourbatis.Executor, session Session, worker codeSessionInputStateRow, workerEvents []SessionEvent) error {
	if worker.ExternalID == "" || worker.Status != "active" || !slices.ContainsFunc(workerEvents, needsAtomicClaimRequest) {
		return nil
	}
	_, err := NewCodeSessionClaimMapper(executor).RequestIfClaimTransport(ctx, session.OrganizationUUID, session.WorkspaceUUID, worker.ExternalID)
	return err
}

func needsAtomicClaimRequest(event SessionEvent) bool {
	switch event.EventType {
	case "user.tool_confirmation", "user.custom_tool_result", "user.tool_result", "user.interrupt":
		return true
	default:
		return false
	}
}

// History includes events seeded with a new Session and idempotent Worker reports.
// Neither admits a new client turn.
func insertSessionHistoryTx(ctx context.Context, executor yourbatis.Executor, session Session, events []SessionEvent, allowModelSettlement bool, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	primary, worker, err := lockSessionEventStateTx(ctx, executor, session)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	result := sessionEventBatchResult{Events: make([]SessionEvent, 0, len(events)+2)}
	alreadyTerminated := session.Status == "terminated"
	hasModelRequestEnd := allowModelSettlement && slices.ContainsFunc(events, func(event SessionEvent) bool {
		return event.EventType == "span.model_request_end"
	})
	echoKeys := make(map[string]map[string]int)
	for _, event := range events {
		skipEcho, err := skipOppositeAssistantEchoTx(ctx, executor, session, event, echoKeys)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		if skipEcho {
			continue
		}
		existing, err := NewSessionEventMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, event.ExternalID)
		if err == nil {
			updated, applied, err := processExistingSessionInputTx(ctx, executor, session, existing, event)
			if err != nil {
				return sessionEventBatchResult{}, err
			}
			if applied {
				result.Events = append(result.Events, updated)
			}
			continue
		}
		if !errors.Is(mapNoRows(err), ErrNotFound) {
			return sessionEventBatchResult{}, err
		}
		action, err := evaluateTerminatedHistoryEventTx(ctx, executor, session, alreadyTerminated, allowModelSettlement, hasModelRequestEnd, event)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		if action == terminatedEventSkip {
			continue
		}
		if action == terminatedEventReject {
			return sessionEventBatchResult{}, ErrInvalidState
		}
		batch, err := sessionEventBatchTx(ctx, executor, session, primary, &worker, event)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		for _, next := range batch {
			write, err := insertSessionEventIfAbsentTx(ctx, executor, &session, primary, next, usdPerHour)
			if err != nil {
				return sessionEventBatchResult{}, err
			}
			if write.Inserted {
				result.Events = append(result.Events, write.Event)
				result.SessionTerminated = result.SessionTerminated || write.SessionTerminated
				trackPrimaryThreadStatus(&primary, next)
			}
		}
	}
	if slices.ContainsFunc(result.Events, func(event SessionEvent) bool { return maevents.IsPublicWorkerInputEvent(event.EventType) }) {
		if err := NewCodeSessionMapper(executor).ResetIdleSinceForSession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, false); err != nil {
			return sessionEventBatchResult{}, err
		}
	}
	result.SessionTerminated = result.SessionTerminated && session.Status == "terminated"
	return result, nil
}

func skipOppositeAssistantEchoTx(ctx context.Context, executor yourbatis.Executor, session Session, event SessionEvent, echoKeys map[string]map[string]int) (bool, error) {
	if (event.EventType != "agent.message" && event.EventType != "agent.thinking") || len(event.Payload) == 0 {
		return false, nil
	}
	var echo struct {
		RequestID string `json:"model_request_start_id"`
		Source    string `json:"_echo_source"`
		Key       string `json:"_echo_key"`
	}
	if err := jsonv2.Unmarshal(event.Payload, &echo); err != nil {
		return false, err
	}
	if echo.RequestID == "" || echo.Source == "" || echo.Key == "" {
		return false, nil
	}
	opposite := "worker"
	if echo.Source == "worker" {
		opposite = "proxy"
	}
	cacheKey := echo.RequestID + "\x00" + opposite
	keys, ok := echoKeys[cacheKey]
	if !ok {
		stored, err := NewSessionEventMapper(executor).FindAssistantEchoKeys(ctx, session.WorkspaceUUID, session.ExternalID, echo.RequestID, opposite)
		if err != nil {
			return false, err
		}
		keys = make(map[string]int, len(stored))
		for _, key := range stored {
			keys[key]++
		}
		echoKeys[cacheKey] = keys
	}
	if keys[echo.Key] > 0 {
		keys[echo.Key]--
		return true, nil
	}
	return false, nil
}

type terminatedEventAction int

const (
	terminatedEventAllow terminatedEventAction = iota
	terminatedEventSkip
	terminatedEventReject
)

func evaluateTerminatedHistoryEventTx(
	ctx context.Context,
	executor yourbatis.Executor,
	session Session,
	alreadyTerminated bool,
	allowModelSettlement bool,
	hasModelRequestEnd bool,
	event SessionEvent,
) (terminatedEventAction, error) {
	if !alreadyTerminated || event.EventType == "session.deleted" {
		return terminatedEventAllow, nil
	}
	category := maevents.CategoryFor(event.EventType)
	if category == maevents.CategorySessionStatus || category == maevents.CategoryThreadStatus {
		return terminatedEventAllow, nil
	}
	if allowModelSettlement && event.EventType == "span.model_request_end" {
		return evaluateTerminatedModelRequestEndTx(ctx, executor, session, event.Payload)
	}
	if allowModelSettlement && hasModelRequestEnd && isSuppressibleModelOutputEvent(event.EventType) {
		return terminatedEventSkip, nil
	}
	return terminatedEventReject, nil
}

func evaluateTerminatedModelRequestEndTx(
	ctx context.Context,
	executor yourbatis.Executor,
	session Session,
	rawPayload []byte,
) (terminatedEventAction, error) {
	var payload struct {
		StartID string `json:"model_request_start_id"`
	}
	if len(rawPayload) > 0 {
		if err := jsonv2.Unmarshal(rawPayload, &payload); err != nil {
			return terminatedEventReject, nil
		}
	}
	if payload.StartID == "" {
		return terminatedEventReject, nil
	}
	row, err := NewSessionEventMapper(executor).CanSettleModelRequestEnd(ctx, session.WorkspaceUUID, session.UUID, payload.StartID)
	if err != nil {
		return terminatedEventReject, err
	}
	if !row.HasStart {
		return terminatedEventReject, nil
	}
	if row.HasEnd {
		return terminatedEventSkip, nil
	}
	return terminatedEventAllow, nil
}

func isSuppressibleModelOutputEvent(eventType string) bool {
	switch eventType {
	case "agent.message", "agent.thinking", "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
		return true
	default:
		return false
	}
}

func lockSessionEventStateTx(ctx context.Context, executor yourbatis.Executor, session Session) (SessionThread, codeSessionInputStateRow, error) {
	primaryRow, err := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return SessionThread{}, codeSessionInputStateRow{}, mapNoRows(err)
	}
	worker, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID)
	return primaryRow.thread(), worker, err
}

func sessionEventBatchTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent) ([]SessionEvent, error) {
	if err := settleCompletedToolRequestTx(ctx, executor, session, primary, worker, event); err != nil {
		return nil, err
	}
	if event.EventType == "span.model_request_start" && session.Status != "terminated" && worker.WorkerStatus == "running" {
		return resumeBudgetedModelStepTx(ctx, executor, session, primary, worker, event)
	}
	if maevents.CategoryFor(event.EventType) == maevents.CategorySessionStatus || maevents.CategoryFor(event.EventType) == maevents.CategoryThreadStatus {
		return sessionStatusEventsTx(ctx, executor, session, primary, worker, event)
	}
	return []SessionEvent{event}, nil
}

func resumeBudgetedModelStepTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent) ([]SessionEvent, error) {
	if session.BudgetReachedAt != nil || (len(session.Budget) == 0 && session.BudgetRemovedAt == nil) {
		return []SessionEvent{event}, nil
	}
	threadID := primary.ExternalID
	if event.ThreadExternalID != nil {
		threadID = *event.ThreadExternalID
	}
	if threadID == primary.ExternalID && primary.Status != "idle" {
		return []SessionEvent{event}, nil
	}
	previous, found, err := NewSessionEventMapper(executor).FindLatestStatus(ctx, session.WorkspaceUUID, session.ExternalID, threadID)
	if err != nil {
		return nil, err
	}
	if !found || previous.EventType != "session.thread_status_idle" {
		return []SessionEvent{event}, nil
	}
	var status sessionStatusPayload
	if err := jsonv2.Unmarshal(previous.Payload, &status); err != nil {
		return nil, err
	}
	if status.StopReason == nil || status.StopReason.Type != "budget_reached" {
		return []SessionEvent{event}, nil
	}
	running := SessionEvent{
		ExternalID:     derivedStatusEventID(event.ExternalID, "session.thread_status_running"),
		EventType:      "session.thread_status_running",
		StatusThreadID: threadID,
		CreatedAt:      event.CreatedAt,
		ProcessedAt:    event.ProcessedAt,
	}
	batch, err := sessionStatusEventsTx(ctx, executor, session, primary, worker, running)
	if err != nil {
		return nil, err
	}
	return append(batch, event), nil
}

func idleSessionInterrupt(primary SessionThread, worker codeSessionInputStateRow, event SessionEvent) bool {
	if event.EventType != "user.interrupt" || primary.Status != "idle" || (worker.WorkerStatus != "" && worker.WorkerStatus != "idle") || event.ThreadExternalID != nil && *event.ThreadExternalID != primary.ExternalID {
		return false
	}
	pending, err := maevents.PendingToolEventIDs(worker.WorkerExternalMetadata, primary.ExternalID, primary.ExternalID)
	return err == nil && len(pending) == 0
}

func sessionInterruptAccepted(primary SessionThread, worker codeSessionInputStateRow, event SessionEvent) bool {
	return primary.Status == "running" || worker.WorkerStatus == "running" || worker.WorkerStatus == "requires_action" || idleSessionInterrupt(primary, worker, event)
}

func validateSessionInputBatch(primary SessionThread, worker codeSessionInputStateRow, events []SessionEvent) (string, error) {
	pending, err := pendingSessionInputTools(primary, worker, events)
	if err != nil {
		return "", err
	}
	acceptedID := ""
	for _, event := range events {
		switch event.EventType {
		case "user.message":
			if worker.WorkerStatus == "requires_action" || len(pending) > 0 {
				return "", ErrSessionInputPaused
			}
			if (primary.Status != "idle" && primary.Status != "running" && primary.Status != "rescheduling") ||
				(event.ThreadExternalID != nil && *event.ThreadExternalID != primary.ExternalID) {
				return "", ErrSessionInputConflict
			}
			if acceptedID == "" && primary.Status == "idle" {
				acceptedID = event.ExternalID
			}
		case "user.interrupt":
			if !sessionInterruptAccepted(primary, worker, event) {
				return "", ErrSessionInputConflict
			}
		case "user.tool_confirmation", "user.custom_tool_result":
			if err := validateToolControlInput(primary, worker, event); err != nil {
				return "", err
			}
		case "user.tool_result":
			accepted, err := sessionToolResultInputAccepted(primary, worker, event)
			if err != nil {
				return "", err
			}
			if !accepted {
				return "", ErrSessionInputConflict
			}
		}
		if maevents.IsPublicWorkerInputEvent(event.EventType) && event.EventType != "user.message" && acceptedID != "" {
			return "", ErrSessionInputConflict
		}
	}
	return acceptedID, nil
}

func insertSessionEventTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, event SessionEvent, usdPerHour *big.Rat) (sessionEventWriteResult, error) {
	event, write, err := prepareSessionEventTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil || !write {
		return sessionEventWriteResult{}, err
	}
	row, err := NewSessionEventMapper(executor).Insert(ctx, sessionEventWriteParameters(event))
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	terminated, err := applySessionEventWriteTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	return sessionEventWriteResult{Event: row.event(), Inserted: true, SessionTerminated: terminated}, nil
}

func insertSessionEventIfAbsentTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, event SessionEvent, usdPerHour *big.Rat) (sessionEventWriteResult, error) {
	event, write, err := prepareSessionEventTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil || !write {
		return sessionEventWriteResult{}, err
	}
	row, inserted, err := NewSessionEventMapper(executor).InsertIfAbsent(ctx, sessionEventWriteParameters(event))
	if err != nil || !inserted {
		return sessionEventWriteResult{}, err
	}
	terminated, err := applySessionEventWriteTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	return sessionEventWriteResult{Event: row.event(), Inserted: true, SessionTerminated: terminated}, nil
}

func prepareSessionEventTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, event SessionEvent, usdPerHour *big.Rat) (SessionEvent, bool, error) {
	if event.EventType == "span.model_request_start" && session.BudgetReachedAt != nil {
		return SessionEvent{}, false, ErrSessionBudgetReached
	}
	if session.BudgetReachedAt != nil {
		allowed, err := budgetAllowsStatus(primary, event)
		if err != nil || !allowed {
			return SessionEvent{}, false, err
		}
	}
	write, err := shouldWriteSessionStatus(ctx, executor, *session, primary, event)
	if err != nil || !write {
		return SessionEvent{}, false, err
	}
	event.OrganizationUUID, event.WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
	event.SessionUUID, event.SessionExternalID = session.UUID, session.ExternalID
	if event.ThreadExternalID == nil {
		event.ThreadExternalID = &primary.ExternalID
	}
	thread, err := NewSessionThreadMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, *event.ThreadExternalID)
	if err != nil {
		return SessionEvent{}, false, mapNoRows(err)
	}
	event.ThreadUUID = &thread.UUID
	if event.EventType == "session.usage" {
		if err := closeSessionRunningInterval(ctx, executor, session, event.ProcessedAt, usdPerHour); err != nil {
			return SessionEvent{}, false, err
		}
		row, found, readErr := NewSessionMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
		if readErr != nil {
			return SessionEvent{}, false, readErr
		}
		if !found {
			return SessionEvent{}, false, ErrNotFound
		}
		session.Usage = row.session().Usage
		usage, costErr := usageListCostWithRuntime(ctx, executor, session.WorkspaceUUID, session.ExternalID, session.Usage)
		if costErr != nil {
			return SessionEvent{}, false, costErr
		}
		replaced, costErr := NewSessionMapper(executor).ReplaceUsage(ctx, session.WorkspaceUUID, session.ExternalID, usage)
		if costErr != nil {
			return SessionEvent{}, false, costErr
		}
		session.Usage = replaced.Usage
		if event.Payload, err = sessionUsagePayload(event, session.Usage); err != nil {
			return SessionEvent{}, false, err
		}
	}
	event, err = stampWebSearchPrice(ctx, executor, event)
	if err != nil {
		return SessionEvent{}, false, err
	}
	return event, true, nil
}

func applySessionEventWriteTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, event SessionEvent, usdPerHour *big.Rat) (bool, error) {
	if err := insertSessionUsageRecord(ctx, executor, event); err != nil {
		return false, err
	}
	if err := attachEventPayloadBlob(ctx, executor, session.WorkspaceUUID, event.PayloadBlobUUID); err != nil {
		return false, err
	}
	return applySessionEventState(ctx, executor, session, primary.ExternalID, event, usdPerHour)
}

func validateToolControlInput(primary SessionThread, worker codeSessionInputStateRow, event SessionEvent) error {
	if event.ToolUseID == nil || worker.Status != "active" || primary.Status == "terminated" {
		return ErrSessionInputConflict
	}
	threadID := ""
	if event.ThreadExternalID != nil {
		threadID = *event.ThreadExternalID
	}
	match, found, err := maevents.MatchPendingToolEvent(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, threadID, *event.ToolUseID)
	if err != nil {
		return err
	}
	if !found {
		if event.EventType == "user.tool_confirmation" && event.ThreadExternalID == nil {
			return ErrSessionToolConfirmationInvalid
		}
		return ErrSessionToolUseNotPending
	}
	if match.EventType != "" {
		if event.EventType == "user.custom_tool_result" && match.EventType != "agent.custom_tool_use" {
			return ErrSessionInputConflict
		}
		if event.EventType == "user.tool_confirmation" && match.EventType == "agent.custom_tool_use" {
			return ErrSessionInputConflict
		}
	}
	return nil
}

func sessionToolResultInputAccepted(primary SessionThread, worker codeSessionInputStateRow, event SessionEvent) (bool, error) {
	threadID := ""
	if event.ThreadExternalID != nil {
		threadID = *event.ThreadExternalID
	}
	if event.ToolUseID != nil && worker.Status == "active" {
		match, found, err := maevents.MatchPendingToolEvent(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, "", *event.ToolUseID)
		if err != nil {
			return false, err
		}
		if found {
			if match.EventType != "" && match.EventType != "agent.tool_use" {
				return false, nil
			}
			if threadID != "" && match.OwnerThreadID != threadID {
				return false, nil
			}
			return primary.Status != "terminated", nil
		}
	}
	if primary.Status == "running" || worker.WorkerStatus == "requires_action" {
		return true, nil
	}
	return false, nil
}
