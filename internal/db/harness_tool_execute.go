package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const (
	HarnessToolDispatchPendingApproval = "pending_approval"
	HarnessToolDispatchStaged          = "staged"
	HarnessToolDispatchQueued          = "queued"
	HarnessToolDispatchWaitingSandbox  = "waiting_sandbox"
	HarnessToolDispatchDispatched      = "dispatched"
	HarnessToolDispatchCompleted       = "completed"
	HarnessToolDispatchCancelled       = "cancelled"
	HarnessMaxParallelToolCalls        = 10
)

type HarnessToolExecution struct {
	Turn                       HarnessTurnRef
	SessionExternalID          string
	ThreadExternalID           string
	CodeSessionUUID            string
	CodeSessionExternalID      string
	MessageID                  string
	ToolUUID                   string
	CallID                     string
	ToolName                   string
	Arguments                  json.RawMessage
	Decision                   string
	Pool                       string
	DispatchState              string
	DispatchAttempt            int
	SandboxProvisionGeneration int64
	TurnState                  string
	WorkerEpoch                int64
	TraceAnchor                HarnessTraceAnchor
}

type HarnessToolExecutionStatus string

const (
	HarnessToolExecutionReady   HarnessToolExecutionStatus = "ready"
	HarnessToolExecutionIgnored HarnessToolExecutionStatus = "ignored"
)

type HarnessToolExecutionInspection struct {
	Status      HarnessToolExecutionStatus
	Execution   HarnessToolExecution
	CodeSession CodeSession
}

type HarnessToolDispatchResult struct {
	Status HarnessToolExecutionStatus
	Call   SandboxToolCall
}

func (r harnessToolExecutionRow) execution() HarnessToolExecution {
	threadExternalID := ""
	if r.ThreadExternalID != nil {
		threadExternalID = *r.ThreadExternalID
	}
	return HarnessToolExecution{
		Turn: HarnessTurnRef{
			UUID:             r.ExecutionTurnUUID,
			OrganizationUUID: r.OrganizationUUID,
			WorkspaceUUID:    r.WorkspaceUUID,
			SessionUUID:      r.SessionUUID,
			ThreadUUID:       r.ThreadUUID,
		},
		SessionExternalID:          r.SessionExternalID,
		ThreadExternalID:           threadExternalID,
		CodeSessionUUID:            r.CodeSessionUUID,
		CodeSessionExternalID:      r.CodeSessionExternalID,
		MessageID:                  r.MessageID,
		ToolUUID:                   r.ToolUUID,
		CallID:                     r.CallID,
		ToolName:                   r.ToolName,
		Arguments:                  r.Arguments,
		Decision:                   r.Decision,
		Pool:                       r.Pool,
		DispatchState:              r.DispatchState,
		DispatchAttempt:            r.DispatchAttempt,
		SandboxProvisionGeneration: r.SandboxProvisionGeneration,
		TurnState:                  r.TurnState,
		WorkerEpoch:                r.WorkerEpoch,
		TraceAnchor: HarnessTraceAnchor{
			TraceID:          r.TraceID,
			TurnSpanID:       r.TurnSpanID,
			ParentSpanID:     r.ParentSpanID,
			TraceState:       r.TraceState,
			Sampled:          r.TraceSampled,
			TurnStartedAt:    r.TurnStartedAt,
			SegmentStartedAt: r.SegmentStartedAt,
		},
	}
}

func (e HarnessToolExecution) SandboxThreadID() string {
	if e.ThreadExternalID != "" {
		return e.ThreadExternalID
	}
	return "root"
}

func (d *DB) ListDispatchableHarnessToolExecutions(ctx context.Context, limit int) ([]HarnessToolExecution, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListDispatchableToolExecutions(ctx, limit)
	if err != nil {
		return nil, err
	}
	items := make([]HarnessToolExecution, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.execution())
	}
	return items, nil
}

func (d *DB) LatestSandboxToolExecutionBySessionExternalID(ctx context.Context, sessionExternalID, callID string) (HarnessToolExecution, bool, error) {
	row, found, err := NewCloudHarnessMapper(d.mapperDB).FindLatestSandboxToolExecutionBySessionExternalID(ctx, sessionExternalID, callID)
	if err != nil || !found {
		return HarnessToolExecution{}, false, err
	}
	return row.execution(), true, nil
}

func (d *DB) MarkHarnessToolExecutionPublished(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int) error {
	return NewCloudHarnessMapper(d.mapperDB).MarkToolExecutionPublished(ctx, ref.normalized(), toolUUID, dispatchAttempt)
}

func (d *DB) MarkHarnessToolExecutionsPublishedBatch(ctx context.Context, items []HarnessToolExecution) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return d.MarkHarnessToolExecutionPublished(ctx, items[0].Turn, items[0].ToolUUID, items[0].DispatchAttempt)
	}
	params := harnessToolExecutionBatchParams{
		SessionUUIDs: make([]string, 0, len(items)),
		ThreadUUIDs:  make([]string, 0, len(items)),
		TurnUUIDs:    make([]string, 0, len(items)),
		ToolUUIDs:    make([]string, 0, len(items)),
		Attempts:     make([]int32, 0, len(items)),
	}
	for _, item := range items {
		ref := item.Turn.normalized()
		params.SessionUUIDs = append(params.SessionUUIDs, ref.SessionUUID)
		params.ThreadUUIDs = append(params.ThreadUUIDs, ref.ThreadUUID)
		params.TurnUUIDs = append(params.TurnUUIDs, ref.UUID)
		params.ToolUUIDs = append(params.ToolUUIDs, item.ToolUUID)
		params.Attempts = append(params.Attempts, int32(item.DispatchAttempt))
	}
	return NewCloudHarnessMapper(d.mapperDB).MarkToolExecutionsPublishedBatch(ctx, params)
}

