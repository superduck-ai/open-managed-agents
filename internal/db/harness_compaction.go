package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func (r harnessTurnRow) compactionTarget(forParent bool) (isSubagent bool, pending bool, tokens int64, count int) {
	if !forParent && r.SubagentThreadUUID != nil {
		return true, r.SubagentCompactAfterTools, r.SubagentPreCompactionTokens, r.SubagentCompactions
	}
	return false, r.CompactAfterTools, r.PreCompactionTokens, r.Compactions
}

func (r harnessTurnRow) canAutoCompact(forParent bool) bool {
	_, _, _, count := r.compactionTarget(forParent)
	return count < HarnessMaxCompactions
}

func (d *DB) HarnessTurnTaskKind(ctx context.Context, lease HarnessTurnLease) (string, error) {
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, lease.Ref)
	if err != nil {
		return "", err
	}
	if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch {
		return "", ErrWorkerEpochMismatch
	}
	return row.TaskKind, nil
}

func (d *DB) HarnessOriginalUserPrompt(ctx context.Context, lease HarnessTurnLease) (string, error) {
	row, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, lease.Ref)
	if err != nil {
		return "", err
	}
	if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch {
		return "", ErrWorkerEpochMismatch
	}
	return loadHarnessOriginalUserPrompt(ctx, d.mapperDB, lease.Ref, row.InputEventUUID)
}

func loadHarnessOriginalUserPrompt(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, inputEventUUID string) (string, error) {
	raw, found, err := NewHarnessConversationMapper(executor).FindMessageByID(ctx, harnessRootKey(ref), inputEventUUID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	message, err := decodeHarnessMessage(raw)
	if err != nil {
		return "", err
	}
	user, ok := message.(harness.UserMessage)
	if !ok || user.Text == "" {
		return "", ErrInvalidState
	}
	return user.Text, nil
}

func appendToolBatchResultsTx(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID string, batch []harnessToolRow) error {
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return err
	}
	results := make([]harness.MessageWithID, 0, len(batch))
	for _, tool := range batch {
		if tool.Result == nil {
			return ErrInvalidState
		}
		results = append(results, harnessHistoryToolResult(tool))
	}
	return appendHarnessTransition(ctx, executor, key, &turnUUID, state, results)
}

func finishToolBatchTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, lease HarnessTurnLease, row harnessTurnRow, batch []harnessToolRow, fallbackToolUUID string, forParent bool) error {
	var subagentThread, delegationTool *string
	if !forParent {
		subagentThread, delegationTool = row.SubagentThreadUUID, row.DelegationToolUUID
	}
	nextTaskUUID, nextToolUUID, nextKind := nextBatchTask(batch, fallbackToolUUID)
	if nextKind == HarnessModelTask {
		isSubagent, pending, tokens, count := row.compactionTarget(forParent)
		if pending && count < HarnessMaxCompactions {
			key := harnessRootKey(lease.Ref)
			historyTurnUUID := row.UUID
			if isSubagent {
				key.UUID = *row.SubagentThreadUUID
				historyTurnUUID = *row.DelegationToolUUID
			}
			if err := appendToolBatchResultsTx(ctx, executor, key, historyTurnUUID, batch); err != nil {
				return err
			}
			return startHarnessCompactionTx(ctx, mapper, harnessStartCompactionParams{
				Lease:               lease,
				TaskUUID:            uuid.NewString(),
				CompactContinue:     true,
				PreCompactionTokens: tokens,
				Subagent:            isSubagent,
				SubagentThreadUUID:  subagentThread,
				DelegationToolUUID:  delegationTool,
			})
		}
	}
	return advanceHarnessTask(ctx, mapper, harnessTaskParams{
		Lease: lease, TaskUUID: nextTaskUUID, ToolUUID: nextToolUUID, Kind: nextKind, State: "pending",
		SubagentThreadUUID: subagentThread, DelegationToolUUID: delegationTool,
	})
}

func startHarnessCompactionTx(ctx context.Context, mapper CloudHarnessMapper, params harnessStartCompactionParams) error {
	if err := requireHarnessLease(mapper.StartCompaction(ctx, params)); err != nil {
		return err
	}
	return mapper.RevokeModelLease(ctx, params.Lease)
}

