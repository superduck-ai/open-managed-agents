package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"math/big"
	"slices"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/logging"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type sessionStopReason struct {
	Type     string   `json:"type"`
	Detail   string   `json:"detail,omitempty"`
	EventIDs []string `json:"event_ids,omitempty"`
}

type sessionStatusPayload struct {
	ID              string             `json:"id"`
	Type            string             `json:"type"`
	ProcessedAt     time.Time          `json:"processed_at"`
	SessionThreadID string             `json:"session_thread_id,omitempty"`
	AgentName       string             `json:"agent_name,omitempty"`
	StopReason      *sessionStopReason `json:"stop_reason,omitempty"`
}

func (checks *eventThreadChecks) sessionStatusEventsTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, source SessionEvent) ([]SessionEvent, error) {
	if source.EventType == "session.deleted" {
		return []SessionEvent{source}, nil
	}
	status, isThread := maevents.ThreadStatus(source.EventType)
	if !isThread {
		var isStatus bool
		status, isStatus = maevents.SessionStatus(source.EventType)
		if !isStatus {
			return []SessionEvent{source}, nil
		}
	}
	thread := primary
	if isThread && source.StatusThreadID != "" && source.StatusThreadID != primary.ExternalID {
		target, err := checks.resolveChildTx(ctx, executor, session, source.StatusThreadID)
		if err != nil {
			return nil, err
		}
		thread = target
	}
	if thread.Status == "terminated" && isThread {
		return nil, nil
	}
	var payload sessionStatusPayload
	if len(source.Payload) > 0 {
		if err := jsonv2.Unmarshal(source.Payload, &payload); err != nil {
			return nil, err
		}
	}
	if status == "idle" {
		reason, apply, err := resolveIdleStopReasonTx(ctx, executor, session, thread, &source, payload.StopReason)
		if err != nil || !apply {
			return nil, err
		}
		payload.StopReason = reason
	}
	if err := clearStoppedToolRequestsTx(ctx, executor, session, primary.ExternalID, thread.ExternalID, worker, source.EventType, payload.StopReason); err != nil {
		return nil, err
	}
	pending, err := maevents.PendingToolEventIDs(worker.WorkerExternalMetadata, primary.ExternalID, thread.ExternalID)
	if err != nil {
		return nil, err
	}
	if status == "running" && len(pending) > 0 {
		return nil, nil
	}
	allPending, err := maevents.PendingToolEventIDs(worker.WorkerExternalMetadata, primary.ExternalID, "")
	if err != nil {
		return nil, err
	}
	if status == "idle" && unbackedRequiresAction(payload.StopReason, worker.WorkerStatus, isThread, pending, allPending) {
		return nil, nil
	}
	threadEvent, err := newSessionStatusEvent(source, "session.thread_status_"+statusEventSuffix(status), thread, statusStopReason(status, payload.StopReason, pending))
	if err != nil {
		return nil, err
	}
	threadEvent.ThreadExternalID = source.ThreadExternalID
	threadEvents, err := sessionThreadStatusCopies(threadEvent, primary, thread)
	if err != nil {
		return nil, err
	}
	sessionStatus, err := checks.sessionStatusAfterSourceTx(ctx, executor, session, thread, source.EventType, status)
	if err != nil {
		return nil, err
	}

	sessionType := "session.status_" + statusEventSuffix(sessionStatus)
	if !isThread {
		sessionType = source.EventType
	}
	sessionReason := statusStopReason(sessionStatus, payload.StopReason, allPending)
	sessionReason, err = primaryIdleStopReasonTx(ctx, executor, session, primary, thread, sessionStatus, sessionReason)
	if err != nil {
		return nil, err
	}
	sessionEvent, err := newSessionStatusEvent(source, sessionType, SessionThread{}, sessionReason)
	if err != nil {
		return nil, err
	}
	return sessionStatusEventSequence(sessionStatus, source, threadEvents, sessionEvent), nil
}

