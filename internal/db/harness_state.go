package db

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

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

type HarnessImageOffloadTarget struct {
	MessageSeq   int64 `json:"seq"`
	ImageIndexes []int `json:"image_indexes"`
}

type HarnessToolPruneTarget struct {
	MessageSeq int64  `json:"seq"`
	CallID     string `json:"call_id,omitempty"`
	HeadChars  int    `json:"head_chars"`
	TailChars  int    `json:"tail_chars"`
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
	ImageOffloads []HarnessImageOffloadTarget
	ToolPrunes    []HarnessToolPruneTarget
	TokenAnchor   *HarnessTokenAnchor
}

type harnessThreadState struct {
	MessageCount  int64
	Version       uint64
	Metadata      json.RawMessage
	Choices       []harness.UserChoice
	ImageOffloads []HarnessImageOffloadTarget
	ToolPrunes    []HarnessToolPruneTarget
	TokenAnchor   *HarnessTokenAnchor
}

func appendHarnessTransition(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID *string, state harnessThreadState, messages []harness.MessageWithID) error {
	count, err := appendHarnessMessages(ctx, NewHarnessConversationMapper(executor), key, turnUUID, state.MessageCount, messages)
	if err != nil || count == state.MessageCount {
		return err
	}
	state.Version++
	state.MessageCount = count
	return saveHarnessTransition(ctx, executor, key, state)
}

func lockHarnessThreadState(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey) (harnessThreadState, error) {
	if _, err := NewHarnessConversationMapper(executor).LockThread(ctx, key); err != nil {
		return harnessThreadState{}, mapNoRows(err)
	}
	return loadHarnessThreadState(ctx, NewHarnessStateMapper(executor), key)
}

func loadHarnessThreadState(ctx context.Context, mapper HarnessStateMapper, key harnessThreadKey) (harnessThreadState, error) {
	row, found, err := mapper.FindState(ctx, key)
	if err != nil {
		return harnessThreadState{}, err
	}
	if !found {
		return harnessThreadState{}, nil
	}
	state := harnessThreadState{Version: row.Version, MessageCount: row.MessageCount}
	if row.Metadata != nil {
		state.Metadata = json.RawMessage(*row.Metadata)
	}
	if err := json.Unmarshal(row.PendingUserChoices, &state.Choices); err != nil {
		return harnessThreadState{}, err
	}
	if len(row.ImageOffloads) > 0 {
		if err := json.Unmarshal(row.ImageOffloads, &state.ImageOffloads); err != nil {
			return harnessThreadState{}, err
		}
	}
	if len(row.ToolPrunes) > 0 {
		if err := json.Unmarshal(row.ToolPrunes, &state.ToolPrunes); err != nil {
			return harnessThreadState{}, err
		}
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
	if state.ImageOffloads == nil {
		state.ImageOffloads = []HarnessImageOffloadTarget{}
	}
	offloads, err := json.Marshal(state.ImageOffloads)
	if err != nil {
		return err
	}
	row.ImageOffloads = offloads
	if state.ToolPrunes == nil {
		state.ToolPrunes = []HarnessToolPruneTarget{}
	}
	prunes, err := json.Marshal(state.ToolPrunes)
	if err != nil {
		return err
	}
	row.ToolPrunes = prunes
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
	if err := NewHarnessConversationMapper(executor).UpdateMessageCount(ctx, key, state.MessageCount); err != nil {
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
	out := HarnessStepState{
		ImageOffloads: cloneImageOffloadTargets(state.ImageOffloads),
		ToolPrunes:    cloneToolPruneTargets(state.ToolPrunes),
	}
	if state.TokenAnchor != nil {
		copied := *state.TokenAnchor
		out.TokenAnchor = &copied
	}
	return out, nil
}

func (s *HarnessStateStore) GetImageOffloads(ctx context.Context, threadID harness.ThreadID) ([]HarnessImageOffloadTarget, error) {
	state, err := s.readState(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return cloneImageOffloadTargets(state.ImageOffloads), nil
}

func (s *HarnessStateStore) RecordImageOffloads(ctx context.Context, threadID harness.ThreadID, targets []HarnessImageOffloadTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		state.ImageOffloads = mergeImageOffloadTargets(state.ImageOffloads, targets)
	})
}

func (s *HarnessStateStore) PruneImageOffloadsUpTo(ctx context.Context, threadID harness.ThreadID, upToSeq int64) error {
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		state.ImageOffloads = slices.DeleteFunc(state.ImageOffloads, func(target HarnessImageOffloadTarget) bool {
			return target.MessageSeq <= upToSeq
		})
	})
}