func completeHarnessCompactionTx(ctx context.Context, executor yourbatis.Executor, session Session, codeSession CodeSession, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, stored []SessionEvent, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	if phase != HarnessModelEnd {
		if row.Attempts < HarnessModelAttempts {
			if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: "pending"})); err != nil {
				return nil, err
			}
			return stored, mapper.RevokeModelLease(ctx, lease)
		}
		if row.SubagentThreadUUID != nil {
			extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, nil)
			return append(stored, extra...), err
		}
		if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: "failed"})); err != nil {
			return nil, err
		}
		if err := mapper.RevokeModelLease(ctx, lease); err != nil {
			return nil, err
		}
		settled, err := settleHarnessInputTx(ctx, executor, session, row.InputEventUUID, "retries_exhausted")
		return append(stored, settled...), err
	}
	if completion == nil || completion.CompactionSummary == "" || row.TaskUUID == nil {
		return nil, ErrInvalidState
	}
	key := row.historyKey(lease.Ref)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return nil, err
	}
	if state.MessageCount <= 0 {
		return nil, ErrInvalidState
	}
	if err := NewHarnessConversationMapper(executor).SaveSummary(ctx, key, completion.CompactionSummary, state.MessageCount); err != nil {
		return nil, err
	}
	compacted, err := insertHarnessCompactedEventTx(ctx, executor, session, lease.Ref, row, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	stored = append(stored, compacted...)
	isSubagent := row.SubagentThreadUUID != nil
	if row.CompactContinue {
		if err := requireHarnessLease(mapper.AdvanceCompactionContinue(ctx, harnessCompactionContinueParams{
			Lease:              lease,
			TaskUUID:           uuid.NewString(),
			Subagent:           isSubagent,
			SubagentThreadUUID: row.SubagentThreadUUID,
			DelegationToolUUID: row.DelegationToolUUID,
		})); err != nil {
			return nil, err
		}
		return stored, mapper.RevokeModelLease(ctx, lease)
	}
	if isSubagent {
		report := &HarnessModelCompletion{Message: harness.AssistantMessage{Text: row.CompactionReport}}
		extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, report)
		return append(stored, extra...), err
	}
	if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: "completed"})); err != nil {
		return nil, err
	}
	if err := mapper.RevokeModelLease(ctx, lease); err != nil {
		return nil, err
	}
	settled, err := settleHarnessInputTx(ctx, executor, session, row.InputEventUUID, "end_turn")
	return append(stored, settled...), err
}

func insertHarnessCompactedEventTx(ctx context.Context, executor yourbatis.Executor, session Session, ref HarnessTurnRef, row harnessTurnRow, at time.Time) ([]SessionEvent, error) {
	threadID, err := harnessCompactedThreadExternalID(ctx, executor, session, ref, row)
	if err != nil {
		return nil, err
	}
	_, _, tokens, _ := row.compactionTarget(false)
	eventID := derivedStatusEventID(*row.TaskUUID, "agent.thread_context_compacted")
	payload := struct {
		ID                  string `json:"id"`
		Type                string `json:"type"`
		PreCompactionTokens int64  `json:"pre_compaction_tokens,omitempty"`
	}{
		ID:                  eventID,
		Type:                "agent.thread_context_compacted",
		PreCompactionTokens: tokens,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID:             uuid.NewString(),
		ExternalID:       eventID,
		EventType:        "agent.thread_context_compacted",
		ThreadExternalID: &threadID,
		Payload:          data,
		CreatedAt:        at,
		ProcessedAt:      at,
	}})
	return batch.Events, err
}

func harnessCompactedThreadExternalID(ctx context.Context, executor yourbatis.Executor, session Session, ref HarnessTurnRef, row harnessTurnRow) (string, error) {
	if row.SubagentThreadUUID != nil {
		child, err := harnessSubagentThread(ctx, executor, ref, row)
		if err != nil || child == nil {
			return "", err
		}
		return child.ExternalID, nil
	}
	primary, err := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return "", err
	}
	return primary.ExternalID, nil
}