func sessionStatusEventSequence(status string, source SessionEvent, threadEvents []SessionEvent, sessionEvent SessionEvent) []SessionEvent {
	if status == "running" || status == "rescheduling" {
		return append([]SessionEvent{sessionEvent}, threadEvents...)
	}
	if status == "idle" {
		usage := SessionEvent{
			UUID: uuid.NewV4().String(), ExternalID: derivedStatusEventID(source.ExternalID, "session.usage"),
			EventType: "session.usage", CreatedAt: source.CreatedAt, ProcessedAt: source.ProcessedAt,
		}
		return append(threadEvents, usage, sessionEvent)
	}
	return append(threadEvents, sessionEvent)
}

func sessionUsagePayload(event SessionEvent, usage json.RawMessage, activeSeconds float64, budget json.RawMessage) (json.RawMessage, error) {
	rendered := sessioncontract.RenderSessionUsageFromRawJSON(usage, activeSeconds, budget)
	var topBudget any
	if len(budget) > 0 && string(budget) != "null" {
		topBudget = budget
	}
	return jsonv2.Marshal(map[string]any{
		"id": event.ExternalID, "type": event.EventType, "processed_at": event.ProcessedAt, "usage": rendered, "budget": topBudget,
	})
}

func clearStoppedToolRequestsTx(ctx context.Context, executor yourbatis.Executor, session Session, primaryID, threadID string, worker *codeSessionInputStateRow, eventType string, reason *sessionStopReason) error {
	status, isThread := maevents.ThreadStatus(eventType)
	if !isThread {
		status, _ = maevents.SessionStatus(eventType)
	}
	if status != "terminated" && (reason == nil || reason.Type != "retries_exhausted") {
		return nil
	}
	if status == "terminated" && !isThread {
		threadID = ""
	}
	metadata, err := maevents.ClearPendingToolRequests(worker.WorkerExternalMetadata, primaryID, threadID)
	if err != nil {
		return err
	}
	clearDetails := threadID == "" || threadID == primaryID
	if clearDetails || !bytes.Equal(metadata, worker.WorkerExternalMetadata) {
		if _, err := NewCodeSessionMapper(executor).UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, clearDetails); err != nil {
			return err
		}
	}
	worker.WorkerExternalMetadata = metadata
	return nil
}

func resolveIdleStopReasonTx(ctx context.Context, executor yourbatis.Executor, session Session, thread SessionThread, source *SessionEvent, reason *sessionStopReason) (*sessionStopReason, bool, error) {
	if reason != nil && reason.Type == HarnessInterrupted && session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
		return &sessionStopReason{Type: "end_turn"}, true, nil
	}
	if reason != nil && reason.Type != "end_turn" && reason.Type != "retries_exhausted" {
		return reason, true, nil
	}
	mapper := NewSessionEventMapper(executor)
	if reason != nil && reason.Type == "retries_exhausted" {
		start, found, err := mapper.FindLatestTurnStart(ctx, session.WorkspaceUUID, session.ExternalID, thread.ExternalID)
		if err != nil || (found && start.ProcessedAt != nil && source.ProcessedAt.Before(*start.ProcessedAt)) {
			return nil, false, err
		}
		if thread.Status == "idle" {
			previous, found, err := mapper.FindLatestStatus(ctx, session.WorkspaceUUID, session.ExternalID, thread.ExternalID)
			if err != nil {
				return nil, false, err
			}
			if found && previous.ProcessedAt != nil && source.ProcessedAt.Before(*previous.ProcessedAt) {
				source.ProcessedAt = *previous.ProcessedAt
			}
		}
		return reason, true, nil
	}
	pending, err := mapper.HasInputBlockingIdle(ctx, session.WorkspaceUUID, session.ExternalID, thread.ExternalID, source.ProcessedAt)
	if err != nil || pending {
		return nil, false, err
	}
	if thread.Status != "idle" {
		return reason, true, nil
	}
	previous, found, err := mapper.FindLatestStatus(ctx, session.WorkspaceUUID, session.ExternalID, thread.ExternalID)
	if err != nil || !found {
		return reason, true, err
	}
	if previous.EventType != "session.thread_status_idle" {
		return reason, true, nil
	}
	var status sessionStatusPayload
	if err := jsonv2.Unmarshal(previous.Payload, &status); err != nil {
		return nil, false, err
	}
	if status.StopReason != nil && status.StopReason.Type == "retries_exhausted" {
		return status.StopReason, true, nil
	}
	return reason, true, nil
}

