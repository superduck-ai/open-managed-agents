package db

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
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
	raw, found, err := NewHarnessConversationMapper(executor).FindVisibleMessageByID(ctx, harnessRootKey(ref), inputEventUUID)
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
	results, err := harnessHistoryToolResults(batch)
	if err != nil {
		return err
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
	return requireHarnessLease(mapper.StartCompaction(ctx, params))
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
			return stored, nil
		case harness.TurnActionCompleteSubagent:
			extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, phase, nil, usdPerHour)
			return append(stored, extra...), err
		default:
			if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: string(decision.NextPhase)})); err != nil {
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
	if state.TailSeq <= 0 || state.TailSeq != completion.CompactedThroughSeq {
		return nil, ErrInvalidState
	}
	var reportText string
	if decision.Action == harness.TurnActionCompleteSubagent {
		reportText, err = loadCompactionSubagentReport(ctx, executor, key, row.historyTurnUUID(), state, completion.CompactedThroughSeq, row.HasCompactionReport)
		if err != nil {
			return nil, err
		}
	}
	if _, err := appendCompactionCheckpointTx(ctx, executor, key, new(row.historyTurnUUID()), &state, *row.TaskUUID, completion.CompactionSummary, completion.CompactedThroughSeq, nil, true); err != nil {
		return nil, err
	}
	compacted, err := insertHarnessCompactedEventTx(ctx, executor, session, lease.Ref, row, time.Now().UTC(), usdPerHour)
	if err != nil {
		return nil, err
	}
	stored = append(stored, compacted...)
	switch decision.Action {
	case harness.TurnActionContinueCompaction:
		err := requireHarnessLease(mapper.AdvanceCompactionContinue(ctx, harnessCompactionContinueParams{
			Lease:    lease,
			TaskUUID: uuid.NewString(),
		}))
		return stored, err
	case harness.TurnActionCompleteSubagent:
		report := &HarnessModelCompletion{Message: harness.TextAssistantMessage(reportText)}
		extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, HarnessModelEnd, report, usdPerHour)
		return append(stored, extra...), err
	default:
		if err := requireHarnessLease(mapper.Finish(ctx, harnessFinishParams{Lease: lease, State: string(decision.NextPhase)})); err != nil {
			return nil, err
		}
		settled, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, decision.StopReason, time.Time{}, usdPerHour)
		return append(stored, settled...), err
	}
}

func loadCompactionSubagentReport(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID string, state harnessThreadState, throughSeq int64, hasReport bool) (string, error) {
	if !hasReport {
		return "", nil
	}
	if throughSeq <= state.CompactedThroughSeq {
		return "", ErrInvalidState
	}
	afterSeq := throughSeq - 1
	rows, err := NewHarnessConversationMapper(executor).LoadEntriesRange(ctx, key, &afterSeq, &throughSeq)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", ErrInvalidState
	}
	entry, err := decodeHarnessEntryRow(rows[0])
	if err != nil {
		return "", err
	}
	if entry.Seq != throughSeq || entry.Kind != harness.EntryKindMessage || entry.TurnUUID != turnUUID {
		return "", ErrInvalidState
	}
	assistant, ok := entry.Message.(harness.AssistantMessage)
	if !ok {
		return "", ErrInvalidState
	}
	return assistant.TextContent("\n"), nil
}

func insertHarnessCompactedEventTx(ctx context.Context, executor yourbatis.Executor, session Session, ref HarnessTurnRef, row harnessTurnRow, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	threadID, err := harnessCompactedThreadExternalID(ctx, executor, session, ref, row)
	if err != nil {
		return nil, err
	}
	eventID := derivedStatusEventID(*row.TaskUUID, maevents.ThreadContextCompacted)
	payload := maevents.NewCompactionNotice(eventID, row.PreCompactionTokens)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID:             uuid.NewString(),
		ExternalID:       eventID,
		EventType:        maevents.ThreadContextCompacted,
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
		if err != nil {
			return "", err
		}
		if child == nil || child.ExternalID == "" {
			return "", ErrInvalidState
		}
		return child.ExternalID, nil
	}
	primary, err := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return "", err
	}
	return primary.ExternalID, nil
}

