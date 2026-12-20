package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

type HarnessConversationStore struct {
	harnessStore
}

type harnessStore struct {
	database *DB
	lease    HarnessTurnLease
}

type harnessAppendEntry struct {
	ID   string
	Kind harness.EntryKind
	Data string
}

var _ harness.ConversationStore = (*HarnessConversationStore)(nil)

func (d *DB) HarnessConversation(lease HarnessTurnLease) *HarnessConversationStore {
	return &HarnessConversationStore{harnessStore: harnessStore{database: d, lease: lease.normalized()}}
}

func (r HarnessTurnRef) conversationScope() harnessConversationScope {
	return harnessConversationScope{OrganizationUUID: r.OrganizationUUID, WorkspaceUUID: r.WorkspaceUUID, SessionUUID: r.SessionUUID}
}

func (s *harnessStore) key(threadID harness.ThreadID) harnessThreadKey {
	return harnessThreadKey{Scope: s.lease.Ref.conversationScope(), UUID: string(threadID)}
}

func (s *harnessStore) turnUUID() *string {
	if s.lease.Epoch == 0 {
		return nil
	}
	return &s.lease.Ref.UUID
}

func (s *harnessStore) mapper() HarnessConversationMapper {
	return NewHarnessConversationMapper(s.database.mapperDB)
}

func (s *harnessStore) transaction(ctx context.Context, apply func(yourbatis.Executor) error) error {
	return s.database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		if s.lease.Epoch != 0 {
			if err := lockHarnessConversationLease(ctx, NewCloudHarnessMapper(executor), s.lease); err != nil {
				return err
			}
		}
		return apply(executor)
	})
}

func (s *HarnessConversationStore) write(ctx context.Context, apply func(HarnessConversationMapper) error) error {
	return s.transaction(ctx, func(executor yourbatis.Executor) error {
		return apply(NewHarnessConversationMapper(executor))
	})
}

func lockHarnessConversationLease(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease) error {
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
	if !found || row.State != "running" || row.WorkerEpoch != lease.Epoch {
		return ErrWorkerEpochMismatch
	}
	return nil
}

func (s *HarnessConversationStore) EnsureRootThread(ctx context.Context, threadID harness.ThreadID) error {
	return s.write(ctx, func(mapper HarnessConversationMapper) error {
		_, err := mapper.EnsureRoot(ctx, s.key(threadID))
		return err
	})
}

func (s *HarnessConversationStore) ThreadExists(ctx context.Context, threadID harness.ThreadID) (bool, error) {
	_, found, err := s.mapper().FindThread(ctx, s.key(threadID))
	return found, err
}

func (s *HarnessConversationStore) HasMessageID(ctx context.Context, threadID harness.ThreadID, messageID string) (bool, error) {
	return s.mapper().HasVisibleMessageID(ctx, s.key(threadID), messageID)
}

func (s *HarnessConversationStore) HasEntryID(ctx context.Context, threadID harness.ThreadID, entryID string) (bool, error) {
	return s.mapper().HasEntryID(ctx, s.key(threadID), entryID)
}

func (s *HarnessConversationStore) LoadHistoryUpTo(ctx context.Context, threadID harness.ThreadID, startFrom, upTo *int64) ([]harness.Message, error) {
	if (startFrom != nil && *startFrom < 0) || (upTo != nil && *upTo < 0) {
		return nil, harness.ErrInvalidHistoryOrder
	}
	thread, found, err := s.mapper().FindThread(ctx, s.key(threadID))
	if err != nil {
		return nil, err
	}
	if found && thread.PrunedThroughSeq > 0 {
		if startFrom == nil || *startFrom < thread.PrunedThroughSeq || (upTo != nil && *upTo <= thread.PrunedThroughSeq) {
			return nil, harness.ErrHistoryPruned
		}
	}
	entries, err := s.LoadSequencedEntriesRange(ctx, threadID, nil, upTo)
	if err != nil {
		return nil, err
	}
	raw := make([]harness.SequencedEntry, len(entries))
	for i, item := range entries {
		raw[i] = item.Entry
	}
	surface, err := harness.FoldSurfaceWithSummaryFormatter(raw, harnessSummaryMessage)
	if err != nil {
		return nil, err
	}
	var start int64
	if startFrom != nil {
		start = *startFrom
	}
	messages := make([]harness.Message, 0, len(surface.Messages))
	for i, seq := range surface.EntrySeqs {
		if i == 0 && surface.CheckpointSeq > 0 {
			continue
		}
		if seq <= start {
			continue
		}
		if upTo != nil && seq > *upTo {
			continue
		}
		messages = append(messages, surface.Messages[i])
	}
	return messages, nil
}

