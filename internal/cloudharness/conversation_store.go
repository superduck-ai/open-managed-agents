package cloudharness

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
)

var (
	ErrInvalidHistoryOrder = errors.New("history bounds must be nonnegative")
	ErrHistoryPruned       = errors.New("requested history range has been pruned")
)

func (s *MemoryStore) EnsureRootThread(_ context.Context, threadID ThreadID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[threadID]
	if thread.exists {
		return nil
	}
	thread.exists = true
	s.threads[threadID] = thread
	return nil
}

func (s *MemoryStore) ThreadExists(_ context.Context, threadID ThreadID) (bool, error) {
	return s.readThread(threadID).exists, nil
}

func (s *MemoryStore) LoadHistoryUpTo(_ context.Context, threadID ThreadID, startFrom, upTo *int64) ([]Message, error) {
	if (startFrom != nil && *startFrom < 0) || (upTo != nil && *upTo < 0) {
		return nil, ErrInvalidHistoryOrder
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return historyRange(s.threads[threadID].entries, startFrom, upTo)
}

func historyRange(entries []SequencedEntry, startFrom, upTo *int64) ([]Message, error) {
	prefix := entries
	if upTo != nil {
		prefix = make([]SequencedEntry, 0, len(entries))
		for _, entry := range entries {
			if entry.Seq <= *upTo {
				prefix = append(prefix, entry)
			}
		}
	}
	surface, err := FoldSurface(prefix)
	if err != nil {
		return nil, err
	}
	var start int64
	if startFrom != nil {
		start = *startFrom
	}
	result := make([]Message, 0, len(surface.Messages))
	for i, seq := range surface.EntrySeqs {
		if i == 0 && surface.CheckpointSeq > 0 {
			continue
		}
		if seq <= start {
			continue
		}
		result = append(result, surface.Messages[i])
	}
	return result, nil
}

func (s *MemoryStore) LoadHistory(_ context.Context, threadID ThreadID) ([]Message, *int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	surface, err := FoldSurface(s.threads[threadID].entries)
	if err != nil {
		return nil, nil, err
	}
	if surface.CheckpointSeq > 0 {
		compacted := surface.CompactedThroughSeq
		return surface.Messages, &compacted, nil
	}
	return surface.Messages, nil, nil
}

func summaryMessage(summary string) UserMessage {
	return SummaryMessage(summary)
}

func (s *MemoryStore) AppendMessages(_ context.Context, threadID ThreadID, messages []MessageWithID) error {
	if len(messages) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[threadID]
	discarded := make(map[string]bool)
	existingByID := make(map[string]SequencedEntry, len(thread.entries))
	for _, entry := range thread.entries {
		if entry.ID != "" {
			existingByID[entry.ID] = entry
		}
		if entry.Kind == EntryKindTurnDiscarded && entry.TurnDiscarded != nil && entry.TurnDiscarded.TurnUUID != "" {
			discarded[entry.TurnDiscarded.TurnUUID] = true
		}
	}
	nextSeq := int64(len(thread.entries))
	toAppend := make([]SequencedEntry, 0, len(messages))
	batchIDs := make(map[string]bool, len(messages))
	for _, msg := range messages {
		if msg.ID == "" {
			return fmt.Errorf("%w: message id is required", ErrInvalidEntryPayload)
		}
		if existing, ok := existingByID[msg.ID]; ok {
			if existing.Kind != EntryKindMessage || (existing.TurnUUID != "" && discarded[existing.TurnUUID]) {
				return fmt.Errorf("%w: message id %q cannot be reused", ErrInvalidEntryPayload, msg.ID)
			}
			continue
		}
		if batchIDs[msg.ID] {
			continue
		}
		batchIDs[msg.ID] = true
		nextSeq++
		toAppend = append(toAppend, SequencedEntry{
			Seq:     nextSeq,
			ID:      msg.ID,
			Kind:    EntryKindMessage,
			Message: msg.Message,
		})
	}
	thread.entries = append(thread.entries, toAppend...)
	s.threads[threadID] = thread
	return nil
}

func (s *MemoryStore) SpawnThread(_ context.Context, parentThreadID ThreadID, spawnToolCallID ToolCallID) (ThreadID, error) {
	thread := memoryThread{
		exists: true,
		parent: &ThreadParentInfo{ThreadID: parentThreadID, ToolCallID: spawnToolCallID},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := ThreadID(rand.Text())
	s.threads[id] = thread
	return id, nil
}

func (s *MemoryStore) IsThreadClosed(_ context.Context, threadID ThreadID) (bool, error) {
	return s.readThread(threadID).closed, nil
}

func (s *MemoryStore) CloseThread(_ context.Context, threadID ThreadID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if thread := s.threads[threadID]; thread.exists {
		thread.closed = true
		s.threads[threadID] = thread
	}
	return nil
}

func (s *MemoryStore) GetThreadParentInfo(_ context.Context, threadID ThreadID) (*ThreadParentInfo, error) {
	if parent := s.readThread(threadID).parent; parent != nil {
		return new(*parent), nil
	}
	return nil, nil
}

func (s *MemoryStore) GetAncestorChain(_ context.Context, threadID ThreadID) ([]Ancestor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ancestorChain(threadID), nil
}

func (s *MemoryStore) ancestorChain(threadID ThreadID) []Ancestor {
	var ancestors []Ancestor
	for thread := s.threads[threadID]; thread.parent != nil; thread = s.threads[thread.parent.ThreadID] {
		ancestors = append(ancestors, Ancestor{ThreadID: thread.parent.ThreadID})
	}
	slices.Reverse(ancestors)
	return ancestors
}

func (s *MemoryStore) MarkThreadAsCompaction(_ context.Context, threadID ThreadID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if thread := s.threads[threadID]; thread.exists {
		thread.compaction = true
		s.threads[threadID] = thread
	}
	return nil
}

func (s *MemoryStore) IsCompactionThread(_ context.Context, threadID ThreadID) (bool, error) {
	return s.readThread(threadID).compaction, nil
}

func (s *MemoryStore) SaveCompactionSummary(_ context.Context, threadID ThreadID, summary string, upToOrder int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[threadID]
	var tailSeq, prevCut int64
	if n := len(thread.entries); n > 0 {
		tailSeq = thread.entries[n-1].Seq
	}
	if prev := latestCompactionSummary(thread.entries, nil); prev != nil {
		prevCut = prev.UpToOrder
	}
	if err := ValidateCompactionCheckpoint(summary, upToOrder, prevCut, tailSeq); err != nil {
		return err
	}
	nextSeq := tailSeq + 1
	thread.entries = append(thread.entries, SequencedEntry{
		Seq:  nextSeq,
		Kind: EntryKindCompactionCheckpoint,
		Checkpoint: &CompactionCheckpointPayload{
			CompactedThroughSeq: upToOrder,
			Summary:             summary,
		},
	})
	s.threads[threadID] = thread
	return nil
}

func (s *MemoryStore) LoadLatestCompactionSummaryUpTo(_ context.Context, threadID ThreadID, upToOrder *int64) (*CompactionSummary, error) {
	if upToOrder != nil && *upToOrder < 0 {
		return nil, ErrInvalidHistoryOrder
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return latestCompactionSummary(s.threads[threadID].entries, upToOrder), nil
}

func latestCompactionSummary(entries []SequencedEntry, upToOrder *int64) *CompactionSummary {
	for _, entry := range slices.Backward(entries) {
		if entry.Kind != EntryKindCompactionCheckpoint || entry.Checkpoint == nil {
			continue
		}
		if upToOrder == nil || entry.Checkpoint.CompactedThroughSeq <= *upToOrder {
			return &CompactionSummary{
				Summary:   entry.Checkpoint.Summary,
				UpToOrder: entry.Checkpoint.CompactedThroughSeq,
			}
		}
	}
	return nil
}

func (s *MemoryStore) readThread(threadID ThreadID) memoryThread {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.threads[threadID]
}
