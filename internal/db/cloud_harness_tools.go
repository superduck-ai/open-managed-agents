package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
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
	Ref      HarnessTurnRef
	UUID     string
	ToolUUID string
	Kind     string
}

func (d *DB) ParkHarnessTool(ctx context.Context, lease HarnessTurnLease, toolUUID string) error {
	lease = lease.normalized()
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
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
		batch, err := mapper.ListToolBatch(ctx, lease.Ref, toolUUID)
		if err != nil {
			return err
		}
		if len(batch) > 0 {
			nextTaskUUID, nextToolUUID, nextKind, nextState := nextBatchTask(batch, toolUUID)
			if nextKind != HarnessToolTask {
				return finishToolBatchTx(ctx, executor, mapper, lease, row, batch, toolUUID)
			}
			if !batchToolIsAsync(batch, nextToolUUID) {
				return advanceHarnessTask(ctx, mapper, harnessTaskParams{
					Lease: lease, TaskUUID: nextTaskUUID, ToolUUID: nextToolUUID, Kind: nextKind, State: nextState,
				})
			}
			toolUUID = nextToolUUID
		}
		if err := requireHarnessLease(mapper.ParkTool(ctx, harnessLeaseParams{Lease: lease}, toolUUID)); err != nil {
			return err
		}
		return mapper.RevokeModelLease(ctx, lease)
	})
}

func batchToolIsAsync(batch []harnessToolRow, toolUUID string) bool {
	for index := range batch {
		if batch[index].UUID == toolUUID {
			return batch[index].isAsyncExecute()
		}
	}
	return false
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
	task := HarnessTask{Ref: r.reference(scope), Kind: r.TaskKind}
	if r.TaskUUID != nil {
		task.UUID = *r.TaskUUID
	}
	if r.ToolUUID != nil {
		task.ToolUUID = *r.ToolUUID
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

func nextBatchTask(batch []harnessToolRow, fallbackToolUUID string) (taskUUID, toolUUID, kind, state string) {
	var asyncTool *harnessToolRow
	var waitingSubagent *harnessToolRow
	for index := range batch {
		item := &batch[index]
		if item.Result != nil {
			continue
		}
		if item.SubagentThreadUUID != nil {
			if waitingSubagent == nil {
				waitingSubagent = item
			}
			continue
		}
		if !item.isAsyncExecute() {
			if item.Decision == "deny" || asyncTool == nil {
				return item.UUID, item.UUID, HarnessToolTask, "pending"
			}
			return asyncTool.UUID, asyncTool.UUID, HarnessToolTask, "pending"
		}
		if asyncTool == nil {
			asyncTool = item
		}
	}
	if asyncTool != nil {
		return asyncTool.UUID, asyncTool.UUID, HarnessToolTask, "pending"
	}
	if waitingSubagent != nil {
		return waitingSubagent.UUID, waitingSubagent.UUID, HarnessSubagentTask, HarnessWaitingSubagent
	}
	return uuid.NewString(), fallbackToolUUID, HarnessModelTask, "pending"
}

func (d *DB) HarnessToolBatchReady(ctx context.Context, ref HarnessTurnRef, taskUUID string) (string, bool, error) {
	ref = ref.normalized()
	mapper := NewCloudHarnessMapper(d.mapperDB)
	row, found, err := mapper.Find(ctx, ref)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", true, nil
	}
	task := row.task(ref)
	if row.State != "running" || task.Kind != HarnessToolTask || task.UUID != taskUUID {
		return "", true, nil
	}
	batch, err := mapper.ListToolBatch(ctx, ref, task.ToolUUID)
	if err != nil {
		return "", false, err
	}
	if len(batch) == 0 {
		return "", true, nil
	}
	messageID := batch[0].MessageID
	for index := range batch {
		if batch[index].Result == nil && batch[index].SubagentThreadUUID == nil {
			return messageID, false, nil
		}
	}
	return messageID, true, nil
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
	mapper := NewCloudHarnessMapper(d.mapperDB)
	row, found, err := mapper.Find(ctx, ref)
	if err != nil {
		return HarnessTool{}, err
	}
	task := row.task(ref)
	if !found || row.WorkerEpoch != epoch || row.State != "running" || task.UUID != taskUUID || task.Kind != HarnessToolTask {
		return HarnessTool{}, ErrNotFound
	}
	tool, found, err := mapper.FindTool(ctx, ref, task.ToolUUID)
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

func (d *DB) LoadHarnessToolContinuation(ctx context.Context, ref HarnessTurnRef, toolUUID string) ([]HarnessTool, int, error) {
	ref = ref.normalized()
	mapper := NewCloudHarnessMapper(d.mapperDB)
	rows, err := mapper.ListToolBatch(ctx, ref, toolUUID)
	if err != nil {
		return nil, 0, err
	}
	count, err := mapper.CountExecutionTools(ctx, ref)
	if err != nil {
		return nil, 0, err
	}
	batch := make([]HarnessTool, 0, len(rows))
	for _, row := range rows {
		batch = append(batch, row.tool())
	}
	return batch, count, nil
}

func checkpointHarnessTool(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, tool HarnessTool, state string) error {
	return advanceHarnessTask(ctx, mapper, harnessTaskParams{
		Lease: lease, TaskUUID: tool.UUID, ToolUUID: tool.UUID, Kind: HarnessToolTask, State: state,
	})
}

func advanceHarnessTask(ctx context.Context, mapper CloudHarnessMapper, params harnessTaskParams) error {
	if err := requireHarnessLease(mapper.AdvanceTask(ctx, params)); err != nil {
		return err
	}
	return mapper.RevokeModelLease(ctx, params.Lease)
}

func (d *DB) FinishHarnessTool(ctx context.Context, sessionID string, lease HarnessTurnLease, taskUUID string, result sessioncontract.HarnessToolResult, events []SessionEvent) ([]SessionEvent, error) {
	lease = lease.normalized()
	var stored []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, sessionID)
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, lease.Ref) {
			return ErrInvalidState
		}
		if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
			return err
		}
		mapper := NewCloudHarnessMapper(executor)
		if err := finishHarnessToolTx(ctx, executor, mapper, lease, taskUUID, result); err != nil {
			return err
		}
		if err := clampHarnessSettledEventTimesTx(ctx, executor, session, events); err != nil {
			return err
		}
		batch, err := insertSessionHistoryTx(ctx, executor, session, events)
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
	batch, err := mapper.ListToolBatch(ctx, lease.Ref, task.ToolUUID)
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
