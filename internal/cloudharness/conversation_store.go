package cloudharness

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
)

var ErrInvalidHistoryOrder = errors.New("history bounds must be nonnegative")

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
	return historyRange(s.threads[threadID].messages, startFrom, upTo), nil
}

func historyRange(messages []MessageWithID, startFrom, upTo *int64) []Message {
	end := int64(len(messages))
	if upTo != nil {
		end = min(end, *upTo)
	}
	var start int64
	if startFrom != nil {
		start = min(end, *startFrom)
	}
	result := make([]Message, 0, end-start)
	for _, message := range messages[start:end] {
		result = append(result, message.Message)
	}
	return result
}

func (s *MemoryStore) LoadHistory(_ context.Context, threadID ThreadID) ([]Message, *int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	thread := s.threads[threadID]
	if summary := latestCompactionSummary(thread.summaries, nil); summary != nil {
		history := []Message{summaryMessage(summary.Summary)}
		return append(history, historyRange(thread.messages, &summary.UpToOrder, nil)...), &summary.UpToOrder, nil
	}
	return historyRange(thread.messages, nil, nil), nil, nil
}

func summaryMessage(summary string) UserMessage {
	return UserMessage{Text: "[Compacted conversation summary]\n" + summary}
}

func (s *MemoryStore) hasMessageID(threadID ThreadID, id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.ContainsFunc(s.threads[threadID].messages, func(message MessageWithID) bool { return message.ID == id })
}

func (s *MemoryStore) AppendMessages(_ context.Context, threadID ThreadID, messages []MessageWithID) error {
	if len(messages) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[threadID]
	thread.messages = append(thread.messages, messages...)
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
	if upToOrder < 0 {
		return ErrInvalidHistoryOrder
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[threadID]
	thread.summaries = append(thread.summaries, CompactionSummary{Summary: summary, UpToOrder: upToOrder})
	s.threads[threadID] = thread
	return nil
}

func (s *MemoryStore) LoadLatestCompactionSummaryUpTo(_ context.Context, threadID ThreadID, upToOrder *int64) (*CompactionSummary, error) {
	if upToOrder != nil && *upToOrder < 0 {
		return nil, ErrInvalidHistoryOrder
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return latestCompactionSummary(s.threads[threadID].summaries, upToOrder), nil
}

func latestCompactionSummary(summaries []CompactionSummary, upToOrder *int64) *CompactionSummary {
	for _, summary := range slices.Backward(summaries) {
		if upToOrder == nil || summary.UpToOrder <= *upToOrder {
			return &summary
		}
	}
	return nil
}

func (s *MemoryStore) readThread(threadID ThreadID) memoryThread {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.threads[threadID]
}
