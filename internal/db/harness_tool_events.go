package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const HarnessToolEventKindTerminal = "terminal"

type HarnessToolEventStatus string

const (
	HarnessToolEventReady     HarnessToolEventStatus = "ready"
	HarnessToolEventSettled   HarnessToolEventStatus = "settled"
	HarnessToolEventNeedsWake HarnessToolEventStatus = "needs_wake"
	HarnessToolEventInFlight  HarnessToolEventStatus = "in_flight"
	HarnessToolEventIgnored   HarnessToolEventStatus = "ignored"
)

type HarnessToolEvent struct {
	Kind             string
	Pool             string
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	ThreadUUID       string
	CodeSessionUUID  string
	CallUUID         string
	ToolUUID         string
	ToolName         string
	Attempt          int
	State            string
	ResultBytes      int64
	ResultSHA256     string
	OccurredAt       time.Time
}

type HarnessToolEventInspection struct {
	Status      HarnessToolEventStatus
	Turn        HarnessTurnRef
	TurnNumber  int
	StepNumber  int
	TraceAnchor HarnessTraceAnchor
	Tool        HarnessTool
	Wake        *HarnessWake
}

type HarnessToolEventSettlement struct {
	Status             HarnessToolEventStatus
	Wake               *HarnessWake
	BatchReady         bool
	PromotedExecutions int
	MessageID          string
	Events             []SessionEvent
	TurnNumber         int
	StepNumber         int
	TraceAnchor        HarnessTraceAnchor
	AgentExternalID    string
	AgentVersion       int
	Tool               HarnessTool
}

func (d *DB) ResolveHarnessToolEvent(ctx context.Context, call SandboxToolCall) (HarnessToolEvent, bool, error) {
	if call.OrganizationUUID == "" || call.WorkspaceUUID == "" || call.CodeSessionUUID == "" || call.UUID == "" || call.ExternalID == "" {
		return HarnessToolEvent{}, false, nil
	}
	threadID := call.ThreadID
	if threadID == "" {
		threadID = "root"
	}
	scope, found, err := NewCloudHarnessMapper(d.mapperDB).FindToolEventScope(ctx, call.OrganizationUUID, call.WorkspaceUUID, call.CodeSessionUUID, threadID)
	if err != nil || !found {
		return HarnessToolEvent{}, false, err
	}
	occurredAt := call.UpdatedAt.UTC()
	if call.FinishedAt != nil && !call.FinishedAt.IsZero() {
		occurredAt = call.FinishedAt.UTC()
	}
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	var resultBytes int64
	if call.ResultBytes != nil {
		resultBytes = *call.ResultBytes
	}
	var resultSHA256 string
	if call.ResultSHA256 != nil {
		resultSHA256 = *call.ResultSHA256
	}
	return HarnessToolEvent{
		Kind:             HarnessToolEventKindTerminal,
		Pool:             sessioncontract.HarnessToolPoolSandbox,
		OrganizationUUID: call.OrganizationUUID,
		WorkspaceUUID:    call.WorkspaceUUID,
		SessionUUID:      scope.SessionUUID,
		ThreadUUID:       scope.ThreadUUID,
		CodeSessionUUID:  call.CodeSessionUUID,
		CallUUID:         call.UUID,
		ToolUUID:         call.ExternalID,
		ToolName:         call.ToolName,
		Attempt:          call.Attempt,
		State:            call.State,
		ResultBytes:      resultBytes,
		ResultSHA256:     resultSHA256,
		OccurredAt:       occurredAt,
	}, true, nil
}

func (d *DB) GetSandboxToolCallByUUID(ctx context.Context, organizationUUID, workspaceUUID, callUUID string) (SandboxToolCall, error) {
	row, found, err := NewSandboxToolCallMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID, callUUID)
	if err != nil {
		return SandboxToolCall{}, err
	}
	if !found {
		return SandboxToolCall{}, ErrNotFound
	}
	return row.model(), nil
}

func (d *DB) GetScopedCodeSessionByUUID(ctx context.Context, organizationUUID, workspaceUUID, codeSessionUUID string) (CodeSession, bool, error) {
	row, found, err := NewCodeSessionMapper(d.mapperDB).FindScopedByUUID(ctx, organizationUUID, workspaceUUID, codeSessionUUID)
	if err != nil || !found {
		return CodeSession{}, false, err
	}
	return row.session(), true, nil
}

