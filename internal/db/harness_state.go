package db

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

type HarnessStateStore struct {
	harnessStore
}

var _ harness.StateStore = (*HarnessStateStore)(nil)

func (d *DB) HarnessState(lease HarnessTurnLease) *HarnessStateStore {
	return &HarnessStateStore{harnessStore: harnessStore{database: d, lease: lease}}
}

type HarnessTokenAnchor struct {
	EnvelopeDigest      string `json:"envelope_digest"`
	HasUsage            bool   `json:"has_usage,omitempty"`
	InputTokens         int64  `json:"input_tokens,omitempty"`
	OutputTokens        int64  `json:"output_tokens,omitempty"`
	CachedInputTokens   int64  `json:"cached_input_tokens,omitempty"`
	CacheCreationTokens int64  `json:"cache_creation_tokens,omitempty"`
	AnchorSurfaceTokens int64  `json:"anchor_surface_tokens"`
	AnchorToolsTokens   int64  `json:"anchor_tools_tokens,omitempty"`
}

type HarnessStepState struct {
	TokenAnchor *HarnessTokenAnchor
}

type harnessThreadState struct {
	TailSeq               int64
	CheckpointSeq         int64
	CompactedThroughSeq   int64
	LatestMessageAt       *time.Time
	PrunedLatestMessageAt *time.Time
	SetLatestMessageNow   bool
	Version               uint64
	Metadata              json.RawMessage
	Choices               []harness.UserChoice
	TokenAnchor           *HarnessTokenAnchor
}

func appendHarnessTransition(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID *string, state harnessThreadState, messages []harness.MessageWithID) error {
	tailSeq, err := appendHarnessMessages(ctx, NewHarnessConversationMapper(executor), key, turnUUID, state.TailSeq, messages)
	if err != nil || tailSeq == state.TailSeq {
		return err
	}
	state.Version++
	state.TailSeq = tailSeq
	state.SetLatestMessageNow = true
	return saveHarnessTransition(ctx, executor, key, state)
}

func lockHarnessThreadState(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey) (harnessThreadState, error) {
	thread, err := NewHarnessConversationMapper(executor).LockThread(ctx, key)
	if err != nil {
		return harnessThreadState{}, mapNoRows(err)
	}
	state, err := loadHarnessThreadState(ctx, NewHarnessStateMapper(executor), key)
	if err != nil {
		return harnessThreadState{}, err
	}
	state.TailSeq = thread.TailSeq
	state.CheckpointSeq = thread.CheckpointSeq
	state.CompactedThroughSeq = thread.CompactedThroughSeq
	state.LatestMessageAt = thread.LatestMessageAt
	state.PrunedLatestMessageAt = thread.PrunedLatestMessageAt
	return state, nil
}

func loadHarnessThreadState(ctx context.Context, mapper HarnessStateMapper, key harnessThreadKey) (harnessThreadState, error) {
	row, found, err := mapper.FindState(ctx, key)
	if err != nil {
		return harnessThreadState{}, err
	}
	if !found {
		return harnessThreadState{}, nil
	}
	state := harnessThreadState{Version: row.Version, TailSeq: row.TailSeq}
	if row.Metadata != nil {
		state.Metadata = json.RawMessage(*row.Metadata)
	}
	if err := json.Unmarshal(row.PendingUserChoices, &state.Choices); err != nil {
		return harnessThreadState{}, err
	}
	if len(row.TokenAnchor) > 0 {
		var anchor HarnessTokenAnchor
		if err := json.Unmarshal(row.TokenAnchor, &anchor); err != nil {
			return harnessThreadState{}, err
		}
		if anchor.EnvelopeDigest != "" {
			state.TokenAnchor = &anchor
		}
	}
	return state, nil
}

func saveHarnessState(ctx context.Context, mapper HarnessStateMapper, key harnessThreadKey, state harnessThreadState) error {
	row := harnessStateRow{Version: state.Version}
	if len(state.Metadata) != 0 {
		row.Metadata = new(string(state.Metadata))
	}
	if state.Choices == nil {
		state.Choices = []harness.UserChoice{}
	}
	choices, err := json.Marshal(state.Choices)
	if err != nil {
		return err
	}
	row.PendingUserChoices = choices
	if state.TokenAnchor == nil || state.TokenAnchor.EnvelopeDigest == "" {
		row.TokenAnchor = json.RawMessage(`{}`)
	} else {
		encodedAnchor, err := json.Marshal(state.TokenAnchor)
		if err != nil {
			return err
		}
		row.TokenAnchor = encodedAnchor
	}
	return mapper.SaveState(ctx, key, row)
}

func saveHarnessTransition(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, state harnessThreadState) error {
	if err := NewHarnessConversationMapper(executor).UpdateWatermarks(ctx, key, harnessWatermarkUpdateParams{
		TailSeq:             state.TailSeq,
		CheckpointSeq:       state.CheckpointSeq,
		CompactedThroughSeq: state.CompactedThroughSeq,
		LatestMessageAt:     state.LatestMessageAt,
		SetLatestMessageNow: state.SetLatestMessageNow,
	}); err != nil {
		return err
	}
	return saveHarnessState(ctx, NewHarnessStateMapper(executor), key, state)
}

func (s *HarnessStateStore) readState(ctx context.Context, threadID harness.ThreadID) (harnessThreadState, error) {
	return loadHarnessThreadState(ctx, NewHarnessStateMapper(s.database.mapperDB), s.key(threadID))
}

func (s *HarnessStateStore) updateState(ctx context.Context, threadID harness.ThreadID, mutate func(*harnessThreadState)) error {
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
		mutate(&state)
		return saveHarnessState(ctx, NewHarnessStateMapper(executor), key, state)
	})
}

func (s *HarnessStateStore) GetMetadata(ctx context.Context, rootThreadID harness.ThreadID) (json.RawMessage, error) {
	state, err := s.readState(ctx, rootThreadID)
	if err != nil {
		return nil, err
	}
	return state.Metadata, nil
}

func (s *HarnessStateStore) SetMetadata(ctx context.Context, rootThreadID harness.ThreadID, metadata json.RawMessage) error {
	if !json.Valid(metadata) {
		return errors.New("metadata must contain valid JSON")
	}
	return s.updateState(ctx, rootThreadID, func(state *harnessThreadState) { state.Metadata = metadata })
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

func (s *HarnessStateStore) IsThreadStopped(context.Context, harness.ThreadID) (bool, error) {
	return false, nil
}

func (s *HarnessStateStore) GetStepState(ctx context.Context, threadID harness.ThreadID) (HarnessStepState, error) {
	state, err := s.readState(ctx, threadID)
	if err != nil {
		return HarnessStepState{}, err
	}
	out := HarnessStepState{}
	if state.TokenAnchor != nil {
		copied := *state.TokenAnchor
		out.TokenAnchor = &copied
	}
	return out, nil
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