func (s *HarnessConversationStore) AppendMessages(ctx context.Context, threadID harness.ThreadID, messages []harness.MessageWithID) error {
	if len(messages) == 0 {
		return nil
	}
	return s.transaction(ctx, func(executor yourbatis.Executor) error {
		key := s.key(threadID)
		mapper := NewHarnessConversationMapper(executor)
		if _, err := mapper.EnsureRoot(ctx, key); err != nil {
			return err
		}
		state, err := lockHarnessThreadState(ctx, executor, key)
		if err != nil {
			return err
		}
		return appendHarnessTransition(ctx, executor, key, s.turnUUID(), state, messages)
	})
}

func appendHarnessMessages(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, turnUUID *string, baseSeq int64, messages []harness.MessageWithID) (int64, error) {
	entries := make([]harnessAppendEntry, 0, len(messages))
	uniqueIDs := make([]string, 0, len(messages))
	seen := make(map[string]bool, len(messages))
	for _, message := range messages {
		if message.ID == "" {
			return baseSeq, errors.New("harness conversation message ID is required")
		}
		if seen[message.ID] {
			continue
		}
		seen[message.ID] = true
		data, err := encodeHarnessMessage(message.Message)
		if err != nil {
			return baseSeq, err
		}
		entries = append(entries, harnessAppendEntry{
			ID:   message.ID,
			Kind: harness.EntryKindMessage,
			Data: data,
		})
		uniqueIDs = append(uniqueIDs, message.ID)
	}
	nextSeq, err := appendHarnessEntries(ctx, mapper, key, turnUUID, baseSeq, entries)
	if err != nil {
		return baseSeq, err
	}
	if nextSeq-baseSeq < int64(len(uniqueIDs)) {
		if err := validateSkippedMessageIDs(ctx, mapper, key, uniqueIDs); err != nil {
			return baseSeq, err
		}
	}
	return nextSeq, nil
}

func validateSkippedMessageIDs(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, uniqueIDs []string) error {
	if len(uniqueIDs) == 0 {
		return nil
	}
	invalid, err := mapper.HasInvalidMessageID(ctx, key, uniqueIDs)
	if err != nil {
		return err
	}
	if invalid {
		return ErrInvalidState
	}
	return nil
}

func appendHarnessEntries(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, turnUUID *string, baseSeq int64, entries []harnessAppendEntry) (int64, error) {
	for batch := range slices.Chunk(entries, 64) {
		ids := make([]string, 0, len(batch))
		kinds := make([]string, 0, len(batch))
		payloads := make([]string, 0, len(batch))
		seen := make(map[string]bool, len(batch))
		for _, entry := range batch {
			if entry.ID == "" {
				return baseSeq, errors.New("harness conversation entry ID is required")
			}
			if !harness.ValidEntryKind(entry.Kind) {
				return baseSeq, fmt.Errorf("%w: invalid kind %q", harness.ErrInvalidEntryPayload, entry.Kind)
			}
			if !seen[entry.ID] {
				ids = append(ids, entry.ID)
				kinds = append(kinds, string(entry.Kind))
				payloads = append(payloads, entry.Data)
				seen[entry.ID] = true
			}
		}
		written, err := mapper.AppendEntries(ctx, key, turnUUID, ids, kinds, payloads, baseSeq)
		if err != nil {
			return baseSeq, err
		}
		baseSeq += written
	}
	return baseSeq, nil
}

func (s *HarnessConversationStore) RecordImageOffloads(ctx context.Context, threadID harness.ThreadID, targets []harness.ImageOffloadTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return s.transaction(ctx, func(executor yourbatis.Executor) error {
		key := s.key(threadID)
		mapper := NewHarnessConversationMapper(executor)
		state, err := lockHarnessThreadState(ctx, executor, key)
		if err != nil {
			return err
		}
		valid := filterValidImageOffloadTargets(targets, state.CompactedThroughSeq, state.TailSeq)
		if len(valid) == 0 {
			return nil
		}
		data, err := encodeHarnessEntryPayload(harness.EntryKindImageOffload, harness.SequencedEntry{
			ImageOffload: &harness.ImageOffloadPayload{Targets: valid},
		})
		if err != nil {
			return err
		}
		nextSeq, err := appendHarnessEntries(ctx, mapper, key, s.turnUUID(), state.TailSeq, []harnessAppendEntry{{
			ID:   "image_offload:" + uuid.NewString(),
			Kind: harness.EntryKindImageOffload,
			Data: data,
		}})
		if err != nil || nextSeq == state.TailSeq {
			return err
		}
		state.TailSeq = nextSeq
		return mapper.UpdateWatermarks(ctx, key, harnessWatermarkUpdateParams{
			TailSeq:             state.TailSeq,
			CheckpointSeq:       state.CheckpointSeq,
			CompactedThroughSeq: state.CompactedThroughSeq,
			LatestMessageAt:     state.LatestMessageAt,
		})
	})
}