func (d *DB) InspectHarnessToolEvent(ctx context.Context, event HarnessToolEvent) (HarnessToolEventInspection, error) {
	scope := HarnessTurnRef{
		OrganizationUUID: event.OrganizationUUID,
		WorkspaceUUID:    event.WorkspaceUUID,
		SessionUUID:      event.SessionUUID,
		ThreadUUID:       event.ThreadUUID,
	}.normalized()
	joined, found, err := NewCloudHarnessMapper(d.mapperDB).FindToolEventTurnAndTool(ctx, scope, event.ToolUUID)
	if err != nil {
		return HarnessToolEventInspection{}, err
	}
	ignored := HarnessToolEventInspection{Status: HarnessToolEventIgnored}
	if !found || (scope.UUID != "" && scope.UUID != joined.UUID) || joined.ToolRowUUID == nil {
		return ignored, nil
	}
	switch joined.State {
	case HarnessWaitingTool, "running", "pending", HarnessWaitingSubagent:
	default:
		return ignored, nil
	}
	turnRow := joined.turnRow()
	toolRow := joined.toolRow()
	ref := turnRow.reference(scope)
	status, wake := classifyHarnessToolEvent(turnRow, ref, toolRow)
	if status != HarnessToolEventReady {
		return HarnessToolEventInspection{Status: status, Turn: ref, Wake: wake}, nil
	}
	return HarnessToolEventInspection{
		Status: status, Turn: ref, Tool: toolRow.tool(),
		TurnNumber: turnRow.TurnNumber, StepNumber: turnRow.StepNumber, TraceAnchor: turnRow.traceAnchor(),
	}, nil
}

func (r harnessToolEventTurnRow) turnRow() harnessTurnRow {
	return harnessTurnRow{
		UUID:             r.UUID,
		SessionUUID:      r.SessionUUID,
		ThreadUUID:       r.ThreadUUID,
		State:            r.State,
		TurnNumber:       r.TurnNumber,
		StepNumber:       r.StepNumber,
		TaskUUID:         r.TaskUUID,
		ToolUUID:         r.ToolUUID,
		TaskKind:         r.TaskKind,
		ResumeInputUUID:  r.ResumeInputUUID,
		ResumeInputKind:  r.ResumeInputKind,
		WakePending:      r.WakePending,
		TraceID:          r.TraceID,
		TurnSpanID:       r.TurnSpanID,
		ParentSpanID:     r.ParentSpanID,
		TraceState:       r.TraceState,
		TraceSampled:     r.TraceSampled,
		TurnStartedAt:    r.TurnStartedAt,
		SegmentStartedAt: r.SegmentStartedAt,
	}
}

func (r harnessToolEventTurnRow) toolRow() harnessToolRow {
	var row harnessToolRow
	if r.ToolRowUUID != nil {
		row.UUID = *r.ToolRowUUID
	}
	if r.MessageID != nil {
		row.MessageID = *r.MessageID
	}
	if r.CallIndex != nil {
		row.CallIndex = *r.CallIndex
	}
	if r.CallID != nil {
		row.CallID = *r.CallID
	}
	if r.Name != nil {
		row.Name = *r.Name
	}
	row.Arguments = r.Arguments
	if r.ApprovalRequired != nil {
		row.ApprovalRequired = *r.ApprovalRequired
	}
	if r.Decision != nil {
		row.Decision = *r.Decision
	}
	if r.DenyMessage != nil {
		row.DenyMessage = *r.DenyMessage
	}
	row.Result = r.Result
	row.ResultMedia = r.ResultMedia
	if r.Failed != nil {
		row.Failed = *r.Failed
	}
	row.SubagentThreadUUID = r.SubagentThreadUUID
	if r.Pool != nil {
		row.Pool = *r.Pool
	}
	if r.ConcurrencySafe != nil {
		row.ConcurrencySafe = *r.ConcurrencySafe
	}
	if r.DispatchState != nil {
		row.DispatchState = *r.DispatchState
	}
	row.DispatchedAt = r.DispatchedAt
	if r.CreatedAt != nil {
		row.CreatedAt = *r.CreatedAt
	}
	row.SandboxCallUUID = r.SandboxCallUUID
	return row
}

