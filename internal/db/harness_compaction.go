package db

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
	"math/big"
)

func (r harnessTurnRow) canAutoCompact() bool {
	return r.Compactions < HarnessMaxCompactions
}

func (d *DB) HarnessTurnTaskKind(ctx context.Context, lease HarnessTurnLease) (string, error) {
	lease = lease.normalized()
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
	lease = lease.normalized()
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
	if !ok {
		return "", ErrInvalidState
	}
	if user.Text != "" {
		return user.Text, nil
	}
	if len(user.Blocks) == 0 {
		return "", ErrInvalidState
	}
	return summarizeHarnessUserBlocks(user.Blocks), nil
}

func summarizeHarnessUserBlocks(blocks []harness.UserContentBlock) string {
	var parts []string
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		case "document":
			label := "document"
			if block.Title != "" {
				label = "document (" + block.Title + ")"
			}
			if block.SandboxPath != "" {
				parts = append(parts, "[Attached "+label+" at "+block.SandboxPath+"]")
			} else if block.MediaType == "text/plain" && block.Data != "" {
				parts = append(parts, block.Data)
			} else {
				parts = append(parts, "[Attached "+label+"]")
			}
		case "image":
			parts = append(parts, "[Attached image]")
		}
	}
	if len(parts) == 0 {
		return "[Attached media]"
	}
	return strings.Join(parts, "\n")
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

func finishToolBatchTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, lease HarnessTurnLease, row harnessTurnRow, batch []harnessToolRow, fallbackToolUUID string) error {
	if _, err := promoteToolBatchFrontierTx(ctx, mapper, lease.Ref, batch, HarnessMaxParallelToolCalls); err != nil {
		return err
	}
	decision, err := reduceHarnessTurn(row.turnState(true), harness.ToolBatchEvent{
		Trigger:        harness.ToolBatchTriggerSyncComplete,
		Items:          harnessToolBatchItems(batch),
		FallbackToolID: fallbackToolUUID,
	})
	if err != nil {
		return err
	}
	return applySyncToolBatchDecisionTx(ctx, executor, mapper, lease, row, batch, decision)
}

func applySyncToolBatchDecisionTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, lease HarnessTurnLease, row harnessTurnRow, batch []harnessToolRow, decision harness.TurnDecision) error {
	if decision.Action == harness.TurnActionStartCompaction {
		if decision.AppendToolResults {
			if err := appendToolBatchResultsTx(ctx, executor, row.historyKey(lease.Ref), row.UUID, batch); err != nil {
				return err
			}
		}
		return startHarnessCompactionTx(ctx, mapper, harnessStartCompactionParams{
			Lease:               lease,
			TaskUUID:            uuid.NewString(),
			CompactContinue:     decision.CompactContinue,
			PreCompactionTokens: row.PreCompactionTokens,
		})
	}
	nextTaskUUID := decision.NextToolID
	if decision.Action == harness.TurnActionRunModel {
		nextTaskUUID = uuid.NewString()
	}
	return advanceHarnessTask(ctx, mapper, harnessTaskParams{
		Lease: lease, TaskUUID: nextTaskUUID, ToolUUID: decision.NextToolID, Kind: string(decision.NextTaskKind), State: string(decision.NextPhase),
	})
}

func startHarnessCompactionTx(ctx context.Context, mapper CloudHarnessMapper, params harnessStartCompactionParams) error {
	if err := requireHarnessLease(mapper.StartCompaction(ctx, params)); err != nil {
		return err
	}
	return mapper.RevokeModelLease(ctx, params.Lease)
}

