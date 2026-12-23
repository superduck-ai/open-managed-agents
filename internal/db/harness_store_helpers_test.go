package db

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func (s *HarnessConversationStore) ThreadExists(ctx context.Context, threadID harness.ThreadID) (bool, error) {
	_, found, err := s.mapper().FindThread(ctx, s.key(threadID))
	return found, err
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
	surface, err := harness.FoldSurfaceWithSummaryFormatter(raw, HarnessSummaryMessage)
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

func (s *harnessStore) thread(ctx context.Context, threadID harness.ThreadID) (harnessConversationThread, error) {
	row, _, err := s.mapper().FindThread(ctx, s.key(threadID))
	return row, err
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

func (s *HarnessStateStore) GetMetadata(ctx context.Context, rootThreadID harness.ThreadID) (json.RawMessage, error) {
	state, err := s.readState(ctx, rootThreadID)
	if err != nil {
		return nil, err
	}
	return state.Metadata, nil
}

func (s *HarnessStateStore) AddPendingUserChoice(ctx context.Context, threadID harness.ThreadID, choice harness.UserChoice) error {
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		index := slices.IndexFunc(state.Choices, func(current harness.UserChoice) bool { return current.ID == choice.ID })
		if index < 0 {
			state.Choices = append(state.Choices, choice)
			return
		}
		state.Choices[index] = choice
	})
}

func (s *HarnessStateStore) RemovePendingUserChoice(ctx context.Context, threadID harness.ThreadID, choiceID harness.ChoiceID) error {
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		state.Choices = slices.DeleteFunc(state.Choices, func(choice harness.UserChoice) bool { return choice.ID == choiceID })
	})
}

func (s *HarnessStateStore) GetPendingUserChoices(ctx context.Context, threadID harness.ThreadID) ([]harness.UserChoice, error) {
	state, err := s.readState(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return state.Choices, nil
}

func (s *HarnessStateStore) GetTokenAnchor(ctx context.Context, threadID harness.ThreadID) (*HarnessTokenAnchor, error) {
	state, err := s.readState(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if state.TokenAnchor == nil {
		return nil, nil
	}
	copied := *state.TokenAnchor
	return &copied, nil
}

func (s *HarnessStateStore) SetTokenAnchor(ctx context.Context, threadID harness.ThreadID, anchor *HarnessTokenAnchor) error {
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		if anchor == nil || anchor.EnvelopeDigest == "" {
			state.TokenAnchor = nil
			return
		}
		copied := *anchor
		state.TokenAnchor = &copied
	})
}