func (d *DB) SettleWaitingHarnessTool(ctx context.Context, sessionID string, ref HarnessTurnRef, toolUUID string, result sessioncontract.HarnessToolResult, events []SessionEvent) (HarnessToolEventSettlement, error) {
	ref = ref.normalized()
	needsWorkerLock := sessionHistoryNeedsWorkerLock(sessioncontract.CloudHarnessRuntime, events)
	var settlement HarnessToolEventSettlement
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var (
			session Session
			err     error
		)
		if needsWorkerLock {
			session, err = lockSessionForEvents(ctx, NewSessionMapper(executor), ref.WorkspaceUUID, sessionID)
		} else {
			var found bool
			var row sessionRow
			row, found, err = NewSessionMapper(executor).FindRawByExternalID(ctx, ref.WorkspaceUUID, sessionID)
			if err == nil && !found {
				err = ErrNotFound
			}
			if err == nil {
				session = row.session()
			}
		}
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, ref) {
			settlement = HarnessToolEventSettlement{Status: HarnessToolEventIgnored}
			return nil
		}
		if needsWorkerLock {
			if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
				return err
			}
		}
		mapper := NewCloudHarnessMapper(executor)
		row, found, err := mapper.LockCurrentTurn(ctx, ref)
		if err != nil {
			return err
		}
		var (
			inspection HarnessToolEventInspection
			batch      []harnessToolRow
			toolIdx    int
		)
		inspection, batch, toolIdx, err = inspectHarnessEventToolBatch(ctx, mapper, row, found, ref, toolUUID)
		if err != nil {
			return err
		}
		if inspection.Status != HarnessToolEventReady {
			settlement = HarnessToolEventSettlement{Status: inspection.Status, Wake: inspection.Wake}
			return nil
		}
		turnRef := inspection.Turn
		mediaJSON, err := encodeHarnessToolMedia(result.Media)
		if err != nil {
			return err
		}
		rows, err := mapper.FinishTool(ctx, harnessToolResultParams{
			Ref: turnRef, ToolUUID: toolUUID, Text: result.Text, Media: mediaJSON, Failed: result.Failed,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			settlement = HarnessToolEventSettlement{Status: HarnessToolEventIgnored}
			return nil
		}
		resultText := result.Text
		batch[toolIdx].Result = &resultText
		batch[toolIdx].ResultMedia = mediaJSON
		batch[toolIdx].Failed = result.Failed
		batch[toolIdx].DispatchState = HarnessToolDispatchCompleted
		promoted, err := promoteToolBatchFrontierTx(ctx, mapper, turnRef, batch, HarnessMaxParallelToolCalls)
		if err != nil {
			return err
		}
		nextWake, batchReady, err := advanceToolEventBatchTx(ctx, executor, mapper, turnRef, row, batch, toolUUID)
		if err != nil {
			return err
		}
		if err := clampHarnessSettledEventTimesTx(ctx, executor, session, events); err != nil {
			return err
		}
		stored, err := insertSessionHistoryTx(ctx, executor, &session, events, d.RuntimeUSDPerHour())
		if err != nil {
			return err
		}
		settlement = HarnessToolEventSettlement{
			Status:             HarnessToolEventSettled,
			Wake:               nextWake,
			BatchReady:         batchReady,
			PromotedExecutions: promoted,
			MessageID:          inspection.Tool.MessageID,
			Events:             stored.Events,
			TurnNumber:         row.TurnNumber,
			StepNumber:         row.StepNumber,
			TraceAnchor:        row.traceAnchor(),
			AgentExternalID:    session.AgentExternalID,
			AgentVersion:       session.AgentVersion,
			Tool:               inspection.Tool,
		}
		return nil
	})
	return settlement, err
}

func inspectHarnessEventToolBatch(ctx context.Context, mapper CloudHarnessMapper, row harnessTurnRow, found bool, scope HarnessTurnRef, toolUUID string) (HarnessToolEventInspection, []harnessToolRow, int, error) {
	ignored := HarnessToolEventInspection{Status: HarnessToolEventIgnored}
	if !found || (scope.UUID != "" && scope.UUID != row.UUID) {
		return ignored, nil, -1, nil
	}
	switch row.State {
	case HarnessWaitingTool, "running", "pending", HarnessWaitingSubagent:
	default:
		return ignored, nil, -1, nil
	}
	ref := row.reference(scope)
	batch, err := loadHarnessToolBatch(ctx, mapper, ref, toolUUID)
	if errors.Is(err, ErrInvalidState) {
		return ignored, nil, -1, nil
	}
	if err != nil {
		return ignored, nil, -1, err
	}
	toolIdx := -1
	for i := range batch {
		if batch[i].UUID == toolUUID {
			toolIdx = i
			break
		}
	}
	if toolIdx < 0 {
		return ignored, nil, -1, nil
	}
	tool := batch[toolIdx]
	status, wake := classifyHarnessToolEvent(row, ref, tool)
	if status != HarnessToolEventReady {
		return HarnessToolEventInspection{Status: status, Turn: ref, Wake: wake}, batch, toolIdx, nil
	}
	return HarnessToolEventInspection{
		Status: status, Turn: ref, Tool: tool.tool(),
		TurnNumber: row.TurnNumber, StepNumber: row.StepNumber, TraceAnchor: row.traceAnchor(),
	}, batch, toolIdx, nil
}

