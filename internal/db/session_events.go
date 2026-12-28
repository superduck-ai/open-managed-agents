package db

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type sessionEventBatchResult struct {
	Events                   []SessionEvent
	SettledInputEventIDs     []string
	HarnessControlSignals    []HarnessControlSignal
	DispatchableHarnessTurns []HarnessTurn
	SessionTerminated        bool
	WorkerActive             bool
	CheckHarnessDispatch     bool
	SkipTitleEnqueue         bool
}

type sessionEventWriteResult struct {
	Event             SessionEvent
	Inserted          bool
	SessionTerminated bool
}

// The caller holds the Session lock. Lock the Worker second, decide acceptance,
// then persist each action's events and state in their public order.
func insertSessionEventsTx(ctx context.Context, executor yourbatis.Executor, session Session, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	primary, worker, err := lockSessionEventStateTx(ctx, executor, session, true)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	settledInterrupts, acceptedID, err := prepareSessionEventWriteTx(ctx, executor, session, &primary, &worker, events)
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	result := sessionEventBatchResult{Events: make([]SessionEvent, 0, len(events)+2)}
	var lastProcessedAt time.Time
	for _, event := range events {
		if err := applySessionClientEventTx(ctx, executor, &session, &primary, &worker, event, settledInterrupts, acceptedID, len(events) == 1, &result, &lastProcessedAt, usdPerHour); err != nil {
			return sessionEventBatchResult{}, err
		}
	}
	workerEvents := (SessionEventChanges{Events: result.Events, SettledInputEventIDs: result.SettledInputEventIDs}).WorkerInputEvents()
	if slices.ContainsFunc(workerEvents, func(event SessionEvent) bool { return maevents.IsPublicWorkerInputEvent(event.EventType) }) {
		newTurn := slices.ContainsFunc(result.Events, func(event SessionEvent) bool { return event.ExternalID == acceptedID })
		if err := NewCodeSessionMapper(executor).ResetIdleSinceForSession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, newTurn); err != nil {
			return sessionEventBatchResult{}, err
		}
	}
	result.SessionTerminated = result.SessionTerminated && session.Status == "terminated"
	result.WorkerActive = worker.Status == "active" && !result.SessionTerminated
	return result, nil
}

func prepareSessionEventWriteTx(ctx context.Context, executor yourbatis.Executor, session Session, primary *SessionThread, worker *codeSessionInputStateRow, events []SessionEvent) (map[string]bool, string, error) {
	if err := rejectPausedSessionInput(ctx, executor, session, *primary, events); err != nil {
		return nil, "", err
	}
	settledInterrupts, err := settledThreadInterruptsTx(ctx, executor, session, *primary, *worker, events)
	if err != nil {
		return nil, "", err
	}
	activeInputs := slices.DeleteFunc(slices.Clone(events), func(event SessionEvent) bool {
		return settledInterrupts[event.ExternalID] || harnessInterruptEvent(session, event)
	})
	validationPrimary, validationWorker := *primary, *worker
	if primaryHarnessInterruptBeforeInputs(session, *primary, events) {
		validationPrimary.Status = "idle"
		validationWorker.WorkerStatus = "idle"
		validationWorker.WorkerExternalMetadata = nil
	}
	acceptedID, err := validateSessionInputBatch(validationPrimary, validationWorker, activeInputs)
	if err != nil {
		return nil, "", err
	}
	if err := rejectAcceptedToolControlsTx(ctx, executor, session, *primary, *worker, activeInputs); err != nil {
		return nil, "", err
	}
	return settledInterrupts, acceptedID, nil
}

