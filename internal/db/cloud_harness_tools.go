package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const (
	HarnessToolTask               = "tool"
	HarnessModelTask              = "model"
	HarnessSubagentTask           = "subagent"
	HarnessCompactionTask         = "compaction"
	HarnessCompactionContinueTask = "compaction_continue"
	HarnessTurnContinueTask       = "turn_continue"
	HarnessMaxCompactions         = 3
	HarnessMaxTurnContinuations   = 8
	HarnessWaitingChoice          = "waiting_choice"
	HarnessWaitingTool            = "waiting_tool"
	HarnessWaitingSubagent        = "waiting_subagent"
	HarnessWaitingBudget          = "waiting_budget"
	HarnessInterrupted            = "interrupted"
)

type HarnessTask struct {
	WakePending bool
	Ref         HarnessTurnRef
	UUID        string
	ToolUUID    string
	Kind        string
	InputUUID   string
}

func (t HarnessTask) SameIdentity(other HarnessTask) bool {
	return t.Ref == other.Ref && t.UUID == other.UUID && t.ToolUUID == other.ToolUUID && t.Kind == other.Kind
}

func (d *DB) ParkHarnessTool(ctx context.Context, lease HarnessTurnLease, toolUUID string) error {
	_, err := d.ParkHarnessToolResult(ctx, lease, toolUUID)
	return err
}

func (d *DB) ParkHarnessToolResult(ctx context.Context, lease HarnessTurnLease, toolUUID string) (string, error) {
	lease = lease.normalized()
	var nextState string
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewCloudHarnessMapper(executor)
		if _, err := mapper.LockModelLease(ctx, lease); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrWorkerEpochMismatch
			}
			return err
		}
		row, found, err := mapper.Lock(ctx, lease.Ref)
		if err != nil {
			return err
		}
		if !found || row.WorkerEpoch != lease.Epoch || row.State != "running" || row.TaskKind != HarnessToolTask {
			return ErrWorkerEpochMismatch
		}
		batch, err := loadHarnessToolBatch(ctx, mapper, lease.Ref, toolUUID)
		if err != nil {
			return err
		}
		decision, err := reduceHarnessTurn(row.turnState(true), harness.ToolBatchEvent{
			Trigger:        harness.ToolBatchTriggerParkAsync,
			Items:          harnessToolBatchItems(batch),
			FallbackToolID: toolUUID,
		})
		if err != nil {
			return err
		}
		switch decision.Action {
		case harness.TurnActionRunTool:
			return advanceHarnessTask(ctx, mapper, harnessTaskParams{
				Lease: lease, TaskUUID: decision.NextToolID, ToolUUID: decision.NextToolID, Kind: string(decision.NextTaskKind), State: string(decision.NextPhase),
			})
		case harness.TurnActionWaitSubagent, harness.TurnActionStartCompaction, harness.TurnActionRunModel:
			if _, err := promoteToolBatchFrontierTx(ctx, mapper, lease.Ref, batch, HarnessMaxParallelToolCalls); err != nil {
				return err
			}
			return applySyncToolBatchDecisionTx(ctx, executor, mapper, lease, row, batch, decision)
		default:
			if err := requireHarnessLease(mapper.ParkTool(ctx, harnessLeaseParams{Lease: lease}, decision.NextToolID)); err != nil {
				return err
			}
			nextState = HarnessWaitingTool
			return nil
		}
	})
	return nextState, err
}

type HarnessTool struct {
	MessageID          string
	CallIndex          int
	ApprovalRequired   bool
	DenyMessage        string
	Decision           string
	UUID               string
	CallID             string
	Name               string
	Arguments          json.RawMessage
	Result             *string
	Media              []sessioncontract.HarnessToolMedia
	Failed             bool
	SubagentThreadUUID *string
	Pool               string
	ConcurrencySafe    bool
	DispatchState      string
	DispatchedAt       *time.Time
	CreatedAt          time.Time
	SandboxCallUUID    *string
}

func (t HarnessTool) IsAsyncExecute() bool {
	return t.Pool != "" && t.Decision != "deny"
}

func (r harnessToolRow) isAsyncExecute() bool {
	return r.Pool != "" && r.Decision != "deny"
}

