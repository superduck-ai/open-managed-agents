package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const (
	harnessInterruptedToolText     = "The user interrupted this call."
	harnessInterruptedSubagentText = "The user interrupted the subagent."
)

func harnessInterruptEvent(session Session, event SessionEvent) bool {
	return session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && event.EventType == "user.interrupt"
}

func insertHarnessInterruptTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent) ([]SessionEvent, error) {
	if primary.Status == "terminated" {
		return nil, ErrSessionInterruptTargetInvalid
	}
	write, err := insertSessionEventTx(ctx, executor, session, primary, event)
	if err != nil || !write.Inserted {
		return nil, err
	}
	events := []SessionEvent{write.Event}
	if event.ThreadExternalID != nil && *event.ThreadExternalID != primary.ExternalID {
		stopped, err := interruptHarnessChildByIDTx(ctx, executor, *session, primary, *event.ThreadExternalID, event.ProcessedAt)
		return append(events, stopped...), err
	}
	childStopped, err := interruptAllHarnessChildrenTx(ctx, executor, *session, primary, event.ProcessedAt)
	if err != nil {
		return nil, err
	}
	events = append(events, childStopped...)
	row, found, err := NewCloudHarnessMapper(executor).LockCurrentTurn(ctx, harnessTurnRef(*session, ""))
	if err != nil {
		return events, err
	}
	if !found || !row.active() {
		stopped, err := cancelQueuedHarnessTurnTx(ctx, executor, *session)
		return append(events, stopped...), err
	}
	stopped, err := interruptPrimaryHarnessTurnTx(ctx, executor, *session, primary, worker, row, event.ProcessedAt)
	return append(events, stopped...), err
}

func latestHarnessCodeSessionTx(ctx context.Context, executor yourbatis.Executor, session Session) (CodeSession, error) {
	record, err := NewCodeSessionMapper(executor).FindLatestBySessionExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return CodeSession{}, nil
	}
	if err != nil {
		return CodeSession{}, err
	}
	return record.session(), nil
}

func interruptHarnessChildByIDTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, threadExternalID string, at time.Time) ([]SessionEvent, error) {
	threadRow, err := NewSessionThreadMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, threadExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	child := threadRow.thread()
	if child.ParentThreadUUID == nil || *child.ParentThreadUUID != primary.UUID {
		return nil, nil
	}
	childScope := HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	}
	mapper := NewCloudHarnessMapper(executor)
	row, found, err := mapper.LockCurrentTurn(ctx, childScope)
	if err != nil {
		return nil, err
	}
	code, err := latestHarnessCodeSessionTx(ctx, executor, session)
	if err != nil {
		return nil, err
	}
	if found && row.active() {
		return interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, child, row, true, at)
	}
	turns := NewHarnessTurnMapper(executor)
	turnUUID, pending, err := turns.FindFirstPending(ctx, childScope)
	if err != nil || !pending {
		return nil, err
	}
	childScope.UUID = turnUUID
	queued, found, err := turns.Find(ctx, childScope)
	if err != nil || !found {
		return nil, err
	}
	return interruptQueuedChildTurnTx(ctx, executor, mapper, turns, session, primary, code, child, queued, true, at)
}

func interruptAllHarnessChildrenTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, at time.Time) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	turns := NewHarnessTurnMapper(executor)
	activeChildren, err := mapper.ListActiveChildTurns(ctx, session.UUID)
	if err != nil {
		return nil, err
	}
	queuedChildren, err := turns.ListQueuedChildren(ctx, session.UUID)
	if err != nil {
		return nil, err
	}
	if len(activeChildren) == 0 && len(queuedChildren) == 0 {
		return nil, nil
	}
	code, err := latestHarnessCodeSessionTx(ctx, executor, session)
	if err != nil {
		return nil, err
	}
	threads := NewSessionThreadMapper(executor)
	var events []SessionEvent
	for _, row := range activeChildren {
		threadRow, err := threads.FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, row.ThreadUUID)
		if err != nil {
			return nil, mapNoRows(err)
		}
		stopped, err := interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, threadRow.thread(), row, false, at)
		if err != nil {
			return nil, err
		}
		events = append(events, stopped...)
	}
	for _, queued := range queuedChildren {
		threadRow, err := threads.FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, queued.ThreadUUID)
		if err != nil {
			return nil, mapNoRows(err)
		}
		stopped, err := interruptQueuedChildTurnTx(ctx, executor, mapper, turns, session, primary, code, threadRow.thread(), queued, false, at)
		if err != nil {
			return nil, err
		}
		events = append(events, stopped...)
	}
	return events, nil
}

func interruptActiveChildTurnTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session Session, primary SessionThread, code CodeSession, child SessionThread, row harnessTurnRow, wakeParent bool, at time.Time) ([]SessionEvent, error) {
	if row.ParentTurnUUID == nil || row.DelegationToolUUID == nil {
		return nil, ErrInvalidState
	}
	ref := row.reference(HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	})
	if err := cancelHarnessSandboxTask(ctx, executor, ref, row, code, &child); err != nil {
		return nil, err
	}
	cancelledEvents, err := harnessCancelledModelEvents(ctx, executor, session, primary, code, row, &child, at)
	if err != nil {
		return nil, err
	}
	if err := stopHarnessHistory(ctx, executor, ref, row); err != nil {
		return nil, err
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: ref, State: HarnessInterrupted})); err != nil {
		return nil, err
	}
	if err := NewHarnessTurnMapper(executor).Delete(ctx, ref); err != nil {
		return nil, err
	}
	var events []SessionEvent
	if len(cancelledEvents) > 0 {
		batch, err := insertSessionHistoryTx(ctx, executor, session, cancelledEvents)
		if err != nil {
			return nil, err
		}
		events = append(events, batch.Events...)
	}
	parentRef := harnessTurnRef(session, *row.ParentTurnUUID)
	reportEvents, err := settleParentDelegationTx(ctx, executor, mapper, session, code, primary, child, parentRef, *row.DelegationToolUUID, harnessInterruptedSubagentText, HarnessInterrupted, true, wakeParent, at)
	return append(events, reportEvents...), err
}

func interruptQueuedChildTurnTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turns HarnessTurnMapper, session Session, primary SessionThread, code CodeSession, child SessionThread, queued harnessSessionTurnRow, wakeParent bool, at time.Time) ([]SessionEvent, error) {
	if queued.ParentTurnUUID == nil || queued.DelegationToolUUID == nil {
		return nil, ErrInvalidState
	}
	childRef := HarnessTurnRef{
		UUID:             queued.TurnUUID,
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       queued.ThreadUUID,
	}
	if err := requireHarnessLease(turns.DeleteQueued(ctx, childRef)); err != nil {
		return nil, err
	}
	parentRef := harnessTurnRef(session, *queued.ParentTurnUUID)
	return settleParentDelegationTx(ctx, executor, mapper, session, code, primary, child, parentRef, *queued.DelegationToolUUID, harnessInterruptedSubagentText, HarnessInterrupted, true, wakeParent, at)
}

func cancelQueuedHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session Session) ([]SessionEvent, error) {
	ref := harnessTurnRef(session, "")
	mapper := NewHarnessTurnMapper(executor)
	turnUUID, exists, err := mapper.FindFirstPending(ctx, ref)
	if err != nil || !exists {
		return nil, err
	}
	ref.UUID = turnUUID
	if err := requireHarnessLease(mapper.DeleteQueued(ctx, ref)); err != nil {
		return nil, err
	}
	return settleHarnessTurnTx(ctx, executor, session, turnUUID, HarnessInterrupted)
}

func interruptPrimaryHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, row harnessTurnRow, at time.Time) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	ref := row.reference(harnessTurnRef(session, ""))
	var code CodeSession
	if row.WorkerEpoch != 0 {
		var err error
		code, err = latestHarnessCodeSessionTx(ctx, executor, session)
		if err != nil {
			return nil, err
		}
	}
	if err := cancelHarnessSandboxTask(ctx, executor, ref, row, code, nil); err != nil {
		return nil, err
	}
	events, err := harnessCancelledModelEvents(ctx, executor, session, primary, code, row, nil, at)
	if err != nil {
		return nil, err
	}
	if err := stopHarnessHistory(ctx, executor, ref, row); err != nil {
		return nil, err
	}
	if err := clearHarnessInterruptChoices(ctx, executor, session, primary, worker); err != nil {
		return nil, err
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: ref, State: HarnessInterrupted})); err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events)
	if err != nil {
		return nil, err
	}
	final, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, HarnessInterrupted)
	return append(batch.Events, final...), err
}