func applySessionClientEventTx(
	ctx context.Context,
	executor yourbatis.Executor,
	session *Session,
	primary *SessionThread,
	worker *codeSessionInputStateRow,
	event SessionEvent,
	settledInterrupts map[string]bool,
	acceptedID string,
	single bool,
	result *sessionEventBatchResult,
	lastProcessedAt *time.Time,
	usdPerHour *big.Rat,
) error {
	if harnessInterruptEvent(*session, event) {
		return applyHarnessInterruptEventTx(ctx, executor, session, primary, worker, event, result, lastProcessedAt, usdPerHour)
	}
	settled := settledInterrupts[event.ExternalID] || idleSessionInterrupt(*primary, *worker, event)
	startsTurn := sessionClientEventStartsTurn(*session, event, acceptedID, primary.Status)
	batch, err := sessionClientEventBatchTx(ctx, executor, *session, *primary, worker, event, startsTurn, *lastProcessedAt)
	if err != nil {
		return err
	}
	if single && startsTurn && !settled {
		written, ok, err := tryInsertRunningStartBatchTx(ctx, executor, session, primary, batch)
		if err != nil {
			return err
		}
		if ok {
			for _, item := range written {
				if err := recordHarnessTurnResultTx(ctx, executor, *session, item, false, result, lastProcessedAt); err != nil {
					return err
				}
			}
			return nil
		}
	}
	for _, next := range batch {
		write, err := insertSessionEventTx(ctx, executor, session, *primary, next, usdPerHour)
		if err != nil {
			return err
		}
		if !write.Inserted {
			continue
		}
		if err := recordHarnessTurnResultTx(ctx, executor, *session, write.Event, settled, result, lastProcessedAt); err != nil {
			return err
		}
		result.SessionTerminated = result.SessionTerminated || write.SessionTerminated
		trackPrimaryThreadStatus(primary, next)
	}
	return nil
}

func sessionClientEventStartsTurn(session Session, event SessionEvent, acceptedID, primaryStatus string) bool {
	if event.ExternalID == acceptedID {
		return true
	}
	return session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && event.EventType == "user.message" && primaryStatus == "idle"
}

func recordHarnessTurnResultTx(ctx context.Context, executor yourbatis.Executor, session Session, event SessionEvent, settled bool, result *sessionEventBatchResult, lastProcessedAt *time.Time) error {
	if event.ProcessedAt.After(*lastProcessedAt) {
		*lastProcessedAt = event.ProcessedAt
	}
	turn, dispatchable, hasPriorTurn, err := enqueueHarnessTurnResultTx(ctx, NewHarnessTurnMapper(executor), session, event)
	if err != nil {
		return err
	}
	if dispatchable {
		result.DispatchableHarnessTurns = append(result.DispatchableHarnessTurns, turn)
	}
	if hasPriorTurn {
		result.SkipTitleEnqueue = true
	}
	result.Events = append(result.Events, event)
	if settled {
		result.SettledInputEventIDs = append(result.SettledInputEventIDs, event.ExternalID)
	}
	return nil
}

func applyHarnessInterruptEventTx(
	ctx context.Context,
	executor yourbatis.Executor,
	session *Session,
	primary *SessionThread,
	worker *codeSessionInputStateRow,
	event SessionEvent,
	result *sessionEventBatchResult,
	lastProcessedAt *time.Time, usdPerHour *big.Rat,
) error {
	stored, signal, err := insertHarnessInterruptTx(ctx, executor, session, *primary, worker, event, usdPerHour)
	if err != nil {
		return err
	}
	result.Events = append(result.Events, stored...)
	if signal != nil {
		result.HarnessControlSignals = append(result.HarnessControlSignals, *signal)
	}
	for _, next := range stored {
		if next.ProcessedAt.After(*lastProcessedAt) {
			*lastProcessedAt = next.ProcessedAt
		}
		trackPrimaryThreadStatus(primary, next)
		if status, ok := maevents.SessionStatus(next.EventType); ok {
			session.Status = status
		}
	}
	result.SettledInputEventIDs = append(result.SettledInputEventIDs, event.ExternalID)
	result.CheckHarnessDispatch = true
	return nil
}

func sessionClientEventBatchTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent, startTurn bool, minProcessedAt time.Time) ([]SessionEvent, error) {
	if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && (event.EventType == "user.custom_tool_result" || event.EventType == "user.tool_confirmation") {
		return acceptHarnessChoiceTx(ctx, executor, session, primary, worker, event)
	}
	if !startTurn {
		return new(eventThreadChecks).sessionEventBatchTx(ctx, executor, session, primary, worker, event)
	}
	runningAt := event.CreatedAt
	if runningAt.Before(minProcessedAt) {
		runningAt = minProcessedAt
	}
	running := event
	running.EventType = "session.status_running"
	running.ExternalID = derivedStatusEventID(event.ExternalID, running.EventType)
	running.Payload = nil
	running.CreatedAt = runningAt
	running.ProcessedAt = runningAt
	batch, err := new(eventThreadChecks).sessionStatusEventsTx(ctx, executor, session, primary, worker, running)
	return append(batch, event), err
}

// History includes events seeded with a new Session and idempotent Worker reports.
// Neither admits a new client turn.
func sessionHistoryNeedsWorkerLock(runtime string, events []SessionEvent) bool {
	if runtime != sessioncontract.CloudHarnessRuntime {
		return true
	}
	for _, event := range events {
		if strings.HasPrefix(event.EventType, "session.") ||
			strings.HasPrefix(event.EventType, "user.") {
			return true
		}
	}
	return false
}

func insertSessionHistoryTx(ctx context.Context, executor yourbatis.Executor, session *Session, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	if len(events) == 0 {
		return sessionEventBatchResult{}, nil
	}
	primary, worker, err := lockSessionEventStateTx(ctx, executor, *session, sessionHistoryNeedsWorkerLock(session.ExecutionRuntime, events))
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	return insertSessionHistoryWithStateTx(ctx, executor, session, &primary, &worker, nil, events, usdPerHour)
}

func insertSessionHistoryWithStateTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, worker *codeSessionInputStateRow, child *SessionThread, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	if len(events) == 0 {
		return sessionEventBatchResult{}, nil
	}
	if batched, ok, err := tryInsertSimpleEventBatchTx(ctx, executor, session, *primary, events, usdPerHour); err != nil {
		return sessionEventBatchResult{}, err
	} else if ok {
		return batched, nil
	}
	result := sessionEventBatchResult{Events: make([]SessionEvent, 0, len(events)+2)}
	// The Session lock makes proxy finals and Worker echoes compare against one
	// committed source at a time, even when they arrive on different API instances.
	echoKeys := make(map[string]map[string]int)
	for index, event := range events {
		dupEcho, err := isDuplicateAssistantEchoTx(ctx, executor, *session, event, echoKeys)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		if dupEcho {
			continue
		}
		if eventNeedsExistingCheck(event.EventType) {
			existing, err := NewSessionEventMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, event.ExternalID)
			if err == nil {
				updated, applied, err := processExistingSessionInputTx(ctx, executor, *session, existing, event)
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
		}
		checks := historyThreadChecks(index, session.ExecutionRuntime, primary.Status)
		if index == 0 {
			checks.child = child
		}
		batch, err := checks.sessionEventBatchTx(ctx, executor, *session, *primary, worker, event)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		if settled, ok, err := tryInsertIdleSettlementBatchTx(ctx, executor, session, primary, &checks, batch, usdPerHour); err != nil {
			return sessionEventBatchResult{}, err
		} else if ok {
			result.Events = append(result.Events, settled...)
			continue
		}
		for _, next := range batch {
			write, err := checks.insertSessionEventIfAbsentTx(ctx, executor, session, primary, next, usdPerHour)
			if err != nil {
				return sessionEventBatchResult{}, err
			}
			if write.Inserted {
				result.Events = append(result.Events, write.Event)
				result.SessionTerminated = result.SessionTerminated || write.SessionTerminated
				trackPrimaryThreadStatus(primary, next)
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

func isDuplicateAssistantEchoTx(ctx context.Context, executor yourbatis.Executor, session Session, event SessionEvent, echoKeys map[string]map[string]int) (bool, error) {
	if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime || (event.EventType != "agent.message" && event.EventType != "agent.thinking") || len(event.Payload) == 0 {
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

func eventNeedsExistingCheck(eventType string) bool {
	return eventType == "user.message" || eventType == "user.custom_tool_result" || eventType == "agent.tool_result" || eventType == "user.tool_confirmation"
}

func (r sessionEventThreadRow) thread(session Session) SessionThread {
	return SessionThread{UUID: r.UUID, ExternalID: r.ExternalID, Status: r.Status, AgentSnapshot: r.AgentSnapshot,
		OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, SessionExternalID: session.ExternalID,
		Activity: r.activityState()}
}

func primaryForTokenEvent(ctx context.Context, executor yourbatis.Executor, session Session) (SessionThread, error) {
	row, found, err := NewSessionThreadMapper(executor).FindPrimaryIdentity(ctx, session.WorkspaceUUID, session.ExternalID)
	if err == nil && !found {
		return SessionThread{}, ErrNotFound
	}
	return SessionThread{UUID: row.UUID, ExternalID: row.ExternalID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID}, err
}

func lockSessionEventStateTx(ctx context.Context, executor yourbatis.Executor, session Session, lockWorker bool) (SessionThread, codeSessionInputStateRow, error) {
	if lockWorker {
		state, err := NewSessionThreadMapper(executor).LockEventPrimaryAndInputState(ctx, session.WorkspaceUUID, session.UUID)
		if err != nil {
			return SessionThread{}, codeSessionInputStateRow{}, mapNoRows(err)
		}
		return state.primary(session), state.worker(), nil
	}
	primaryRow, err := NewSessionThreadMapper(executor).FindEventPrimary(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return SessionThread{}, codeSessionInputStateRow{}, mapNoRows(err)
	}
	return primaryRow.thread(session), codeSessionInputStateRow{}, nil
}

type modelStartPayload struct {
	Model string `json:"model"`
}

type orphanedModelEndPayload struct {
	ID            string               `json:"id"`
	Type          string               `json:"type"`
	OwnerThreadID string               `json:"_owner_session_thread_id,omitempty"`
	Model         string               `json:"model"`
	StartID       string               `json:"model_request_start_id"`
	RequestID     string               `json:"request_id"`
	CreatedAt     time.Time            `json:"created_at"`
	ProcessedAt   time.Time            `json:"processed_at"`
	IsError       bool                 `json:"is_error"`
	Error         *recoveredTokenError `json:"error"`
}

func closeOrphanedModelStartsTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, event SessionEvent) ([]SessionEvent, error) {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime || session.Status == "terminated" || session.BudgetReachedAt != nil {
		return nil, nil
	}
	threadID := primary.ExternalID
	if event.ThreadExternalID != nil && *event.ThreadExternalID != "" {
		threadID = *event.ThreadExternalID
	}
	mapper := NewSessionEventMapper(executor)
	open, err := mapper.FindOpenModelRequestStarts(ctx, session.WorkspaceUUID, session.UUID, threadID)
	if err != nil || len(open) == 0 {
		return nil, err
	}
	if _, err := recoverHarnessUsageTx(ctx, executor, session, tokenRecoveryBatch); err != nil {
		return nil, err
	}
	open, err = mapper.FindOpenModelRequestStarts(ctx, session.WorkspaceUUID, session.UUID, threadID)
	if err != nil || len(open) == 0 {
		return nil, err
	}
	baseAt := event.ProcessedAt.UTC()
	if baseAt.IsZero() {
		baseAt = event.CreatedAt.UTC()
	}
	if baseAt.IsZero() {
		baseAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	closed := make([]SessionEvent, 0, len(open))
	for _, row := range open {
		if row.ExternalID == event.ExternalID {
			continue
		}
		var start modelStartPayload
		if len(row.Payload) > 0 {
			_ = jsonv2.Unmarshal(row.Payload, &start)
		}
		at := baseAt
		if row.ProcessedAt != nil && row.ProcessedAt.After(at) {
			at = row.ProcessedAt.UTC()
		}
		if row.CreatedAt.After(at) {
			at = row.CreatedAt.UTC()
		}
		endID := row.ExternalID + "_end"
		raw, err := jsonv2.Marshal(orphanedModelEndPayload{
			ID:            endID,
			Type:          "span.model_request_end",
			OwnerThreadID: threadID,
			Model:         start.Model,
			StartID:       row.ExternalID,
			RequestID:     row.ExternalID,
			CreatedAt:     at,
			ProcessedAt:   at,
			IsError:       true,
			Error:         &recoveredTokenError{Type: "incomplete_response"},
		})
		if err != nil {
			return nil, err
		}
		closed = append(closed, SessionEvent{
			UUID:             uuid.NewString(),
			ExternalID:       endID,
			EventType:        "span.model_request_end",
			ThreadExternalID: &threadID,
			Payload:          raw,
			CreatedAt:        at,
			ProcessedAt:      at,
		})
	}
	return closed, nil
}

func (checks *eventThreadChecks) sessionEventBatchTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent) ([]SessionEvent, error) {
	if err := settleCompletedToolRequestTx(ctx, executor, session, primary, worker, event); err != nil {
		return nil, err
	}
	if event.EventType == "span.model_request_start" && session.Status != "terminated" && (worker.WorkerStatus == "running" || session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime) {
		closed, err := closeOrphanedModelStartsTx(ctx, executor, session, primary, event)
		if err != nil {
			return nil, err
		}
		resumed, err := resumeBudgetedModelStepTx(ctx, executor, session, primary, worker, event)
		if err != nil {
			return nil, err
		}
		return append(closed, resumed...), nil
	}
	if maevents.CategoryFor(event.EventType) == maevents.CategorySessionStatus || maevents.CategoryFor(event.EventType) == maevents.CategoryThreadStatus {
		return checks.sessionStatusEventsTx(ctx, executor, session, primary, worker, event)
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
	batch, err := new(eventThreadChecks).sessionStatusEventsTx(ctx, executor, session, primary, worker, running)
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
			if event.ToolUseID == nil || worker.Status != "active" || primary.Status == "terminated" {
				return "", ErrSessionInputConflict
			}
			threadID := ""
			if event.ThreadExternalID != nil {
				threadID = *event.ThreadExternalID
			}
			resolvedEventID, err := maevents.ResolvePendingToolEventID(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, threadID, *event.ToolUseID)
			if err != nil {
				return "", err
			}
			if resolvedEventID == "" {
				if event.EventType == "user.tool_confirmation" && event.ThreadExternalID == nil {
					return "", ErrSessionToolConfirmationInvalid
				}
				return "", ErrSessionToolUseNotPending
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
	checks := eventThreadChecks{primaryStatus: primary.Status}
	event, write, err := checks.prepareSessionEventTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil || !write {
		return sessionEventWriteResult{}, err
	}
	row, err := NewSessionEventMapper(executor).Insert(ctx, sessionEventWriteParameters(event))
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	terminated, err := checks.applySessionEventWriteTx(ctx, executor, session, &primary, event, usdPerHour)
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	written := row.event()
	written.CrossPostedCopy = event.CrossPostedCopy
	written.TargetThreadUUID = event.TargetThreadUUID
	return sessionEventWriteResult{Event: written, Inserted: true, SessionTerminated: terminated}, nil
}

func (checks *eventThreadChecks) insertSessionEventIfAbsentTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, event SessionEvent, usdPerHour *big.Rat) (sessionEventWriteResult, error) {
	event, write, err := checks.prepareSessionEventTx(ctx, executor, session, *primary, event, usdPerHour)
	if err != nil || !write {
		return sessionEventWriteResult{}, err
	}
	row, inserted, err := NewSessionEventMapper(executor).InsertIfAbsent(ctx, sessionEventWriteParameters(event))
	if err != nil || !inserted {
		return sessionEventWriteResult{}, err
	}
	terminated, err := checks.applySessionEventWriteTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil {
		return sessionEventWriteResult{}, err
	}
	written := row.event()
	written.CrossPostedCopy = event.CrossPostedCopy
	written.TargetThreadUUID = event.TargetThreadUUID
	return sessionEventWriteResult{Event: written, Inserted: true, SessionTerminated: terminated}, nil
}

func (checks *eventThreadChecks) prepareSessionEventTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, event SessionEvent, usdPerHour *big.Rat) (SessionEvent, bool, error) {
	if event.EventType == "span.model_request_start" && session.BudgetReachedAt != nil {
		return SessionEvent{}, false, ErrSessionBudgetReached
	}
	if session.BudgetReachedAt != nil {
		allowed, err := budgetAllowsStatus(primary, event)
		if err != nil || !allowed {
			return SessionEvent{}, false, err
		}
	}
	write, err := checks.shouldWriteSessionStatus(ctx, executor, *session, primary, event)
	if err != nil || !write {
		return SessionEvent{}, false, err
	}
	event.OrganizationUUID, event.WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
	event.SessionUUID, event.SessionExternalID = session.UUID, session.ExternalID
	if event.ThreadExternalID == nil {
		event.ThreadExternalID = &primary.ExternalID
	}
	if *event.ThreadExternalID == primary.ExternalID && primary.UUID != "" && primary.WorkspaceUUID == session.WorkspaceUUID && primary.SessionUUID == session.UUID {
		event.ThreadUUID = &primary.UUID
	} else if !event.threadStatusMirror || event.ThreadUUID == nil {
		thread, err := NewSessionThreadMapper(executor).FindEventThread(ctx, session.WorkspaceUUID, session.UUID, *event.ThreadExternalID)
		if err != nil {
			return SessionEvent{}, false, mapNoRows(err)
		}
		event.ThreadUUID = &thread.UUID
	}
	if event.EventType == "session.usage" {
		if session.Status == "running" {
			updated, costErr := settleSessionRuntimeUsage(session.Usage, session.RuntimeRunningSince, event.ProcessedAt, usdPerHour)
			if costErr != nil {
				return SessionEvent{}, false, costErr
			}
			session.Usage = updated
			session.RuntimeRunningSince = nil
		}
		usage, costErr := usageListCostWithRuntime(ctx, executor, *session)
		if costErr != nil {
			return SessionEvent{}, false, costErr
		}
		persisted := stripDerivedUsageFields(usage)
		replaced, costErr := NewSessionMapper(executor).ReplaceUsageAndRuntime(ctx, session.WorkspaceUUID, session.ExternalID, persisted, nil)
		if costErr != nil {
			return SessionEvent{}, false, costErr
		}
		session.Usage = replaced.Usage
		session.RuntimeRunningSince = nil
		if event.Payload, err = sessionUsagePayload(event, session.Usage, session.Activity.UnionSeconds(event.ProcessedAt), session.Budget); err != nil {
			return SessionEvent{}, false, err
		}
	}
	event, err = stampWebSearchPrice(ctx, executor, event)
	if err != nil {
		return SessionEvent{}, false, err
	}
	return event, true, nil
}

func (checks *eventThreadChecks) applySessionEventWriteTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, event SessionEvent, usdPerHour *big.Rat) (bool, error) {
	if err := insertSessionUsageRecord(ctx, executor, event); err != nil {
		return false, err
	}
	if err := attachEventPayloadBlob(ctx, executor, session.WorkspaceUUID, event.PayloadBlobUUID); err != nil {
		return false, err
	}
	return checks.applySessionEventState(ctx, executor, session, primary, event, usdPerHour)
}

func sessionToolResultInputAccepted(primary SessionThread, worker codeSessionInputStateRow, event SessionEvent) (bool, error) {
	if primary.Status == "running" || worker.WorkerStatus == "requires_action" {
		return true, nil
	}
	if primary.Status == "terminated" || worker.Status != "active" || event.ToolUseID == nil {
		return false, nil
	}
	threadID := ""
	if event.ThreadExternalID != nil {
		threadID = *event.ThreadExternalID
	}
	pending, err := maevents.ResolvePendingToolEventID(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, threadID, *event.ToolUseID)
	return pending != "", err
}