func completeHarnessCompactionTx(ctx context.Context, executor yourbatis.Executor, session Session, codeSession CodeSession, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, stored []SessionEvent, completion *HarnessModelCompletion, usdPerHour *big.Rat) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	decision, err := reduceHarnessTurn(row.turnState(true), harness.CompactionOutcomeEvent{
		Succeeded:   phase == HarnessModelEnd,
		Attempts:    row.Attempts,
		MaxAttempts: HarnessModelAttempts,
	})
	if err != nil {
		return nil, err
	}
	if phase != HarnessModelEnd {
		switch decision.Action {
		case harness.TurnActionRetryTurn:
			if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: string(decision.NextPhase)})); err != nil {
				return nil, err
			}
			return stored, mapper.RevokeModelLease(ctx, lease)
		case harness.TurnActionCompleteSubagent:
			extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, phase, nil, usdPerHour)
			return append(stored, extra...), err
		default:
			if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: string(decision.NextPhase)})); err != nil {
				return nil, err
			}
			if err := mapper.RevokeModelLease(ctx, lease); err != nil {
				return nil, err
			}
			settled, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, decision.StopReason, time.Time{}, usdPerHour)
			return append(stored, settled...), err
		}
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
	state.TokenAnchor = nil
	state.ImageOffloads = slices.DeleteFunc(state.ImageOffloads, func(target HarnessImageOffloadTarget) bool {
		return target.MessageSeq <= state.MessageCount
	})
	state.ToolPrunes = slices.DeleteFunc(state.ToolPrunes, func(target HarnessToolPruneTarget) bool {
		return target.MessageSeq <= state.MessageCount
	})
	if err := saveHarnessState(ctx, NewHarnessStateMapper(executor), key, state); err != nil {
		return nil, err
	}
	compacted, err := insertHarnessCompactedEventTx(ctx, executor, session, lease.Ref, row, time.Now().UTC(), usdPerHour)
	if err != nil {
		return nil, err
	}
	stored = append(stored, compacted...)
	switch decision.Action {
	case harness.TurnActionContinueCompaction:
		if err := requireHarnessLease(mapper.AdvanceCompactionContinue(ctx, harnessCompactionContinueParams{
			Lease:    lease,
			TaskUUID: uuid.NewString(),
		})); err != nil {
			return nil, err
		}
		return stored, mapper.RevokeModelLease(ctx, lease)
	case harness.TurnActionCompleteSubagent:
		report := &HarnessModelCompletion{Message: harness.AssistantMessage{Text: row.CompactionReport}}
		extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, HarnessModelEnd, report, usdPerHour)
		return append(stored, extra...), err
	default:
		if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: string(decision.NextPhase)})); err != nil {
			return nil, err
		}
		if err := mapper.RevokeModelLease(ctx, lease); err != nil {
			return nil, err
		}
		settled, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, decision.StopReason, time.Time{}, usdPerHour)
		return append(stored, settled...), err
	}
}

func insertHarnessCompactedEventTx(ctx context.Context, executor yourbatis.Executor, session Session, ref HarnessTurnRef, row harnessTurnRow, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	threadID, err := harnessCompactedThreadExternalID(ctx, executor, session, ref, row)
	if err != nil {
		return nil, err
	}
	eventID := derivedStatusEventID(*row.TaskUUID, "agent.thread_context_compacted")
	payload := struct {
		ID                  string `json:"id"`
		Type                string `json:"type"`
		PreCompactionTokens int64  `json:"pre_compaction_tokens,omitempty"`
	}{
		ID:                  eventID,
		Type:                "agent.thread_context_compacted",
		PreCompactionTokens: row.PreCompactionTokens,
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
	}}, usdPerHour)
	return batch.Events, err
}

func harnessCompactedThreadExternalID(ctx context.Context, executor yourbatis.Executor, session Session, ref HarnessTurnRef, row harnessTurnRow) (string, error) {
	if row.isChild() {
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

func saveHarnessStepSummary(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, summary HarnessStepSummary, events []SessionEvent) error {
	if !summary.validFor(key, events) {
		return ErrInvalidState
	}
	mapper := NewHarnessConversationMapper(executor)
	thread, err := mapper.LockThread(ctx, key)
	if err != nil {
		return mapNoRows(err)
	}
	if summary.UpToSeq > thread.MessageCount {
		return ErrInvalidState
	}
	return mapper.SaveSummary(ctx, key, summary.Summary, summary.UpToSeq)
}

func (s HarnessStepSummary) validFor(key harnessThreadKey, events []SessionEvent) bool {
	return key.UUID != "" && string(s.ThreadID) == key.UUID && s.Summary != "" && s.UpToSeq > 0 && len(events) == 1 && events[0].EventType == "agent.thread_context_compacted"
}
