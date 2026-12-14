package db

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
	"github.com/superduck-ai/yourbatis"
)

type HarnessDelegation struct {
	ThreadID      string
	AgentSnapshot json.RawMessage
	Prompt        string
}

func (d *DB) HarnessSubagent(ctx context.Context, lease HarnessTurnLease) (*SessionThread, error) {
	lease = lease.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, lease.Ref)
	if err != nil {
		return nil, err
	}
	if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch {
		return nil, ErrWorkerEpochMismatch
	}
	return harnessSubagentThread(ctx, d.mapperDB, lease.Ref, row)
}

func harnessSubagentThread(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow) (*SessionThread, error) {
	if !row.isChild() {
		return nil, nil
	}
	thread, err := NewSessionThreadMapper(executor).FindByUUID(ctx, ref.OrganizationUUID, ref.WorkspaceUUID, row.SessionUUID, row.ThreadUUID)
	if err != nil {
		return nil, mapNoRows(err)
	}
	return new(thread.thread()), nil
}

func (d *DB) StartHarnessSubagent(ctx context.Context, lease HarnessTurnLease, code CodeSession, tool HarnessTool, delegation HarnessDelegation) ([]SessionEvent, error) {
	lease = lease.normalized()
	var events []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, code.SessionExternalID)
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, lease.Ref) || code.UUID != lease.CodeSessionUUID {
			return ErrWorkerEpochMismatch
		}
		if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
			return err
		}
		mapper := NewCloudHarnessMapper(executor)
		row, found, err := mapper.Lock(ctx, lease.Ref)
		if err != nil {
			return err
		}
		if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch || row.TaskKind != HarnessToolTask ||
			row.task(lease.Ref).UUID != tool.UUID || row.isChild() {
			return ErrWorkerEpochMismatch
		}
		events, err = startHarnessSubagentTx(ctx, executor, session, lease, row, tool, delegation)
		return err
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

func (d *DB) InterruptHarnessSubagent(ctx context.Context, lease HarnessTurnLease, code CodeSession, threadExternalID string) ([]SessionEvent, *HarnessControlSignal, error) {
	lease = lease.normalized()
	var (
		events []SessionEvent
		signal *HarnessControlSignal
	)
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, code.SessionExternalID)
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, lease.Ref) || code.UUID != lease.CodeSessionUUID {
			return ErrWorkerEpochMismatch
		}
		if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
			return err
		}
		row, found, err := NewCloudHarnessMapper(executor).Lock(ctx, lease.Ref)
		if err != nil {
			return err
		}
		if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch || row.TaskKind != HarnessToolTask || row.isChild() {
			return ErrWorkerEpochMismatch
		}
		threadMapper := NewSessionThreadMapper(executor)
		primaryRow, err := threadMapper.FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
		if err != nil {
			return err
		}
		primary := primaryRow.thread()
		childRow, err := threadMapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, threadExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		child := childRow.thread()
		if child.ParentThreadUUID == nil || *child.ParentThreadUUID != primary.UUID {
			return ErrNotFound
		}
		if child.ArchivedAt != nil || child.Status == "terminated" {
			return ErrSessionInputConflict
		}
		events, signal, err = interruptHarnessChildTx(ctx, executor, session, primary, child, nil, false, time.Now().UTC())
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return events, signal, nil
}