func (s *HarnessConversationStore) RecordToolPrunes(ctx context.Context, threadID harness.ThreadID, targets []harness.ToolPruneTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return s.transaction(ctx, func(executor yourbatis.Executor) error {
		key := s.key(threadID)
		mapper := NewHarnessConversationMapper(executor)
		state, err := lockHarnessThreadState(ctx, executor, key)
		if err != nil {
			return err
		}
		valid, err := filterValidToolPruneTargets(targets, state.CompactedThroughSeq, state.TailSeq)
		if err != nil {
			return err
		}
		if len(valid) == 0 {
			return nil
		}
		data, err := encodeHarnessEntryPayload(harness.EntryKindToolPrune, harness.SequencedEntry{
			ToolPrune: &harness.ToolPrunePayload{Targets: valid},
		})
		if err != nil {
			return err
		}
		nextSeq, err := appendHarnessEntries(ctx, mapper, key, s.turnUUID(), state.TailSeq, []harnessAppendEntry{{
			ID:   "tool_prune:" + uuid.NewString(),
			Kind: harness.EntryKindToolPrune,
			Data: data,
		}})
		if err != nil || nextSeq == state.TailSeq {
			return err
		}
		state.TailSeq = nextSeq
		return mapper.UpdateWatermarks(ctx, key, harnessWatermarkUpdateParams{
			TailSeq:             state.TailSeq,
			CheckpointSeq:       state.CheckpointSeq,
			CompactedThroughSeq: state.CompactedThroughSeq,
			LatestMessageAt:     state.LatestMessageAt,
		})
	})
}

func filterValidImageOffloadTargets(targets []harness.ImageOffloadTarget, cut, tailSeq int64) []harness.ImageOffloadTarget {
	out := make([]harness.ImageOffloadTarget, 0, len(targets))
	for _, target := range targets {
		if target.EntrySeq <= cut || target.EntrySeq > tailSeq || len(target.ImageIndexes) == 0 {
			continue
		}
		out = append(out, harness.ImageOffloadTarget{
			EntrySeq:     target.EntrySeq,
			ImageIndexes: slices.Clone(target.ImageIndexes),
		})
	}
	return out
}

func filterValidToolPruneTargets(targets []harness.ToolPruneTarget, cut, tailSeq int64) ([]harness.ToolPruneTarget, error) {
	out := make([]harness.ToolPruneTarget, 0, len(targets))
	for _, target := range targets {
		if err := harness.ValidateToolPruneTarget(target); err != nil {
			return nil, ErrInvalidState
		}
		if target.EntrySeq <= cut || target.EntrySeq > tailSeq {
			continue
		}
		if target.Marker == "" {
			target.Marker = harness.DefaultToolPruneMarker
		}
		if target.PrunerVersion == 0 {
			target.PrunerVersion = harness.CurrentToolPruneVersion
		}
		out = append(out, target)
	}
	return out, nil
}

func (s *HarnessConversationStore) SpawnThread(ctx context.Context, parentThreadID harness.ThreadID, callID harness.ToolCallID) (harness.ThreadID, error) {
	child := harness.ThreadID(uuid.NewString())
	err := s.write(ctx, func(mapper HarnessConversationMapper) error {
		return insertSpawnedHarnessThread(ctx, mapper, s.key(child), string(parentThreadID), callID)
	})
	if err != nil {
		return "", err
	}
	return child, nil
}

func insertSpawnedHarnessThread(ctx context.Context, mapper HarnessConversationMapper, child harnessThreadKey, parentUUID string, callID harness.ToolCallID) error {
	parent, err := mapper.LockThread(ctx, harnessThreadKey{Scope: child.Scope, UUID: parentUUID})
	if err != nil {
		return mapNoRows(err)
	}
	return mapper.InsertThread(ctx, child, harnessConversationThread{
		RootThreadUUID: parent.RootThreadUUID, ParentThreadUUID: &parent.ThreadUUID,
		SpawnEntrySeq: new(int64(0)), SpawnToolCallID: new(string(callID)),
	})
}

func (s *harnessStore) thread(ctx context.Context, threadID harness.ThreadID) (harnessConversationThread, error) {
	row, _, err := s.mapper().FindThread(ctx, s.key(threadID))
	return row, err
}

func (s *HarnessConversationStore) IsThreadClosed(ctx context.Context, threadID harness.ThreadID) (bool, error) {
	row, err := s.thread(ctx, threadID)
	return row.Closed, err
}

func (s *HarnessConversationStore) CloseThread(ctx context.Context, threadID harness.ThreadID) error {
	return s.write(ctx, func(mapper HarnessConversationMapper) error { return mapper.CloseThread(ctx, s.key(threadID)) })
}