func harnessToolExecutionTurnActive(state string) bool {
	return state == "pending" || state == "running" || state == HarnessWaitingTool
}

func (d *DB) InspectHarnessToolExecution(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int) (HarnessToolExecutionInspection, error) {
	ref = ref.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).FindToolExecution(ctx, ref, toolUUID)
	if err != nil {
		return HarnessToolExecutionInspection{}, err
	}
	if !found || row.Result != nil || row.DispatchState != HarnessToolDispatchQueued || row.DispatchAttempt != dispatchAttempt {
		return HarnessToolExecutionInspection{Status: HarnessToolExecutionIgnored}, nil
	}
	if !harnessToolExecutionTurnActive(row.TurnState) {
		return HarnessToolExecutionInspection{Status: HarnessToolExecutionIgnored}, nil
	}
	return HarnessToolExecutionInspection{
		Status:      HarnessToolExecutionReady,
		Execution:   row.execution(),
		CodeSession: row.codeSession(),
	}, nil
}

func (r harnessToolExecutionRow) codeSession() CodeSession {
	return CodeSession{
		UUID:                  r.CodeSessionUUID,
		ExternalID:            r.CodeSessionExternalID,
		OrganizationUUID:      r.OrganizationUUID,
		WorkspaceUUID:         r.WorkspaceUUID,
		SessionUUID:           r.SessionUUID,
		SessionExternalID:     r.SessionExternalID,
		EnvironmentUUID:       r.CodeSessionEnvironmentUUID,
		EnvironmentExternalID: r.CodeSessionEnvironmentExternalID,
		WorkDir:               r.CodeSessionWorkDir,
		PermissionMode:        r.CodeSessionPermissionMode,
		Model:                 r.CodeSessionModel,
		Status:                r.CodeSessionStatus,
		Metadata:              r.CodeSessionMetadata,
		CurrentWorkerEpoch:    r.CodeSessionWorkerEpoch,
	}
}

func (d *DB) DispatchHarnessSandboxToolCall(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int, submission SandboxToolCallSubmission) (HarnessToolDispatchResult, error) {
	ref = ref.normalized()
	var dispatch HarnessToolDispatchResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxMapper := NewSandboxToolCallMapper(executor)
		codeSessionUUID, found, err := sandboxMapper.LockHarnessSession(ctx, submission.Scope, ref.SessionUUID)
		if err != nil {
			return err
		}
		if !found {
			dispatch = HarnessToolDispatchResult{Status: HarnessToolExecutionIgnored}
			return nil
		}
		cloudMapper := NewCloudHarnessMapper(executor)
		locked, found, err := cloudMapper.LockTurnForToolDispatch(ctx, ref, toolUUID)
		if err != nil {
			return err
		}
		if !found || !harnessToolExecutionTurnActive(locked.TurnState) {
			dispatch = HarnessToolDispatchResult{Status: HarnessToolExecutionIgnored}
			return nil
		}
		if locked.ToolUUID == nil || locked.Result != nil || locked.DispatchState == nil || *locked.DispatchState != HarnessToolDispatchQueued || locked.DispatchAttempt == nil || *locked.DispatchAttempt != dispatchAttempt || locked.Pool == nil || *locked.Pool != sessioncontract.HarnessToolPoolSandbox {
			dispatch = HarnessToolDispatchResult{Status: HarnessToolExecutionIgnored}
			return nil
		}
		submission.Scope.WorkerEpoch = locked.WorkerEpoch
		call, err := d.submitSandboxToolCallTx(ctx, executor, sandboxMapper, codeSessionUUID, submission)
		if err != nil {
			return err
		}
		rows, err := cloudMapper.MarkToolExecutionDispatched(ctx, ref, toolUUID, dispatchAttempt, call.UUID)
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrInvalidState
		}
		dispatch = HarnessToolDispatchResult{
			Status: HarnessToolExecutionReady,
			Call:   call,
		}
		return nil
	})
	return dispatch, err
}

func (d *DB) ListUnsettledHarnessSandboxToolEvents(ctx context.Context, limit int) ([]HarnessToolEvent, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListUnsettledSandboxToolEvents(ctx, limit)
	if err != nil {
		return nil, err
	}
	events := make([]HarnessToolEvent, 0, len(rows))
	for _, row := range rows {
		occurredAt := row.UpdatedAt.UTC()
		if row.FinishedAt != nil && !row.FinishedAt.IsZero() {
			occurredAt = row.FinishedAt.UTC()
		}
		if occurredAt.IsZero() {
			occurredAt = time.Now().UTC()
		}
		var resultBytes int64
		if row.ResultBytes != nil {
			resultBytes = *row.ResultBytes
		}
		var resultSHA256 string
		if row.ResultSHA256 != nil {
			resultSHA256 = *row.ResultSHA256
		}
		events = append(events, HarnessToolEvent{
			Kind:             HarnessToolEventKindTerminal,
			Pool:             sessioncontract.HarnessToolPoolSandbox,
			OrganizationUUID: row.OrganizationUUID,
			WorkspaceUUID:    row.WorkspaceUUID,
			SessionUUID:      row.SessionUUID,
			ThreadUUID:       row.ThreadUUID,
			CodeSessionUUID:  row.CodeSessionUUID,
			CallUUID:         row.CallUUID,
			ToolUUID:         row.ToolUUID,
			ToolName:         row.ToolName,
			Attempt:          row.Attempt,
			State:            row.State,
			ResultBytes:      resultBytes,
			ResultSHA256:     resultSHA256,
			OccurredAt:       occurredAt,
		})
	}
	return events, nil
}