func trackPrimaryThreadStatus(primary *SessionThread, event SessionEvent) {
	status, ok := maevents.ThreadStatus(event.EventType)
	if ok && (event.StatusThreadID == "" || event.StatusThreadID == primary.ExternalID) {
		primary.Status = status
	}
}

func sessionStatusAfterThread(threads []sessionThreadRow, threadID, status string) string {
	for i := range threads {
		if threads[i].ExternalID == threadID {
			threads[i].Status = status
		}
	}
	for _, active := range []string{"running", "rescheduling", "idle"} {
		if slices.ContainsFunc(threads, func(thread sessionThreadRow) bool { return thread.Status == active }) {
			return active
		}
	}
	return "terminated"
}

// A requires_action idle is dropped when no pending tool request backs it.
func unbackedRequiresAction(reason *sessionStopReason, workerStatus string, isThread bool, threadPending, allPending []string) bool {
	if reason == nil || reason.Type != "requires_action" {
		return false
	}
	// Without event IDs, the worker's own requires_action state is the backing request.
	if len(reason.EventIDs) == 0 && workerStatus == "requires_action" {
		return false
	}
	return len(allPending) == 0 || (isThread && len(threadPending) == 0)
}

// Public status event names use the past participle only for rescheduling.
func statusEventSuffix(status string) string {
	if status == "rescheduling" {
		return "rescheduled"
	}
	return status
}

// Derived status events need deterministic IDs so retried reports stay idempotent.
func derivedStatusEventID(sourceID, eventType string) string {
	sum := sha256.Sum256([]byte(sourceID + "\x00" + eventType))
	return "sevt_" + hex.EncodeToString(sum[:16])
}

func statusStopReason(status string, reason *sessionStopReason, pending []string) *sessionStopReason {
	if status != "idle" {
		return nil
	}
	if len(pending) > 0 {
		return &sessionStopReason{Type: "requires_action", EventIDs: pending}
	}
	if reason == nil || reason.Type == "" || reason.Type == "requires_action" {
		return &sessionStopReason{Type: "end_turn"}
	}
	return reason
}

func threadAgentName(snapshot json.RawMessage) (string, error) {
	if len(snapshot) == 0 {
		return "", nil
	}
	var agent struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
	}
	if err := jsonv2.Unmarshal(snapshot, &agent); err != nil {
		return "", err
	}
	if agent.Name != "" {
		return agent.Name, nil
	}
	return agent.DisplayName, nil
}

func newSessionStatusEvent(source SessionEvent, eventType string, thread SessionThread, reason *sessionStopReason) (SessionEvent, error) {
	eventID := source.ExternalID
	if eventType != source.EventType {
		eventID = derivedStatusEventID(source.ExternalID, eventType)
	}
	agentName, err := threadAgentName(thread.AgentSnapshot)
	if err != nil {
		return SessionEvent{}, err
	}
	payload, err := jsonv2.Marshal(sessionStatusPayload{
		ID: eventID, Type: eventType, ProcessedAt: source.ProcessedAt,
		SessionThreadID: thread.ExternalID, AgentName: agentName, StopReason: reason,
	})
	if err != nil {
		return SessionEvent{}, err
	}
	return SessionEvent{
		UUID: uuid.NewV4().String(), ExternalID: eventID, EventType: eventType,
		StatusThreadID: thread.ExternalID, Payload: payload,
		CreatedAt: source.CreatedAt, ProcessedAt: source.ProcessedAt,
	}, nil
}

type eventThreadChecks struct {
	child         *SessionThread
	primaryStatus string
	usageIdle     *bool
}

func (checks *eventThreadChecks) resolveChildTx(ctx context.Context, executor yourbatis.Executor, session Session, id string) (SessionThread, error) {
	if child := checks.child; child != nil && child.ExternalID == id && child.SessionUUID == session.UUID && child.WorkspaceUUID == session.WorkspaceUUID && child.UUID != "" {
		return *child, nil
	}
	row, err := NewSessionThreadMapper(executor).FindEventThread(ctx, session.WorkspaceUUID, session.UUID, id)
	if err != nil {
		return SessionThread{}, mapNoRows(err)
	}
	child := row.thread(session)
	checks.child = &child
	return child, nil
}