func (r harnessTurnRow) task(scope HarnessTurnRef) HarnessTask {
	task := HarnessTask{Ref: r.reference(scope), Kind: r.TaskKind, WakePending: r.WakePending}
	if r.TaskUUID != nil {
		task.UUID = *r.TaskUUID
	}
	if r.ToolUUID != nil {
		task.ToolUUID = *r.ToolUUID
	}
	if r.ResumeInputUUID != nil {
		task.InputUUID = *r.ResumeInputUUID
	}
	return task
}

func (r harnessToolRow) tool() HarnessTool {
	return HarnessTool{
		MessageID:          r.MessageID,
		CallIndex:          r.CallIndex,
		ApprovalRequired:   r.ApprovalRequired,
		Decision:           r.Decision,
		DenyMessage:        r.DenyMessage,
		UUID:               r.UUID,
		CallID:             r.CallID,
		Name:               r.Name,
		Arguments:          r.Arguments,
		Result:             r.Result,
		Media:              decodeHarnessToolMedia(r.ResultMedia),
		Failed:             r.Failed,
		SubagentThreadUUID: r.SubagentThreadUUID,
		Pool:               r.Pool,
		ConcurrencySafe:    r.ConcurrencySafe,
		DispatchState:      r.DispatchState,
		DispatchedAt:       r.DispatchedAt,
		CreatedAt:          r.CreatedAt,
		SandboxCallUUID:    r.SandboxCallUUID,
	}
}

func (r harnessToolRow) awaitsUserAction() bool {
	if r.Result != nil {
		return false
	}
	return r.Name == sessioncontract.HarnessAskUserQuestion || (r.ApprovalRequired && r.Decision == "")
}

func (d *DB) HarnessToolBatchReady(ctx context.Context, ref HarnessTurnRef, taskUUID string) (string, bool, error) {
	status, found, err := NewCloudHarnessMapper(d.mapperDB).ToolBatchStatus(ctx, ref.normalized(), taskUUID)
	if err != nil {
		return "", false, err
	}
	return status.MessageID, !found || status.Ready, nil
}

func (d *DB) HarnessTurnTask(ctx context.Context, ref HarnessTurnRef) (HarnessTask, string, error) {
	ref = ref.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, ref)
	if err == nil && !found {
		err = ErrNotFound
	}
	return row.task(ref), row.State, err
}

type HarnessTurnTrace struct {
	TurnNumber  int
	StepNumber  int
	TraceAnchor HarnessTraceAnchor
}

func (d *DB) FindHarnessTurnTrace(ctx context.Context, ref HarnessTurnRef) (HarnessTurnTrace, bool, error) {
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, ref.normalized())
	if err != nil || !found {
		return HarnessTurnTrace{}, found, err
	}
	return HarnessTurnTrace{
		TurnNumber:  row.TurnNumber,
		StepNumber:  row.StepNumber,
		TraceAnchor: row.traceAnchor(),
	}, true, nil
}

func (d *DB) HarnessTurnRootUUID(ctx context.Context, ref HarnessTurnRef) (string, error) {
	ref = ref.normalized()
	if ref.ThreadUUID == ref.SessionUUID {
		return ref.UUID, nil
	}
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, ref)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	if row.ParentTurnUUID != nil && *row.ParentTurnUUID != "" {
		return *row.ParentTurnUUID, nil
	}
	return ref.UUID, nil
}

func (d *DB) ActiveHarnessTool(ctx context.Context, ref HarnessTurnRef, taskUUID string, epoch int64) (HarnessTool, error) {
	ref = ref.normalized()
	tool, found, err := NewCloudHarnessMapper(d.mapperDB).FindActiveTool(ctx, ref, taskUUID, epoch)
	if err == nil && !found {
		err = ErrNotFound
	}
	return tool.tool(), err
}

func (d *DB) ListHarnessTools(ctx context.Context, ref HarnessTurnRef) ([]HarnessTool, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListTools(ctx, ref.normalized())
	if err != nil {
		return nil, err
	}
	result := make([]HarnessTool, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.tool())
	}
	return result, nil
}

func (d *DB) CountHarnessBatchTools(ctx context.Context, ref HarnessTurnRef, toolUUID string) (int, error) {
	return NewCloudHarnessMapper(d.mapperDB).CountBatchTools(ctx, ref.normalized(), toolUUID)
}