func saveHarnessStepSummary(
	ctx context.Context,
	executor yourbatis.Executor,
	session Session,
	key harnessThreadKey,
	summary HarnessStepSummary,
	requestedEvents []SessionEvent,
	insertedEvents []SessionEvent,
) error {
	if !summary.validFor(key, requestedEvents) {
		return ErrInvalidState
	}
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return err
	}
	mapper := NewHarnessConversationMapper(executor)
	switch len(insertedEvents) {
	case 1:
		if insertedEvents[0].EventType != maevents.ThreadContextCompacted {
			return ErrInvalidState
		}
		if summary.CompactionID != "" {
			if _, found, err := mapper.FindEntryByID(ctx, key, "compaction:"+summary.CompactionID+":checkpoint"); err != nil {
				return err
			} else if found {
				return ErrInvalidState
			}
		}
		_, err = appendCompactionCheckpointTx(ctx, executor, key, nil, &state, summary.CompactionID, summary.Summary, summary.UpToSeq, summary.RetainedToolPrunes, true)
		return err
	case 0:
		return verifyCompactedEventReplayTx(ctx, executor, mapper, session, key, summary, requestedEvents[0])
	default:
		return ErrInvalidState
	}
}

func verifyCompactedEventReplayTx(
	ctx context.Context,
	executor yourbatis.Executor,
	mapper HarnessConversationMapper,
	session Session,
	key harnessThreadKey,
	summary HarnessStepSummary,
	requested SessionEvent,
) error {
	if summary.CompactionID == "" || requested.ExternalID == "" {
		return ErrInvalidState
	}
	existingEvent, err := NewSessionEventMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, requested.ExternalID)
	if err != nil {
		if errors.Is(mapNoRows(err), ErrNotFound) {
			return ErrInvalidState
		}
		return err
	}
	if existingEvent.EventType != maevents.ThreadContextCompacted {
		return ErrInvalidState
	}
	if requested.ThreadExternalID != nil && *requested.ThreadExternalID != "" {
		if existingEvent.ThreadExternalID == nil || *existingEvent.ThreadExternalID != *requested.ThreadExternalID {
			return ErrInvalidState
		}
	}
	if requested.ThreadUUID != nil && *requested.ThreadUUID != "" {
		if existingEvent.ThreadUUID == nil || *existingEvent.ThreadUUID != *requested.ThreadUUID {
			return ErrInvalidState
		}
	}
	existingCP, found, err := mapper.FindEntryByID(ctx, key, "compaction:"+summary.CompactionID+":checkpoint")
	if err != nil {
		return err
	}
	if !found {
		return ErrInvalidState
	}
	_, err = verifyCompactionReplayTx(ctx, mapper, key, existingCP, summary.CompactionID, summary.Summary, summary.UpToSeq, summary.RetainedToolPrunes)
	return err
}

func appendCompactionCheckpointTx(
	ctx context.Context,
	executor yourbatis.Executor,
	key harnessThreadKey,
	turnUUID *string,
	state *harnessThreadState,
	compactionID string,
	summary string,
	compactedThroughSeq int64,
	retainedToolPrunes []harness.ToolPruneTarget,
	clearTokenAnchor bool,
) (int64, error) {
	if err := harness.ValidateCompactionCheckpoint(summary, compactedThroughSeq, state.CompactedThroughSeq, state.TailSeq); err != nil {
		return 0, ErrInvalidState
	}
	mapper := NewHarnessConversationMapper(executor)
	checkpointID := "compaction:" + uuid.NewString() + ":checkpoint"
	pruneID := "compaction:" + uuid.NewString() + ":tool_prune"
	if compactionID != "" {
		checkpointID = "compaction:" + compactionID + ":checkpoint"
		pruneID = "compaction:" + compactionID + ":tool_prune"
		existing, found, err := mapper.FindEntryByID(ctx, key, checkpointID)
		if err != nil {
			return 0, err
		}
		if found {
			return verifyCompactionReplayTx(ctx, mapper, key, existing, compactionID, summary, compactedThroughSeq, retainedToolPrunes)
		}
	}
	cpData, err := encodeHarnessEntryPayload(harness.EntryKindCompactionCheckpoint, harness.SequencedEntry{
		Checkpoint: &harness.CompactionCheckpointPayload{
			CompactedThroughSeq: compactedThroughSeq,
			Summary:             summary,
			CompactionID:        compactionID,
		},
	})
	if err != nil {
		return 0, err
	}
	prevTail := state.TailSeq
	afterCP, err := appendHarnessEntries(ctx, mapper, key, turnUUID, prevTail, []harnessAppendEntry{{
		ID:   checkpointID,
		Kind: harness.EntryKindCompactionCheckpoint,
		Data: cpData,
	}})
	if err != nil {
		return 0, err
	}
	if afterCP != prevTail+1 {
		return 0, ErrInvalidState
	}
	state.CheckpointSeq = afterCP
	state.CompactedThroughSeq = compactedThroughSeq
	state.TailSeq = afterCP
	validPrunes, err := filterValidToolPruneTargets(retainedToolPrunes, compactedThroughSeq, prevTail)
	if err != nil {
		return 0, err
	}
	if len(validPrunes) > 0 {
		pruneData, err := encodeHarnessEntryPayload(harness.EntryKindToolPrune, harness.SequencedEntry{
			ToolPrune: &harness.ToolPrunePayload{Targets: validPrunes},
		})
		if err != nil {
			return 0, err
		}
		afterPrune, err := appendHarnessEntries(ctx, mapper, key, turnUUID, state.TailSeq, []harnessAppendEntry{{
			ID:   pruneID,
			Kind: harness.EntryKindToolPrune,
			Data: pruneData,
		}})
		if err != nil {
			return 0, err
		}
		if afterPrune != state.TailSeq+1 {
			return 0, ErrInvalidState
		}
		state.TailSeq = afterPrune
	}
	if err := mapper.UpdateWatermarks(ctx, key, harnessWatermarkUpdateParams{
		TailSeq:             state.TailSeq,
		CheckpointSeq:       state.CheckpointSeq,
		CompactedThroughSeq: state.CompactedThroughSeq,
		LatestMessageAt:     state.LatestMessageAt,
		SetLatestMessageNow: state.SetLatestMessageNow,
	}); err != nil {
		return 0, err
	}
	if err := clearCompactionTokenAnchor(ctx, executor, key, state, clearTokenAnchor); err != nil {
		return 0, err
	}
	return state.CheckpointSeq, nil
}