func historyThreadChecks(index int, runtime, primaryStatus string) eventThreadChecks {
	if index == 0 && runtime == sessioncontract.CloudHarnessRuntime {
		return eventThreadChecks{primaryStatus: primaryStatus}
	}
	return eventThreadChecks{}
}

func sessionThreadsIdle(ctx context.Context, executor yourbatis.Executor, session Session) (bool, error) {
	active, err := NewSessionThreadMapper(executor).HasActiveThread(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return false, err
	}
	return !active, nil
}

func (checks *eventThreadChecks) shouldWriteSessionStatus(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, event SessionEvent) (bool, error) {
	prior := *checks
	*checks = eventThreadChecks{}
	if event.threadStatusMirror || event.EventType == "session.deleted" {
		return true, nil
	}
	if event.EventType == "session.usage" {
		if session.Status == "idle" {
			return false, nil
		}
		idle, err := sessionThreadsIdle(ctx, executor, session)
		if err == nil && session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
			checks.usageIdle = &idle
		}
		return idle, err
	}
	status, isThread := maevents.ThreadStatus(event.EventType)
	current, threadID := session.Status, ""
	if isThread {
		threadID = event.StatusThreadID
		if threadID == "" {
			threadID = primary.ExternalID
		}
		current = prior.primaryStatus
		if threadID != primary.ExternalID && prior.child != nil && prior.child.ExternalID == threadID {
			current = prior.child.Status
		} else if current == "" || threadID != primary.ExternalID {
			row, err := NewSessionThreadMapper(executor).FindEventThread(ctx, session.WorkspaceUUID, session.UUID, threadID)
			if err != nil {
				return false, mapNoRows(err)
			}
			current = row.Status
		}
	} else {
		var isStatus bool
		status, isStatus = maevents.SessionStatus(event.EventType)
		if !isStatus {
			return true, nil
		}
		if status == "idle" {
			if prior.usageIdle == nil {
				idle, err := sessionThreadsIdle(ctx, executor, session)
				if err != nil || !idle {
					return false, err
				}
			} else if !*prior.usageIdle {
				return false, nil
			}
		}
	}
	if current != status {
		return true, nil
	}
	if status != "idle" {
		return false, nil
	}
	return idleReasonChanged(ctx, executor, session, threadID, event)
}

func idleReasonChanged(ctx context.Context, executor yourbatis.Executor, session Session, threadID string, event SessionEvent) (bool, error) {
	previous, found, err := NewSessionEventMapper(executor).FindLatestStatus(ctx, session.WorkspaceUUID, session.ExternalID, threadID)
	if err != nil {
		return false, err
	}
	var before, after sessionStatusPayload
	if found {
		if err := jsonv2.Unmarshal(previous.Payload, &before); err != nil {
			return false, err
		}
	}
	if err := jsonv2.Unmarshal(event.Payload, &after); err != nil {
		return false, err
	}
	oldReason, newReason := before.StopReason, after.StopReason
	if oldReason == nil {
		oldReason = &sessionStopReason{Type: "end_turn"}
	}
	if newReason == nil {
		newReason = &sessionStopReason{Type: "end_turn"}
	}
	slices.Sort(oldReason.EventIDs)
	slices.Sort(newReason.EventIDs)
	return oldReason.Type != newReason.Type || oldReason.Detail != newReason.Detail || !slices.Equal(slices.Compact(oldReason.EventIDs), slices.Compact(newReason.EventIDs)), nil
}