func (s *HarnessConversationStore) GetThreadParentInfo(ctx context.Context, threadID harness.ThreadID) (*harness.ThreadParentInfo, error) {
	row, err := s.thread(ctx, threadID)
	if err != nil || row.ParentThreadUUID == nil || row.SpawnToolCallID == nil {
		return nil, err
	}
	return &harness.ThreadParentInfo{ThreadID: harness.ThreadID(*row.ParentThreadUUID), ToolCallID: harness.ToolCallID(*row.SpawnToolCallID)}, nil
}

func (s *HarnessConversationStore) GetAncestorChain(ctx context.Context, threadID harness.ThreadID) ([]harness.Ancestor, error) {
	var chain []harness.Ancestor
	for {
		row, err := s.thread(ctx, threadID)
		if err != nil {
			return nil, err
		}
		if row.ParentThreadUUID == nil {
			break
		}
		threadID = harness.ThreadID(*row.ParentThreadUUID)
		chain = append(chain, harness.Ancestor{ThreadID: threadID})
	}
	slices.Reverse(chain)
	return chain, nil
}

func (s *HarnessConversationStore) MarkThreadAsCompaction(ctx context.Context, threadID harness.ThreadID) error {
	return s.write(ctx, func(mapper HarnessConversationMapper) error { return mapper.MarkCompaction(ctx, s.key(threadID)) })
}

func (s *HarnessConversationStore) IsCompactionThread(ctx context.Context, threadID harness.ThreadID) (bool, error) {
	row, err := s.thread(ctx, threadID)
	return row.Compaction, err
}

func (s *HarnessConversationStore) SaveCompactionSummary(ctx context.Context, threadID harness.ThreadID, summary string, upToOrder int64) error {
	if upToOrder < 0 || summary == "" {
		return harness.ErrInvalidHistoryOrder
	}
	return s.transaction(ctx, func(executor yourbatis.Executor) error {
		key := s.key(threadID)
		state, err := lockHarnessThreadState(ctx, executor, key)
		if err != nil {
			return err
		}
		_, err = appendCompactionCheckpointTx(ctx, executor, key, s.turnUUID(), &state, "", summary, upToOrder, nil, false)
		return err
	})
}

func decodeCheckpointSummary(row harnessSequencedEntryRow) (*harness.CompactionSummary, error) {
	item, err := decodeHarnessEntryRow(row)
	if err != nil {
		return nil, err
	}
	if item.Checkpoint == nil {
		return nil, ErrInvalidState
	}
	return &harness.CompactionSummary{
		Summary:   item.Checkpoint.Summary,
		UpToOrder: item.Checkpoint.CompactedThroughSeq,
	}, nil
}

func (s *HarnessConversationStore) LoadLatestCompactionSummaryUpTo(ctx context.Context, threadID harness.ThreadID, upToOrder *int64) (*harness.CompactionSummary, error) {
	if upToOrder != nil && *upToOrder < 0 {
		return nil, harness.ErrInvalidHistoryOrder
	}
	if upToOrder == nil {
		row, found, err := s.mapper().FindLatestCheckpoint(ctx, s.key(threadID))
		if err != nil || !found {
			return nil, err
		}
		return decodeCheckpointSummary(row)
	}
	thread, found, err := s.mapper().FindThread(ctx, s.key(threadID))
	if err != nil {
		return nil, err
	}
	if found && thread.PrunedThroughSeq > 0 && *upToOrder <= thread.PrunedThroughSeq {
		return nil, harness.ErrHistoryPruned
	}
	rows, err := s.mapper().ListCheckpointsDesc(ctx, s.key(threadID))
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		summary, err := decodeCheckpointSummary(row)
		if err != nil {
			return nil, err
		}
		if summary.UpToOrder <= *upToOrder {
			return summary, nil
		}
	}
	return nil, nil
}

func deleteHarnessConversation(ctx context.Context, executor yourbatis.Executor, session Session) error {
	mapper := NewHarnessConversationMapper(executor)
	scope := harnessConversationScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID}
	if err := NewCloudHarnessMapper(executor).DeleteToolCalls(ctx, scope); err != nil {
		return err
	}
	if err := NewHarnessSandboxProvisionMapper(executor).DeleteBySession(ctx, session.UUID); err != nil {
		return err
	}
	if err := NewHarnessMCPMapper(executor).DeleteSessionCatalogs(ctx, session.UUID); err != nil {
		return err
	}
	if err := mapper.AllowSessionHistoryDelete(ctx); err != nil {
		return err
	}
	if err := mapper.DeleteHistory(ctx, scope); err != nil {
		return err
	}
	if err := NewHarnessStateMapper(executor).DeleteStates(ctx, scope); err != nil {
		return err
	}
	if err := mapper.DeleteThreads(ctx, scope); err != nil {
		return err
	}
	return markSessionHarnessSegmentsDeleting(ctx, executor, session.UUID)
}