func (s *HarnessStateStore) RecordToolPrunes(ctx context.Context, threadID harness.ThreadID, targets []HarnessToolPruneTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		state.ToolPrunes = mergeToolPruneTargets(state.ToolPrunes, targets)
	})
}

func (s *HarnessStateStore) ApplyCompactionProjections(ctx context.Context, threadID harness.ThreadID, addedToolPrunes []HarnessToolPruneTarget, upToSeq int64) error {
	return s.updateState(ctx, threadID, func(state *harnessThreadState) {
		state.ImageOffloads = slices.DeleteFunc(state.ImageOffloads, func(target HarnessImageOffloadTarget) bool {
			return target.MessageSeq <= upToSeq
		})
		if len(addedToolPrunes) > 0 {
			state.ToolPrunes = mergeToolPruneTargets(state.ToolPrunes, addedToolPrunes)
		}
		state.ToolPrunes = slices.DeleteFunc(state.ToolPrunes, func(target HarnessToolPruneTarget) bool {
			return target.MessageSeq <= upToSeq
		})
	})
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

func cloneImageOffloadTargets(targets []HarnessImageOffloadTarget) []HarnessImageOffloadTarget {
	if len(targets) == 0 {
		return nil
	}
	out := make([]HarnessImageOffloadTarget, len(targets))
	for i, target := range targets {
		out[i] = HarnessImageOffloadTarget{
			MessageSeq:   target.MessageSeq,
			ImageIndexes: slices.Clone(target.ImageIndexes),
		}
	}
	return out
}

func mergeImageOffloadTargets(existing, added []HarnessImageOffloadTarget) []HarnessImageOffloadTarget {
	bySeq := make(map[int64][]int, len(existing)+len(added))
	for _, target := range existing {
		if target.MessageSeq <= 0 || len(target.ImageIndexes) == 0 {
			continue
		}
		bySeq[target.MessageSeq] = mergeImageIndexes(bySeq[target.MessageSeq], target.ImageIndexes)
	}
	for _, target := range added {
		if target.MessageSeq <= 0 || len(target.ImageIndexes) == 0 {
			continue
		}
		bySeq[target.MessageSeq] = mergeImageIndexes(bySeq[target.MessageSeq], target.ImageIndexes)
	}
	if len(bySeq) == 0 {
		return nil
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]HarnessImageOffloadTarget, 0, len(seqs))
	for _, seq := range seqs {
		merged = append(merged, HarnessImageOffloadTarget{
			MessageSeq:   seq,
			ImageIndexes: bySeq[seq],
		})
	}
	return merged
}

func mergeImageIndexes(base, added []int) []int {
	combined := make([]int, 0, len(base)+len(added))
	combined = append(combined, base...)
	for _, idx := range added {
		if idx >= 0 {
			combined = append(combined, idx)
		}
	}
	slices.Sort(combined)
	return slices.Compact(combined)
}

func cloneToolPruneTargets(targets []HarnessToolPruneTarget) []HarnessToolPruneTarget {
	if len(targets) == 0 {
		return nil
	}
	return slices.Clone(targets)
}

func mergeToolPruneTargets(existing, added []HarnessToolPruneTarget) []HarnessToolPruneTarget {
	bySeq := make(map[int64]HarnessToolPruneTarget, len(existing)+len(added))
	for _, target := range existing {
		if target.MessageSeq <= 0 || target.HeadChars < 0 || target.TailChars < 0 {
			continue
		}
		if _, exists := bySeq[target.MessageSeq]; !exists {
			bySeq[target.MessageSeq] = target
		}
	}
	for _, target := range added {
		if target.MessageSeq <= 0 || target.HeadChars < 0 || target.TailChars < 0 {
			continue
		}
		if _, exists := bySeq[target.MessageSeq]; !exists {
			bySeq[target.MessageSeq] = target
		}
	}
	if len(bySeq) == 0 {
		return nil
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]HarnessToolPruneTarget, 0, len(seqs))
	for _, seq := range seqs {
		merged = append(merged, bySeq[seq])
	}
	return merged
}