func startHarnessSubagentTx(ctx context.Context, executor yourbatis.Executor, session Session, lease HarnessTurnLease, row harnessTurnRow, tool HarnessTool, delegation HarnessDelegation) ([]SessionEvent, error) {
	mapper := NewSessionThreadMapper(executor)
	primaryRow, err := mapper.FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return nil, err
	}
	primary := primaryRow.thread()
	now := time.Now().UTC()
	child, err := resolveHarnessDelegationThread(ctx, executor, session, primary, lease, tool, delegation, now)
	if err != nil {
		return nil, err
	}
	cloudMapper := NewCloudHarnessMapper(executor)
	if err := requireHarnessLease(cloudMapper.MarkToolDelegated(ctx, lease.Ref, tool.UUID, child.UUID)); err != nil {
		return nil, err
	}
	turnMsg := HarnessTurnMessage{Text: delegation.Prompt}
	if row.TraceID != "" && row.TurnSpanID != "" {
		turnMsg.TraceParent = tracecontext.Format(row.TraceID, row.TurnSpanID, row.TraceSampled)
		turnMsg.TraceState = row.TraceState
	}
	raw, err := json.Marshal(turnMsg)
	if err != nil {
		return nil, err
	}
	childRef := HarnessTurnRef{
		UUID:             tool.UUID,
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	}
	if err := NewHarnessTurnMapper(executor).Insert(ctx, harnessTurnInsertParams{
		Ref:                childRef,
		ParentTurnUUID:     &lease.Ref.UUID,
		DelegationToolUUID: &tool.UUID,
		InputMessage:       string(raw),
		CreatedAt:          now,
	}); err != nil {
		return nil, err
	}
	toolBatch, err := cloudMapper.ListToolBatch(ctx, lease.Ref, tool.UUID)
	if err != nil {
		return nil, err
	}
	if err := finishToolBatchTx(ctx, executor, cloudMapper, lease, row, toolBatch, tool.UUID); err != nil {
		return nil, err
	}
	events, err := harnessDelegationEvents(primary, child, tool.UUID, delegation.Prompt, delegation.ThreadID == "", now)
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events)
	return batch.Events, err
}

func (d *DB) HarnessDelegationPrompt(ctx context.Context, lease HarnessTurnLease, sessionID string) (string, error) {
	lease = lease.normalized()
	return loadHarnessDelegationPrompt(ctx, d.mapperDB, lease.Ref, sessionID, lease.Ref.UUID)
}

func loadHarnessDelegationPrompt(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, sessionID, delegationID string) (string, error) {
	id := derivedStatusEventID(delegationID, "delegate")
	row, err := NewSessionEventMapper(executor).FindByExternalID(ctx, ref.WorkspaceUUID, sessionID, id)
	if err != nil {
		return "", mapNoRows(err)
	}
	if row.OrganizationUUID != ref.OrganizationUUID || row.SessionUUID != ref.SessionUUID || row.EventType != "agent.thread_message_sent" {
		return "", ErrInvalidState
	}
	var message harnessThreadMessage
	if err := json.Unmarshal(row.Payload, &message); err != nil {
		return "", err
	}
	if len(message.Content) != 1 || message.Content[0].Type != "text" || message.Content[0].Text == "" {
		return "", ErrInvalidState
	}
	return message.Content[0].Text, nil
}

func resolveHarnessDelegationThread(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, lease HarnessTurnLease, tool HarnessTool, delegation HarnessDelegation, at time.Time) (SessionThread, error) {
	mapper := NewSessionThreadMapper(executor)
	conversation := NewHarnessConversationMapper(executor)
	if delegation.ThreadID != "" {
		row, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, delegation.ThreadID)
		if err != nil {
			return SessionThread{}, mapNoRows(err)
		}
		child := row.thread()
		if child.ParentThreadUUID == nil || *child.ParentThreadUUID != primary.UUID || child.Status != "idle" || child.ArchivedAt != nil {
			return SessionThread{}, ErrSessionInputConflict
		}
		state, found, err := conversation.FindThread(ctx, harnessThreadKey{Scope: lease.Ref.conversationScope(), UUID: child.UUID})
		if err != nil {
			return SessionThread{}, err
		}
		if !found || state.Closed {
			return SessionThread{}, ErrSessionInputConflict
		}
		return child, nil
	}
	existing, err := mapper.List(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return SessionThread{}, err
	}
	activeChildren := 0
	for _, item := range existing {
		if item.ParentThreadUUID != nil && item.ArchivedAt == nil && item.Status != "terminated" {
			activeChildren++
		}
	}
	if activeChildren >= sessioncontract.HarnessMaxSubagentThreads {
		return SessionThread{}, ErrSubagentCapacityReached
	}
	id, err := ids.New("sthr_")
	if err != nil {
		return SessionThread{}, err
	}
	child := SessionThread{
		UUID: uuid.NewString(), ExternalID: id, OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID,
		SessionUUID: session.UUID, SessionExternalID: session.ExternalID, ParentThreadUUID: &primary.UUID,
		ParentThreadExternalID: &primary.ExternalID, AgentSnapshot: delegation.AgentSnapshot, Status: "idle", CreatedAt: at,
		Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
	}
	if _, err := mapper.Insert(ctx, sessionThreadWriteParameters(child)); err != nil {
		return SessionThread{}, err
	}
	key := harnessThreadKey{Scope: lease.Ref.conversationScope(), UUID: child.UUID}
	if err := insertSpawnedHarnessThread(ctx, conversation, key, session.UUID, harness.ToolCallID(tool.CallID)); err != nil {
		return SessionThread{}, err
	}
	return child, nil
}

