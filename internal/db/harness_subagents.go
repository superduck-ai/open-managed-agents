package db

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
	"github.com/superduck-ai/yourbatis"
	"math/big"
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
	delegation.Prompt = strings.ReplaceAll(delegation.Prompt, "\x00", "")
	if delegation.Prompt == "" || len(delegation.Prompt) > sessioncontract.HarnessInputMaxBytes {
		return nil, ErrInvalidState
	}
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
		events, err = startHarnessSubagentTx(ctx, executor, session, lease, row, tool, delegation, d.RuntimeUSDPerHour())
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
		events, signal, err = interruptHarnessChildTx(ctx, executor, session, primary, child, nil, false, time.Now().UTC(), d.RuntimeUSDPerHour())
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return events, signal, nil
}

func startHarnessSubagentTx(ctx context.Context, executor yourbatis.Executor, session Session, lease HarnessTurnLease, row harnessTurnRow, tool HarnessTool, delegation HarnessDelegation, usdPerHour *big.Rat) ([]SessionEvent, error) {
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
	if err := insertHarnessTurnCheckedTx(ctx, NewHarnessTurnMapper(executor), harnessTurnInsertParams{
		Ref:                childRef,
		ParentTurnUUID:     &lease.Ref.UUID,
		DelegationToolUUID: &tool.UUID,
		InputMessage:       string(raw),
		CreatedAt:          now,
	}); err != nil {
		return nil, err
	}
	toolBatch, err := loadHarnessToolBatch(ctx, cloudMapper, lease.Ref, tool.UUID)
	if err != nil {
		return nil, err
	}
	if tool.CallIndex < 0 || tool.CallIndex >= len(toolBatch) {
		return nil, ErrInvalidState
	}
	stored := toolBatch[tool.CallIndex]
	if stored.UUID != tool.UUID || stored.CallID != tool.CallID || stored.Name != tool.Name || stored.SubagentThreadUUID == nil || *stored.SubagentThreadUUID != child.UUID {
		return nil, ErrInvalidState
	}
	if err := finishToolBatchTx(ctx, executor, cloudMapper, lease, row, toolBatch, tool.UUID); err != nil {
		return nil, err
	}
	events, err := harnessDelegationEvents(primary, child, tool.UUID, delegation.Prompt, delegation.ThreadID == "", now)
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, &session, events, usdPerHour)
	return batch.Events, err
}

func (r harnessTurnRow) validDelegation() bool {
	return r.isChild() && r.ThreadUUID != "" && r.SessionUUID != "" && r.UUID != "" && r.InputEventUUID == r.UUID && r.ParentTurnUUID != nil && *r.ParentTurnUUID != "" && r.DelegationToolUUID != nil && *r.DelegationToolUUID == r.UUID
}

func claimDelegation(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow) (string, string, error) {
	if !row.isChild() {
		return "", "", nil
	}
	if !row.validDelegation() {
		return "", "", ErrInvalidState
	}
	if row.TaskKind != "" && row.TaskKind != HarnessCompactionContinueTask {
		return *row.ParentTurnUUID, "", nil
	}
	prompt, err := loadHarnessDelegationPrompt(ctx, executor, ref, row)
	return *row.ParentTurnUUID, prompt, err
}

func loadHarnessDelegationPrompt(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, turn harnessTurnRow) (string, error) {
	queued, found, err := NewHarnessTurnMapper(executor).Find(ctx, ref)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrInvalidState
	}
	return delegationPrompt(queued, turn)
}

func delegationPrompt(queued harnessSessionTurnRow, turn harnessTurnRow) (string, error) {
	if !turn.validDelegation() {
		return "", ErrInvalidState
	}
	if queued.State != harnessTurnClaimed || queued.SessionUUID != turn.SessionUUID || queued.ThreadUUID != turn.ThreadUUID || queued.TurnUUID != turn.UUID {
		return "", ErrInvalidState
	}
	if queued.DelegationToolUUID == nil || *queued.DelegationToolUUID != turn.UUID || queued.ParentTurnUUID == nil || *queued.ParentTurnUUID != *turn.ParentTurnUUID {
		return "", ErrInvalidState
	}
	var message HarnessTurnMessage
	if err := json.Unmarshal(queued.InputMessage, &message); err != nil {
		return "", err
	}
	if message.Text == "" || len(message.Blocks) != 0 || message.PayloadBlobUUID != nil {
		return "", ErrInvalidState
	}
	return message.Text, nil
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

func completeHarnessSubagentTx(ctx context.Context, executor yourbatis.Executor, session *Session, code CodeSession, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, completion *HarnessModelCompletion, usdPerHour *big.Rat) ([]SessionEvent, error) {
	child, err := harnessSubagentThread(ctx, executor, lease.Ref, row)
	if err != nil || child == nil || !row.validDelegation() {
		return nil, errors.Join(err, ErrInvalidState)
	}
	primaryRow, err := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return nil, err
	}
	mapper := NewCloudHarnessMapper(executor)
	childState := "completed"
	var report sessioncontract.SubagentReport
	if phase == HarnessModelRejected || completion == nil {
		if err := settleFailedHarnessHistory(ctx, executor, lease.Ref, row); err != nil {
			return nil, err
		}
	}
	switch {
	case phase == HarnessModelRejected:
		var reason string
		if completion != nil {
			reason = completion.RejectReason
		}
		report = sessioncontract.RejectedSubagent(child.ExternalID, reason)
	case completion == nil:
		childState = "failed"
		report = sessioncontract.ExhaustedSubagent(child.ExternalID)
	default:
		report = sessioncontract.CompletedSubagent(child.ExternalID, completion.Message.TextContent("\n"), row.HitMaxTokens || completion.HitMaxTokens)
	}
	if err := finishHarnessModelTx(ctx, mapper, lease, phase, childState); err != nil {
		return nil, err
	}
	if err := NewHarnessTurnMapper(executor).Delete(ctx, lease.Ref); err != nil {
		return nil, err
	}
	parentRef := harnessTurnRef(*session, *row.ParentTurnUUID)
	return settleParentDelegationTx(ctx, executor, mapper, session, code, primaryRow.thread(), *child, nil, parentRef, *row.DelegationToolUUID, report, true, time.Now().UTC(), usdPerHour)
}

func settleParentDelegationTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session *Session, code CodeSession, primary, child SessionThread, worker *codeSessionInputStateRow, parentRef HarnessTurnRef, delegationToolUUID string, report sessioncontract.SubagentReport, wakeParent bool, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	parentRow, parentFound, err := mapper.Lock(ctx, parentRef)
	if err != nil {
		return nil, err
	}
	tool, found, err := mapper.FinishDelegation(ctx, harnessToolResultParams{
		Ref: parentRef, ToolUUID: delegationToolUUID, Text: report.ModelResult, Failed: report.Failed,
	}, child.UUID)
	if err != nil {
		return nil, err
	}
	if !found || !matchesParentDelegation(primary, child, tool, delegationToolUUID) {
		return nil, ErrInvalidState
	}
	if wakeParent && parentFound {
		switch parentRow.State {
		case HarnessWaitingSubagent, HarnessWaitingTool, "running", "pending":
			if (parentRow.State == "running" || parentRow.State == "pending") && parentRow.TaskKind != HarnessToolTask {
				break
			}
			parentBatch, err := loadHarnessToolBatch(ctx, mapper, parentRef, tool.UUID)
			if err != nil {
				return nil, err
			}
			if _, err := promoteToolBatchFrontierTx(ctx, mapper, parentRef, parentBatch, HarnessMaxParallelToolCalls); err != nil {
				return nil, err
			}
			decision, err := reduceHarnessTurn(parentRow.turnState(true), harness.ToolBatchEvent{
				Trigger:        harness.ToolBatchTriggerSubagentSettled,
				Items:          harnessToolBatchItems(parentBatch),
				FallbackToolID: tool.UUID,
			})
			if err != nil {
				return nil, err
			}
			switch decision.Advance {
			case harness.AdvanceInPlace:
				if err := applyInPlaceToolBatchDecisionTx(ctx, executor, mapper, parentRef, parentRow, parentBatch, decision); err != nil {
					return nil, err
				}
			case harness.AdvanceWithWake:
				if err := applyWaitingToolBatchDecisionTx(ctx, executor, mapper, parentRef, parentRow, parentBatch, decision, HarnessSubagentResult, tool.UUID, tool.UUID); err != nil {
					return nil, err
				}
			}
		}
	}
	events, err := harnessSubagentReportEvents(code, primary, child, tool, report, at)
	if err != nil {
		return nil, err
	}
	if worker != nil {
		batch, err := insertSessionHistoryWithStateTx(ctx, executor, session, &primary, worker, &child, events, usdPerHour)
		return batch.Events, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events, usdPerHour)
	return batch.Events, err
}

func matchesParentDelegation(primary, child SessionThread, tool harnessToolRow, delegationID string) bool {
	if primary.UUID == "" || child.UUID == "" || primary.UUID == child.UUID || primary.SessionUUID == "" || primary.SessionUUID != child.SessionUUID || child.ParentThreadUUID == nil || *child.ParentThreadUUID != primary.UUID {
		return false
	}
	return delegationID != "" && tool.UUID == delegationID && tool.CallID != "" && tool.SubagentThreadUUID != nil && *tool.SubagentThreadUUID == child.UUID && tool.Result == nil
}

type harnessThreadText = maevents.ThreadText

func harnessThreadMessages(primary, child SessionThread, id, text string, fromChild bool, at time.Time) ([]SessionEvent, error) {
	primaryName, err := threadAgentName(primary.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	childName, err := threadAgentName(child.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	if id == "" || primary.ExternalID == "" || child.ExternalID == "" || primary.ExternalID == child.ExternalID {
		return nil, ErrInvalidState
	}
	main, mirror := maevents.ThreadMessagePair(maevents.ThreadEndpoint{ID: primary.ExternalID, Name: primaryName}, maevents.ThreadEndpoint{ID: child.ExternalID, Name: childName}, id, derivedStatusEventID(id, "child"), text, fromChild)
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

func harnessSubagentReportEvents(code CodeSession, primary, child SessionThread, tool harnessToolRow, report sessioncontract.SubagentReport, at time.Time) ([]SessionEvent, error) {
	var events []SessionEvent
	if report.StopReason != HarnessInterrupted {
		messages, err := harnessThreadMessages(primary, child, derivedStatusEventID(tool.UUID, "report"), report.Text, true, at)
		if err != nil {
			return nil, err
		}
		events = append(events, messages...)
	}
	idle, err := harnessSubagentStatus(child, tool.UUID, "session.thread_status_idle", &sessionStopReason{Type: report.StopReason}, at)
	if err != nil {
		return nil, err
	}
	id := derivedStatusEventID(tool.UUID, "tool_result")
	payload := maevents.NewToolResultEvent(id, maevents.ToolUseEventID(code.ExternalID, tool.CallID, ""), tool.Name, sessioncontract.HarnessToolResult{Text: report.PublicResult, Failed: report.Failed})
	payload.ProcessedAt = at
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