func settleSessionRuntimeUsage(usage json.RawMessage, runtimeStart *time.Time, processedAt time.Time, usdPerHour *big.Rat) (json.RawMessage, error) {
	cleaned := stripDerivedUsageFields(usage)
	if runtimeStart == nil || processedAt.IsZero() {
		return cleaned, nil
	}
	durationMillis := processedAt.Sub(*runtimeStart).Milliseconds()
	if durationMillis <= 0 {
		return cleaned, nil
	}
	updated, err := addActiveMillisecondsJSON(cleaned, durationMillis)
	if err != nil {
		return nil, err
	}
	if usdPerHour == nil || usdPerHour.Sign() <= 0 {
		return updated, nil
	}
	return addRuntimeCostUSD(updated, durationMillis, usdPerHour)
}

func (checks *eventThreadChecks) applyThreadStatusState(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, event SessionEvent, status string) error {
	threadID := event.StatusThreadID
	if threadID == "" {
		threadID = primary.ExternalID
	}
	prevStatus, prevActivity, err := checks.resolveThreadActivityStateTx(ctx, executor, *session, *primary, threadID)
	if err != nil {
		return err
	}
	nextSessionActivity, nextThreadActivity, clamped := session.Activity.ApplyThreadTransition(prevActivity, prevStatus, status, event.ProcessedAt)
	if clamped {
		logging.LoggerOrDefault(nil).WarnContext(ctx, "session activity timestamp regressed and was clamped",
			"workspace_uuid", session.WorkspaceUUID,
			"session_id", session.ExternalID,
			"thread_id", threadID,
			"processed_at", event.ProcessedAt,
			"last_at", activityLastAtLogValue(session.Activity.LastAt),
		)
	}
	if _, err := NewSessionThreadMapper(executor).SetStatusAndActivity(ctx, threadStatusActivityParams{
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: session.ExternalID,
		ThreadExternalID:  threadID,
		Status:            status,
		Activity:          nextThreadActivity,
	}); err != nil {
		return err
	}
	if _, err := NewSessionMapper(executor).SetActivity(ctx, session.WorkspaceUUID, session.ExternalID, nextSessionActivity); err != nil {
		return err
	}
	session.Activity = nextSessionActivity
	checks.recordThreadActivity(primary, threadID, status, nextThreadActivity)
	return nil
}

func (checks *eventThreadChecks) resolveThreadActivityStateTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, threadID string) (string, ThreadActivityState, error) {
	if threadID == primary.ExternalID {
		return primary.Status, primary.Activity, nil
	}
	if checks != nil && checks.child != nil && checks.child.ExternalID == threadID {
		return checks.child.Status, checks.child.Activity, nil
	}
	row, err := NewSessionThreadMapper(executor).FindEventThread(ctx, session.WorkspaceUUID, session.UUID, threadID)
	if err != nil {
		return "", ThreadActivityState{}, mapNoRows(err)
	}
	return row.Status, row.activityState(), nil
}

func (checks *eventThreadChecks) recordThreadActivity(primary *SessionThread, threadID, status string, activity ThreadActivityState) {
	if threadID == primary.ExternalID {
		primary.Activity = activity
		primary.Status = status
		return
	}
	if checks != nil && checks.child != nil && checks.child.ExternalID == threadID {
		checks.child.Activity = activity
		checks.child.Status = status
	}
}

func applySessionStatusState(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, event SessionEvent, status string, usdPerHour *big.Rat) (bool, error) {
	mapper := NewSessionMapper(executor)
	nextRuntime := cloneTimePtr(session.RuntimeRunningSince)
	nextActivity := session.Activity
	if (status == "rescheduling" || status == "terminated") && session.Status == "running" {
		updated, err := settleSessionRuntimeUsage(session.Usage, session.RuntimeRunningSince, event.ProcessedAt, usdPerHour)
		if err != nil {
			return false, err
		}
		row, err := mapper.ReplaceUsageAndRuntime(ctx, session.WorkspaceUUID, session.ExternalID, updated, nil)
		if err != nil {
			return false, err
		}
		session.Usage = row.Usage
		nextRuntime = nil
	} else if status == "running" && session.Status != "running" && nextRuntime == nil && !event.ProcessedAt.IsZero() {
		nextRuntime = copyTimePtr(event.ProcessedAt)
	} else if status != "running" {
		nextRuntime = nil
	}
	terminated := session.Status != "terminated" && status == "terminated"
	if terminated {
		var clamped bool
		nextActivity, clamped = nextActivity.CloseAll(event.ProcessedAt)
		if clamped {
			logging.LoggerOrDefault(nil).WarnContext(ctx, "session activity close timestamp regressed and was clamped",
				"workspace_uuid", session.WorkspaceUUID,
				"session_id", session.ExternalID,
				"processed_at", event.ProcessedAt,
				"last_at", activityLastAtLogValue(session.Activity.LastAt),
			)
		}
		if err := NewSessionThreadMapper(executor).CloseRunningBySession(ctx, session.WorkspaceUUID, session.UUID, event.ProcessedAt); err != nil {
			return false, err
		}
		primary.Activity.RunningSince = nil
	}
	if _, err := mapper.SetStatusAndActivity(ctx, sessionStatusActivityParams{
		WorkspaceUUID:       session.WorkspaceUUID,
		SessionExternalID:   session.ExternalID,
		Status:              status,
		Activity:            nextActivity,
		RuntimeRunningSince: nextRuntime,
	}); err != nil {
		return false, err
	}
	session.Status = status
	session.Activity = nextActivity
	session.RuntimeRunningSince = nextRuntime
	return terminated, nil
}

