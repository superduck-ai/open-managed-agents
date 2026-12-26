package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

type HarnessStateStore struct {
	harnessStore
}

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
	return appendHarnessTransitionWithEvents(ctx, executor, key, turnUUID, state, messages, nil)
}

func appendHarnessTransitionWithEvents(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID *string, state harnessThreadState, messages []harness.MessageWithID, events []harness.SequencedEntry) error {
	mapper := NewHarnessConversationMapper(executor)
	tailSeq, err := appendHarnessMessages(ctx, mapper, key, turnUUID, state.TailSeq, messages)
	if err != nil {
		return err
	}
	if len(events) > 0 {
		tailSeq, err = appendHistoryEvents(ctx, mapper, key, turnUUID, tailSeq, events)
		if err != nil {
			return err
		}
	}
	if tailSeq == state.TailSeq {
		return nil
	}
	state.Version++
	state.TailSeq = tailSeq
	state.SetLatestMessageNow = true
	return saveHarnessTransition(ctx, executor, key, state)
}

func lockHarnessThreadState(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey) (harnessThreadState, error) {
	row, err := NewHarnessStateMapper(executor).LockState(ctx, key)
	if err != nil {
		return harnessThreadState{}, mapNoRows(err)
	}
	state, err := decodeHarnessStateRow(harnessStateRow{
		TailSeq:            row.TailSeq,
		Version:            row.Version,
		Metadata:           row.Metadata,
		PendingUserChoices: row.PendingUserChoices,
		TokenAnchor:        row.TokenAnchor,
	})
	if err != nil {
		return harnessThreadState{}, err
	}
	state.CheckpointSeq = row.CheckpointSeq
	state.CompactedThroughSeq = row.CompactedThroughSeq
	state.LatestMessageAt = row.LatestMessageAt
	state.PrunedLatestMessageAt = row.PrunedLatestMessageAt
	return state, nil
}

func decodeHarnessStateRow(row harnessStateRow) (harnessThreadState, error) {
	state := harnessThreadState{Version: row.Version, TailSeq: row.TailSeq}
	if row.Metadata != nil {
		state.Metadata = json.RawMessage(*row.Metadata)
	}
	if err := json.Unmarshal(row.PendingUserChoices, &state.Choices); err != nil {
		return harnessThreadState{}, err
	}
	anchor, err := decodeHarnessTokenAnchor(row.TokenAnchor)
	if err != nil {
		return harnessThreadState{}, err
	}
	state.TokenAnchor = anchor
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
	return decodeHarnessStateRow(row)
}

func decodeHarnessTokenAnchor(raw json.RawMessage) (*HarnessTokenAnchor, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var anchor HarnessTokenAnchor
	if err := json.Unmarshal(raw, &anchor); err != nil {
		return nil, err
	}
	if anchor.EnvelopeDigest == "" {
		return nil, nil
	}
	return &anchor, nil
}

func encodeHarnessStateRow(state harnessThreadState) (harnessStateRow, error) {
	row := harnessStateRow{Version: state.Version}
	if len(state.Metadata) != 0 {
		row.Metadata = new(string(state.Metadata))
	}
	if state.Choices == nil {
		state.Choices = []harness.UserChoice{}
	}
	choices, err := json.Marshal(state.Choices)
	if err != nil {
		return harnessStateRow{}, err
	}
	row.PendingUserChoices = choices
	if state.TokenAnchor == nil || state.TokenAnchor.EnvelopeDigest == "" {
		row.TokenAnchor = json.RawMessage(`{}`)
	} else {
		encodedAnchor, err := json.Marshal(state.TokenAnchor)
		if err != nil {
			return harnessStateRow{}, err
		}
		row.TokenAnchor = encodedAnchor
	}
	return row, nil
}

func saveHarnessState(ctx context.Context, mapper HarnessStateMapper, key harnessThreadKey, state harnessThreadState) error {
	row, err := encodeHarnessStateRow(state)
	if err != nil {
		return err
	}
	return mapper.SaveState(ctx, key, row)
}

func saveHarnessTransition(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, state harnessThreadState) error {
	row, err := encodeHarnessStateRow(state)
	if err != nil {
		return err
	}
	return NewHarnessConversationMapper(executor).SaveTransition(ctx, key, harnessWatermarkUpdateParams{
		TailSeq:             state.TailSeq,
		CheckpointSeq:       state.CheckpointSeq,
		CompactedThroughSeq: state.CompactedThroughSeq,
		LatestMessageAt:     state.LatestMessageAt,
		SetLatestMessageNow: state.SetLatestMessageNow,
	}, row)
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

func (s *HarnessStateStore) SetMetadata(ctx context.Context, rootThreadID harness.ThreadID, metadata json.RawMessage) error {
	if !json.Valid(metadata) {
		return errors.New("metadata must contain valid JSON")
	}
	return s.updateState(ctx, rootThreadID, func(state *harnessThreadState) { state.Metadata = metadata })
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