func completeHarnessSubagentTx(ctx context.Context, executor yourbatis.Executor, session Session, code CodeSession, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	child, err := harnessSubagentThread(ctx, executor, lease.Ref, row)
	if err != nil || child == nil || row.ParentTurnUUID == nil || row.DelegationToolUUID == nil {
		return nil, errors.Join(err, ErrInvalidState)
	}
	primaryRow, err := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return nil, err
	}
	mapper := NewCloudHarnessMapper(executor)
	childState, report, reason, failed, hitMaxTokens := "failed", "The subagent exhausted its model retries.", "retries_exhausted", true, false
	switch {
	case phase == HarnessModelRejected:
		if err := settleFailedHarnessHistory(ctx, executor, lease.Ref, row); err != nil {
			return nil, err
		}
		childState, report, reason, failed = "completed", "The subagent step was rejected.", "end_turn", true
		if completion != nil && completion.RejectReason != "" {
			report = completion.RejectReason
		}
	case completion == nil:
		if err := settleFailedHarnessHistory(ctx, executor, lease.Ref, row); err != nil {
			return nil, err
		}
	default:
		childState, report, reason, failed = "completed", completion.Message.TextContent("\n"), "end_turn", false
		hitMaxTokens = row.HitMaxTokens || completion.HitMaxTokens
	}
	if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: childState})); err != nil {
		return nil, err
	}
	if err := mapper.RevokeModelLease(ctx, lease); err != nil {
		return nil, err
	}
	if err := NewHarnessTurnMapper(executor).Delete(ctx, lease.Ref); err != nil {
		return nil, err
	}
	parentRef := harnessTurnRef(session, *row.ParentTurnUUID)
	return settleParentDelegationTx(ctx, executor, mapper, session, code, primaryRow.thread(), *child, parentRef, *row.DelegationToolUUID, report, reason, failed, hitMaxTokens, true, time.Now().UTC())
}

func settleParentDelegationTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session Session, code CodeSession, primary, child SessionThread, parentRef HarnessTurnRef, delegationToolUUID, report, reason string, failed, hitMaxTokens, wakeParent bool, at time.Time) ([]SessionEvent, error) {
	parentRow, parentFound, err := mapper.Lock(ctx, parentRef)
	if err != nil {
		return nil, err
	}
	tool, found, err := mapper.FindTool(ctx, parentRef, delegationToolUUID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrInvalidState
	}
	result := harnessSubagentResultText(child.ExternalID, report, hitMaxTokens)
	if reason == HarnessInterrupted {
		result = report
	}
	if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
		Ref: parentRef, ToolUUID: tool.UUID, Text: result, Failed: failed,
	})); err != nil {
		return nil, err
	}
	if wakeParent && parentFound {
		switch parentRow.State {
		case HarnessWaitingSubagent, HarnessWaitingTool:
			parentBatch, err := mapper.ListToolBatch(ctx, parentRef, tool.UUID)
			if err != nil {
				return nil, err
			}
			if _, err := promoteToolBatchFrontierTx(ctx, mapper, parentRef, parentBatch, HarnessMaxParallelToolCalls); err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(parentBatch, func(item harnessToolRow) bool { return item.Result == nil }) {
				if err := wakeParentWaitingSubagentTx(ctx, executor, mapper, parentRef, parentRow, parentBatch, tool.UUID); err != nil {
					return nil, err
				}
			}
		case "running", "pending":
			if parentRow.TaskKind == HarnessToolTask {
				parentBatch, err := mapper.ListToolBatch(ctx, parentRef, tool.UUID)
				if err != nil {
					return nil, err
				}
				if _, err := promoteToolBatchFrontierTx(ctx, mapper, parentRef, parentBatch, HarnessMaxParallelToolCalls); err != nil {
					return nil, err
				}
				if !slices.ContainsFunc(parentBatch, func(item harnessToolRow) bool { return item.Result == nil }) {
					if err := advanceRunningBatchTx(ctx, executor, mapper, parentRef, parentRow, parentBatch, tool.UUID); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	events, err := harnessSubagentReportEvents(code, primary, child, tool, report, result, reason, at)
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events)
	return batch.Events, err
}

func wakeParentWaitingSubagentTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, parentRef HarnessTurnRef, parentRow harnessTurnRow, parentBatch []harnessToolRow, delegationToolUUID string) error {
	if parentRow.CompactAfterTools && parentRow.canAutoCompact() {
		if err := appendToolBatchResultsTx(ctx, executor, harnessRootKey(parentRef), parentRow.UUID, parentBatch); err != nil {
			return err
		}
		return requireHarnessLease(mapper.ResumeWaitingCompaction(ctx, harnessResumeWaitingParams{
			Ref: parentRef, FromState: parentRow.State, ResumeKind: HarnessSubagentResult,
			TaskUUID: delegationToolUUID, InputUUID: delegationToolUUID,
		}))
	}
	return requireHarnessLease(mapper.ResumeWaitingTools(ctx, harnessResumeWaitingParams{
		Ref: parentRef, FromState: parentRow.State, ResumeKind: HarnessSubagentResult,
		TaskUUID: delegationToolUUID, ToolUUID: delegationToolUUID, Kind: HarnessModelTask, InputUUID: delegationToolUUID,
	}))
}

const harnessSubagentMaxTokensNotice = "\n[Subagent reached its max output token limit before finishing; send a follow-up message if needed.]"

func harnessSubagentResultText(threadID, report string, hitMaxTokens bool) string {
	text := "Subagent " + threadID + ":\n" + strings.ReplaceAll(report, "\x00", "")
	suffix := ""
	if hitMaxTokens {
		suffix = harnessSubagentMaxTokensNotice
	}
	if len(text)+len(suffix) <= sessioncontract.HarnessToolResultMaxBytes {
		return text + suffix
	}
	const truncated = "\n[Subagent report truncated]"
	tail := truncated + suffix
	end := sessioncontract.HarnessToolResultMaxBytes - len(tail)
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + tail
}

type harnessThreadMessage struct {
	ID            string              `json:"id"`
	Type          string              `json:"type"`
	ThreadID      string              `json:"session_thread_id"`
	To            string              `json:"to_session_thread_id,omitempty"`
	ToAgentName   string              `json:"to_agent_name,omitempty"`
	From          string              `json:"from_session_thread_id,omitempty"`
	FromAgentName string              `json:"from_agent_name,omitempty"`
	OriginalID    string              `json:"original_event_id,omitempty"`
	Content       []harnessThreadText `json:"content"`
}

type harnessThreadText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func harnessThreadMessages(primary, child SessionThread, id, text string, fromChild bool, at time.Time) ([]SessionEvent, error) {
	primaryName, err := threadAgentName(primary.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	childName, err := threadAgentName(child.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	content := []harnessThreadText{{Type: "text", Text: strings.ReplaceAll(text, "\x00", "")}}
	main := harnessThreadMessage{ID: id, ThreadID: primary.ExternalID, Content: content}
	mirror := harnessThreadMessage{ID: derivedStatusEventID(id, "child"), ThreadID: child.ExternalID, OriginalID: id, Content: content}
	if fromChild {
		main.Type, main.From, main.FromAgentName = "agent.thread_message_received", child.ExternalID, childName
		mirror.Type, mirror.To, mirror.ToAgentName = "agent.thread_message_sent", primary.ExternalID, primaryName
	} else {
		main.Type, main.To, main.ToAgentName = "agent.thread_message_sent", child.ExternalID, childName
		mirror.Type, mirror.From, mirror.FromAgentName = "agent.thread_message_received", primary.ExternalID, primaryName
	}
	parentEvent, err := newHarnessSubagentEvent(main.ID, main.Type, &primary.ExternalID, main, at)
	if err != nil {
		return nil, err
	}
	childEvent, err := newHarnessSubagentEvent(mirror.ID, mirror.Type, &child.ExternalID, mirror, at)
	return []SessionEvent{parentEvent, childEvent}, err
}

func harnessDelegationEvents(primary, child SessionThread, id, prompt string, created bool, at time.Time) ([]SessionEvent, error) {
	var events []SessionEvent
	if created {
		childName, err := threadAgentName(child.AgentSnapshot)
		if err != nil {
			return nil, err
		}
		eventID := derivedStatusEventID(id, "created")
		payload := struct {
			ID            string          `json:"id"`
			Type          string          `json:"type"`
			ThreadID      string          `json:"session_thread_id"`
			AgentName     string          `json:"agent_name,omitempty"`
			ParentID      string          `json:"parent_session_thread_id"`
			WorkflowRunID *string         `json:"workflow_run_id"`
			Agent         json.RawMessage `json:"agent"`
		}{eventID, "session.thread_created", child.ExternalID, childName, primary.ExternalID, nil, child.AgentSnapshot}
		event, err := newHarnessSubagentEvent(eventID, payload.Type, &primary.ExternalID, payload, at)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	running, err := harnessSubagentStatus(child, id, "session.thread_status_running", nil, at)
	if err != nil {
		return nil, err
	}
	messages, err := harnessThreadMessages(primary, child, derivedStatusEventID(id, "delegate"), prompt, false, at)
	return append(append(events, running), messages...), err
}

func harnessSubagentReportEvents(code CodeSession, primary, child SessionThread, tool harnessToolRow, report, result, reason string, at time.Time) ([]SessionEvent, error) {
	var events []SessionEvent
	if reason != HarnessInterrupted {
		messages, err := harnessThreadMessages(primary, child, derivedStatusEventID(tool.UUID, "report"), report, true, at)
		if err != nil {
			return nil, err
		}
		events = append(events, messages...)
	}
	idle, err := harnessSubagentStatus(child, tool.UUID, "session.thread_status_idle", &sessionStopReason{Type: reason}, at)
	if err != nil {
		return nil, err
	}
	publicText := result
	if reason == HarnessInterrupted {
		publicText = harnessInterruptedToolPublicText
	}
	id := derivedStatusEventID(tool.UUID, "tool_result")
	payload := struct {
		ID          string              `json:"id"`
		Type        string              `json:"type"`
		ToolUseID   string              `json:"tool_use_id"`
		Content     []harnessThreadText `json:"content"`
		IsError     bool                `json:"is_error"`
		ProcessedAt time.Time           `json:"processed_at"`
	}{id, "agent.tool_result", maevents.ToolUseEventID(code.ExternalID, tool.CallID, ""), []harnessThreadText{{Type: "text", Text: publicText}}, reason != "end_turn", at}
	event, err := newHarnessSubagentEvent(id, payload.Type, &primary.ExternalID, payload, at)
	return append(events, idle, event), err
}

func harnessSubagentStatus(child SessionThread, id, kind string, reason *sessionStopReason, at time.Time) (SessionEvent, error) {
	eventID := derivedStatusEventID(id, kind)
	event, err := newHarnessSubagentEvent(eventID, kind, nil, sessionStatusPayload{ID: eventID, Type: kind, SessionThreadID: child.ExternalID, StopReason: reason}, at)
	event.StatusThreadID = child.ExternalID
	return event, err
}

func newHarnessSubagentEvent(id, kind string, threadID *string, payload any, at time.Time) (SessionEvent, error) {
	data, err := json.Marshal(payload)
	return SessionEvent{UUID: uuid.NewString(), ExternalID: id, EventType: kind, ThreadExternalID: threadID, Payload: data, CreatedAt: at, ProcessedAt: at}, err
}