func clearHarnessInterruptChoices(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow) error {
	metadata, err := maevents.ClearPendingToolRequests(worker.WorkerExternalMetadata, primary.ExternalID, "")
	if err != nil || worker.ExternalID == "" {
		return err
	}
	if _, err := NewCodeSessionMapper(executor).UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, true); err != nil {
		return err
	}
	worker.WorkerExternalMetadata = metadata
	return nil
}

func stopHarnessHistory(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow) error {
	key := row.historyKey(ref)
	conversation := NewHarnessConversationMapper(executor)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	state.Choices = nil
	historyTurnUUID := row.historyTurnUUID()
	if err := discardUnvalidatedHarnessHistory(ctx, conversation, key, historyTurnUUID, &state); err != nil {
		return err
	}
	if row.TaskKind == HarnessToolTask || row.TaskKind == HarnessModelTask || row.TaskKind == HarnessSubagentTask {
		results, err := stopHarnessPendingTools(ctx, NewCloudHarnessMapper(executor), ref, row)
		if err != nil {
			return err
		}
		state.MessageCount, err = appendHarnessMessages(ctx, conversation, key, &historyTurnUUID, state.MessageCount, results)
		if err != nil {
			return err
		}
	}
	state.Version++
	return saveHarnessTransition(ctx, executor, key, state)
}

func stopHarnessPendingTools(ctx context.Context, mapper CloudHarnessMapper, ref HarnessTurnRef, row harnessTurnRow) ([]harness.MessageWithID, error) {
	batch, err := harnessHistoryToolBatch(ctx, mapper, ref, row)
	if err != nil {
		return nil, err
	}
	results := make([]harness.MessageWithID, 0, len(batch))
	for _, tool := range batch {
		if tool.Result == nil {
			tool.Result, tool.Failed = new(harnessInterruptedToolText), true
			if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
				Ref: ref, ToolUUID: tool.UUID, Text: *tool.Result, Failed: true,
			})); err != nil {
				return nil, err
			}
		}
		results = append(results, harnessHistoryToolResult(tool))
	}
	return results, nil
}

func cancelHarnessSandboxTask(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow, code CodeSession, child *SessionThread) error {
	if row.TaskKind != HarnessToolTask || row.ToolUUID == nil || code.Status != "active" || row.WorkerEpoch == 0 {
		return nil
	}
	threadID := "root"
	if child != nil {
		threadID = child.ExternalID
	}
	_, err := cancelSandboxToolCallTx(ctx, NewSandboxToolCallMapper(executor), SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: code.ExternalID,
		ThreadID: threadID, CallID: *row.ToolUUID, WorkerEpoch: row.WorkerEpoch,
	})
	return err
}

func harnessCancelledModelEvents(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, code CodeSession, row harnessTurnRow, child *SessionThread, at time.Time) ([]SessionEvent, error) {
	if code.UUID == "" || row.State != "running" || row.TaskKind == HarnessToolTask {
		return nil, nil
	}
	startID := maevents.HarnessModelRequestID(code.ExternalID, row.UUID, row.WorkerEpoch)
	mapper := NewSessionEventMapper(executor)
	start, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, startID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	eventID := startID + "_end"
	if _, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, eventID); !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	owner := primary.ExternalID
	if child != nil {
		owner = child.ExternalID
	}
	var original struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(start.Payload, &original); err != nil {
		return nil, err
	}
	var eventIDs []string
	if row.TaskKind != HarnessCompactionTask {
		eventIDs = []string{maevents.StablePublicEventID(code.ExternalID, startID+":message")}
	}
	payload := struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		StartID   string `json:"model_request_start_id"`
		RequestID string `json:"request_id"`
		Model     string `json:"model"`
		IsError   bool   `json:"is_error"`
		Error     struct {
			Type string `json:"type"`
		} `json:"error"`
		EventIDs []string `json:"event_ids,omitempty"`
	}{ID: eventID, Type: "span.model_request_end", StartID: startID, RequestID: startID, Model: original.Model, IsError: true,
		EventIDs: eventIDs}
	payload.Error.Type = "cancelled"
	event, err := newHarnessSubagentEvent(eventID, payload.Type, &owner, payload, at)
	return []SessionEvent{event}, err
}