func classifyHarnessToolEvent(row harnessTurnRow, ref HarnessTurnRef, tool harnessToolRow) (HarnessToolEventStatus, *HarnessWake) {
	switch tool.DispatchState {
	case HarnessToolDispatchCancelled, HarnessToolDispatchPendingApproval, HarnessToolDispatchStaged:
		return HarnessToolEventIgnored, nil
	}
	if tool.Result != nil {
		if row.State == "pending" && row.WakePending && row.ResumeInputKind == HarnessToolResult &&
			row.ResumeInputUUID != nil && *row.ResumeInputUUID != "" {
			return HarnessToolEventNeedsWake, &HarnessWake{Turn: ref, InputUUID: *row.ResumeInputUUID, Kind: HarnessToolResult}
		}
		return HarnessToolEventIgnored, nil
	}
	if row.State == "running" && tool.Pool == "" {
		return HarnessToolEventInFlight, nil
	}
	return HarnessToolEventReady, nil
}

func advanceToolEventBatchTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turnRef HarnessTurnRef, row harnessTurnRow, batch []harnessToolRow, toolUUID string) (*HarnessWake, bool, error) {
	decision, err := reduceHarnessTurn(row.turnState(true), harness.ToolBatchEvent{
		Trigger:        harness.ToolBatchTriggerAsyncEvent,
		Items:          harnessToolBatchItems(batch),
		FallbackToolID: toolUUID,
	})
	if err != nil {
		return nil, false, err
	}
	switch decision.Action {
	case harness.TurnActionNoop:
		return nil, false, nil
	case harness.TurnActionWaitSubagent:
		if err := requireHarnessLease(mapper.ParkWaitingSubagent(ctx, harnessResumeWaitingParams{
			Ref: turnRef, FromState: row.State, ResumeKind: HarnessToolResult,
			TaskUUID: decision.NextToolID, ToolUUID: decision.NextToolID, Kind: string(decision.NextTaskKind), InputUUID: toolUUID,
		})); err != nil {
			return nil, false, err
		}
		return nil, decision.BatchReady, nil
	default:
		switch decision.Advance {
		case harness.AdvanceInPlace:
			if err := applyInPlaceToolBatchDecisionTx(ctx, executor, mapper, turnRef, row, batch, decision); err != nil {
				return nil, false, err
			}
			return nil, decision.BatchReady, nil
		case harness.AdvanceWithWake:
			taskUUID := uuid.NewString()
			if decision.Action == harness.TurnActionResumeTool {
				taskUUID = decision.NextToolID
			}
			wakeUUID := uuid.NewString()
			if err := applyWaitingToolBatchDecisionTx(ctx, executor, mapper, turnRef, row, batch, decision, HarnessToolResult, taskUUID, wakeUUID); err != nil {
				return nil, false, err
			}
			return &HarnessWake{Turn: turnRef, InputUUID: wakeUUID, Kind: HarnessToolResult}, false, nil
		default:
			return nil, false, ErrInvalidState
		}
	}
}

func clampHarnessSettledEventTimesTx(ctx context.Context, executor yourbatis.Executor, session Session, events []SessionEvent) error {
	if len(events) == 0 {
		return nil
	}
	latest, found, err := NewSessionEventMapper(executor).FindLatestProcessedAt(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return err
	}
	floor := time.Now().UTC().Truncate(time.Microsecond)
	if found && latest.ProcessedAt != nil && floor.Before(*latest.ProcessedAt) {
		floor = latest.ProcessedAt.UTC().Truncate(time.Microsecond)
	}
	for i := range events {
		if !events[i].ProcessedAt.IsZero() && events[i].ProcessedAt.Before(floor) {
			events[i].ProcessedAt = floor
			events[i].CreatedAt = floor
		}
	}
	return nil
}
