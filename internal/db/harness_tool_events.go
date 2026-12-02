package db

import (
	"context"
	"time"

	"github.com/google/uuid"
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
	Status HarnessToolEventStatus
	Turn   HarnessTurnRef
	Tool   HarnessTool
	Wake   *HarnessWake
}

type HarnessToolEventSettlement struct {
	Status HarnessToolEventStatus
	Wake   *HarnessWake
	Events []SessionEvent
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
	mapper := NewCloudHarnessMapper(d.mapperDB)
	row, found, err := mapper.FindCurrentTurn(ctx, scope)
	if err != nil {
		return HarnessToolEventInspection{}, err
	}
	status, turnRef, wake := classifyHarnessToolTurn(row, found, scope, event.ToolUUID)
	if status != HarnessToolEventReady {
		return HarnessToolEventInspection{Status: status, Turn: turnRef, Wake: wake}, nil
	}
	toolRow, toolFound, err := mapper.FindTool(ctx, turnRef, event.ToolUUID)
	if err != nil {
		return HarnessToolEventInspection{}, err
	}
	if !toolFound || toolRow.Result != nil {
		return HarnessToolEventInspection{Status: HarnessToolEventIgnored}, nil
	}
	return HarnessToolEventInspection{Status: HarnessToolEventReady, Turn: turnRef, Tool: toolRow.tool()}, nil
}

func (d *DB) SettleWaitingHarnessTool(ctx context.Context, sessionID string, ref HarnessTurnRef, toolUUID string, result sessioncontract.HarnessToolResult, events []SessionEvent) (HarnessToolEventSettlement, error) {
	ref = ref.normalized()
	var settlement HarnessToolEventSettlement
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), ref.WorkspaceUUID, sessionID)
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, ref) {
			settlement = HarnessToolEventSettlement{Status: HarnessToolEventIgnored}
			return nil
		}
		if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
			return err
		}
		mapper := NewCloudHarnessMapper(executor)
		row, found, err := mapper.LockCurrentTurn(ctx, ref)
		if err != nil {
			return err
		}
		status, turnRef, wake := classifyHarnessToolTurn(row, found, ref, toolUUID)
		if status != HarnessToolEventReady || (ref.UUID != "" && turnRef.UUID != ref.UUID) {
			settlement = HarnessToolEventSettlement{Status: status, Wake: wake}
			return nil
		}
		rows, err := mapper.FinishTool(ctx, harnessToolResultParams{
			Ref: turnRef, ToolUUID: toolUUID, Text: result.Text, Failed: result.Failed,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			settlement = HarnessToolEventSettlement{Status: HarnessToolEventIgnored}
			return nil
		}
		batch, err := mapper.ListToolBatch(ctx, turnRef, toolUUID)
		if err != nil {
			return err
		}
		nextWake, err := advanceWaitingHarnessToolTx(ctx, executor, mapper, turnRef, row, batch, toolUUID)
		if err != nil {
			return err
		}
		stored, err := insertSessionHistoryTx(ctx, executor, session, events)
		if err != nil {
			return err
		}
		settlement = HarnessToolEventSettlement{
			Status: HarnessToolEventSettled,
			Wake:   nextWake,
			Events: stored.Events,
		}
		return nil
	})
	return settlement, err
}

func classifyHarnessToolTurn(row harnessTurnRow, found bool, scope HarnessTurnRef, toolUUID string) (HarnessToolEventStatus, HarnessTurnRef, *HarnessWake) {
	if !found {
		return HarnessToolEventIgnored, HarnessTurnRef{}, nil
	}
	turnRef := row.reference(scope)
	if row.State == "running" && row.TaskKind == HarnessToolTask && row.ToolUUID != nil && *row.ToolUUID == toolUUID {
		return HarnessToolEventInFlight, turnRef, nil
	}
	if row.State == "pending" && row.WakePending && row.ResumeInputKind == HarnessToolResult &&
		row.ResumeInputUUID != nil && *row.ResumeInputUUID == toolUUID {
		return HarnessToolEventNeedsWake, turnRef, &HarnessWake{Turn: turnRef, InputUUID: toolUUID, Kind: HarnessToolResult}
	}
	if row.State == HarnessWaitingTool && row.ResumeInputKind == HarnessToolResult &&
		row.ResumeInputUUID != nil && *row.ResumeInputUUID == toolUUID &&
		row.ToolUUID != nil && *row.ToolUUID == toolUUID {
		return HarnessToolEventReady, turnRef, nil
	}
	return HarnessToolEventIgnored, turnRef, nil
}

func advanceWaitingHarnessToolTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turnRef HarnessTurnRef, row harnessTurnRow, batch []harnessToolRow, toolUUID string) (*HarnessWake, error) {
	nextTaskUUID, nextToolUUID, nextKind, nextState := nextBatchTask(batch, toolUUID)
	if nextKind == HarnessModelTask && row.CompactAfterTools && row.canAutoCompact() {
		if err := appendToolBatchResultsTx(ctx, executor, row.historyKey(turnRef), row.UUID, batch); err != nil {
			return nil, err
		}
		if err := requireHarnessLease(mapper.ResumeWaitingCompaction(ctx, harnessResumeWaitingParams{
			Ref: turnRef, FromState: HarnessWaitingTool, ResumeKind: HarnessToolResult,
			TaskUUID: uuid.NewString(), InputUUID: toolUUID,
		})); err != nil {
			return nil, err
		}
		return &HarnessWake{Turn: turnRef, InputUUID: toolUUID, Kind: HarnessToolResult}, nil
	}
	if nextState == HarnessWaitingSubagent {
		if err := requireHarnessLease(mapper.ParkWaitingSubagent(ctx, harnessResumeWaitingParams{
			Ref: turnRef, FromState: HarnessWaitingTool, ResumeKind: HarnessToolResult,
			TaskUUID: nextTaskUUID, ToolUUID: nextToolUUID, Kind: nextKind, InputUUID: toolUUID,
		})); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := requireHarnessLease(mapper.ResumeWaitingTools(ctx, harnessResumeWaitingParams{
		Ref: turnRef, FromState: HarnessWaitingTool, ResumeKind: HarnessToolResult,
		TaskUUID: nextTaskUUID, ToolUUID: nextToolUUID, Kind: nextKind, InputUUID: toolUUID,
	})); err != nil {
		return nil, err
	}
	return &HarnessWake{Turn: turnRef, InputUUID: toolUUID, Kind: HarnessToolResult}, nil
}