func (s *HarnessConversationStore) ConfirmCompactionCommit(
	ctx context.Context,
	threadID harness.ThreadID,
	compactionID string,
	summary string,
	compactedThroughSeq int64,
	retainedToolPrunes []harness.ToolPruneTarget,
) (bool, error) {
	if compactionID == "" || summary == "" {
		return false, nil
	}
	key := s.key(threadID)
	mapper := s.mapper()
	existing, found, err := mapper.FindEntryByID(ctx, key, "compaction:"+compactionID+":checkpoint")
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if _, err := verifyCompactionReplayTx(ctx, mapper, key, existing, compactionID, summary, compactedThroughSeq, retainedToolPrunes); err != nil {
		if errors.Is(err, ErrInvalidState) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func verifyCompactionReplayTx(
	ctx context.Context,
	mapper HarnessConversationMapper,
	key harnessThreadKey,
	existing harnessSequencedEntryRow,
	compactionID string,
	summary string,
	compactedThroughSeq int64,
	retainedToolPrunes []harness.ToolPruneTarget,
) (int64, error) {
	seq, err := matchCompactionCheckpointRow(existing, compactionID, summary, compactedThroughSeq)
	if err != nil {
		return 0, err
	}
	wantPrunes, err := filterValidToolPruneTargets(retainedToolPrunes, compactedThroughSeq, existing.EntrySeq-1)
	if err != nil {
		return 0, err
	}
	pruneRow, hasPrune, err := mapper.FindEntryByID(ctx, key, "compaction:"+compactionID+":tool_prune")
	if err != nil {
		return 0, err
	}
	if len(wantPrunes) == 0 {
		if hasPrune {
			return 0, ErrInvalidState
		}
		return seq, nil
	}
	if !hasPrune {
		return 0, ErrInvalidState
	}
	item, err := decodeHarnessEntryRow(pruneRow)
	if err != nil {
		return 0, err
	}
	if pruneRow.EntrySeq != seq+1 || item.Kind != harness.EntryKindToolPrune || item.ToolPrune == nil || !slices.Equal(item.ToolPrune.Targets, wantPrunes) {
		return 0, ErrInvalidState
	}
	return seq, nil
}

func matchCompactionCheckpointRow(row harnessSequencedEntryRow, compactionID, summary string, compactedThroughSeq int64) (int64, error) {
	item, err := decodeHarnessEntryRow(row)
	if err != nil {
		return 0, err
	}
	if item.Kind != harness.EntryKindCompactionCheckpoint || item.Checkpoint == nil {
		return 0, ErrInvalidState
	}
	if item.Checkpoint.CompactionID != compactionID || item.Checkpoint.Summary != summary || item.Checkpoint.CompactedThroughSeq != compactedThroughSeq {
		return 0, ErrInvalidState
	}
	return row.EntrySeq, nil
}

func clearCompactionTokenAnchor(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, state *harnessThreadState, clear bool) error {
	if !clear || state.TokenAnchor == nil {
		return nil
	}
	state.TokenAnchor = nil
	return saveHarnessState(ctx, NewHarnessStateMapper(executor), key, *state)
}

func (s HarnessStepSummary) validFor(key harnessThreadKey, events []SessionEvent) bool {
	return key.UUID != "" && string(s.ThreadID) == key.UUID && s.Summary != "" && s.UpToSeq > 0 && len(events) == 1 && events[0].EventType == maevents.ThreadContextCompacted
}