func (checks *eventThreadChecks) applySessionEventState(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, event SessionEvent, usdPerHour *big.Rat) (bool, error) {
	if event.threadStatusMirror {
		return false, nil
	}
	if event.UsageIncrement != nil {
		row, err := NewSessionMapper(executor).AddUsage(ctx, session.WorkspaceUUID, session.UUID, *event.ThreadUUID, *event.UsageIncrement)
		if err != nil {
			return false, err
		}
		session.Usage = row.Usage
	}
	if status, ok := maevents.ThreadStatus(event.EventType); ok {
		return false, checks.applyThreadStatusState(ctx, executor, session, primary, event, status)
	}
	if status, ok := maevents.SessionStatus(event.EventType); ok {
		return applySessionStatusState(ctx, executor, session, primary, event, status, usdPerHour)
	}
	return false, nil
}

func primaryIdleStopReasonTx(ctx context.Context, executor yourbatis.Executor, session Session, primary, thread SessionThread, status string, reason *sessionStopReason) (*sessionStopReason, error) {
	if status != "idle" || thread.ExternalID == primary.ExternalID {
		return reason, nil
	}
	latest, found, err := NewSessionEventMapper(executor).FindLatestStatus(ctx, session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
	if err != nil || !found || latest.EventType != "session.thread_status_idle" {
		return reason, err
	}
	var payload sessionStatusPayload
	if err := jsonv2.Unmarshal(latest.Payload, &payload); err != nil {
		return nil, err
	}
	if payload.StopReason != nil && payload.StopReason.Type == "retries_exhausted" {
		return payload.StopReason, nil
	}
	return reason, nil
}

func (checks *eventThreadChecks) sessionStatusAfterSourceTx(ctx context.Context, executor yourbatis.Executor, session Session, thread SessionThread, eventType, status string) (string, error) {
	if _, isThread := maevents.ThreadStatus(eventType); !isThread {
		return status, nil
	}
	if checks.primaryStatus == "running" && checks.child != nil && checks.child.UUID == thread.UUID {
		return "running", nil
	}
	threads, err := NewSessionThreadMapper(executor).List(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return "", err
	}
	return sessionStatusAfterThread(threads, thread.ExternalID, status), nil
}

func budgetAllowsStatus(primary SessionThread, event SessionEvent) (bool, error) {
	if event.threadStatusMirror {
		return true, nil
	}
	status, isThread := maevents.ThreadStatus(event.EventType)
	if isThread {
		if event.StatusThreadID != "" && event.StatusThreadID != primary.ExternalID {
			return true, nil
		}
	} else {
		status, _ = maevents.SessionStatus(event.EventType)
	}
	switch status {
	case "running", "rescheduling":
		return false, nil
	case "idle":
		var payload sessionStatusPayload
		if err := jsonv2.Unmarshal(event.Payload, &payload); err != nil {
			return false, err
		}
		return payload.StopReason != nil && payload.StopReason.Type == "budget_reached", nil
	default:
		return true, nil
	}
}