func (d *DB) LoadHarnessToolContinuation(ctx context.Context, ref HarnessTurnRef, toolUUID string) ([]HarnessTool, int, error) {
	ref = ref.normalized()
	mapper := NewCloudHarnessMapper(d.mapperDB)
	rows, err := mapper.ListToolBatchWithCount(ctx, ref, toolUUID)
	if err != nil {
		return nil, 0, err
	}
	count := 0
	batch := make([]HarnessTool, 0, len(rows))
	for _, row := range rows {
		count = row.ExecutionToolCount
		batch = append(batch, row.tool())
	}
	if len(rows) == 0 {
		count, err = mapper.CountExecutionTools(ctx, ref)
		if err != nil {
			return nil, 0, err
		}
	}
	return batch, count, nil
}

func checkpointHarnessTool(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, tool HarnessTool, state string) error {
	return advanceHarnessTask(ctx, mapper, harnessTaskParams{
		Lease: lease, TaskUUID: tool.UUID, ToolUUID: tool.UUID, Kind: HarnessToolTask, State: state,
	})
}

func advanceHarnessTask(ctx context.Context, mapper CloudHarnessMapper, params harnessTaskParams) error {
	return requireHarnessLease(mapper.AdvanceTask(ctx, params))
}

func (d *DB) FinishHarnessTool(ctx context.Context, sessionID string, lease HarnessTurnLease, taskUUID string, result sessioncontract.HarnessToolResult, events []SessionEvent) ([]SessionEvent, error) {
	lease = lease.normalized()
	needsWorkerLock := sessionHistoryNeedsWorkerLock(sessioncontract.CloudHarnessRuntime, events)
	var stored []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var (
			session Session
			err     error
		)
		if needsWorkerLock {
			session, err = lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, sessionID)
		} else {
			var found bool
			var row sessionRow
			row, found, err = NewSessionMapper(executor).FindRawByExternalID(ctx, lease.Ref.WorkspaceUUID, sessionID)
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
		if !harnessSessionMatches(session, lease.Ref) {
			return ErrInvalidState
		}
		if needsWorkerLock {
			if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
				return err
			}
		}
		mapper := NewCloudHarnessMapper(executor)
		if err := finishHarnessToolTx(ctx, executor, mapper, lease, taskUUID, result); err != nil {
			return err
		}
		if err := clampHarnessSettledEventTimesTx(ctx, executor, session, events); err != nil {
			return err
		}
		batch, err := insertSessionHistoryTx(ctx, executor, &session, events, d.RuntimeUSDPerHour())
		stored = batch.Events
		return err
	})
	return stored, err
}

func finishHarnessToolTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, lease HarnessTurnLease, taskUUID string, result sessioncontract.HarnessToolResult) error {
	row, found, err := mapper.Lock(ctx, lease.Ref)
	if err != nil {
		return err
	}
	task := row.task(lease.Ref)
	if !found || task.UUID != taskUUID || task.Kind != HarnessToolTask || row.WorkerEpoch != lease.Epoch {
		return ErrWorkerEpochMismatch
	}
	mediaJSON, err := encodeHarnessToolMedia(result.Media)
	if err != nil {
		return err
	}
	if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
		Ref: lease.Ref, ToolUUID: task.ToolUUID, Text: result.Text, Media: mediaJSON, Failed: result.Failed,
	})); err != nil {
		return err
	}
	batch, err := loadHarnessToolBatch(ctx, mapper, lease.Ref, task.ToolUUID)
	if err != nil {
		return err
	}
	return finishToolBatchTx(ctx, executor, mapper, lease, row, batch, task.ToolUUID)
}

func (d *DB) HarnessExecutionToolCount(ctx context.Context, lease HarnessTurnLease) (int, error) {
	lease = lease.normalized()
	mapper := NewCloudHarnessMapper(d.mapperDB)
	row, found, err := mapper.Find(ctx, lease.Ref)
	if err != nil {
		return 0, err
	}
	if !found || row.WorkerEpoch != lease.Epoch || row.State != "running" {
		return 0, ErrWorkerEpochMismatch
	}
	return mapper.CountExecutionTools(ctx, lease.Ref)
}
