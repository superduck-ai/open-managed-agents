package db

import (
	"context"
	"strings"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type HarnessThreadWatermark struct {
	Exists              bool
	TailSeq             int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	LatestMessageAt     *time.Time
	ServerNow           *time.Time
}

func watermarkFromRow(row harnessWatermarkRow) HarnessThreadWatermark {
	return HarnessThreadWatermark{
		Exists:              true,
		TailSeq:             row.TailSeq,
		CheckpointSeq:       row.CheckpointSeq,
		CompactedThroughSeq: row.CompactedThroughSeq,
		LatestMessageAt:     row.LatestMessageAt,
		ServerNow:           row.ServerNow,
	}
}

type HarnessSequencedEntry struct {
	Seq      int64
	ID       string
	Kind     harness.EntryKind
	TurnUUID string
	TimeMs   int64
	RawData  string
	Entry    harness.SequencedEntry
}

func HarnessSummaryMessage(summary string) harness.UserMessage {
	return harnessSummaryMessage(summary)
}

func (s *HarnessConversationStore) LoadWatermark(ctx context.Context, threadID harness.ThreadID) (HarnessThreadWatermark, error) {
	row, found, err := s.mapper().FindWatermark(ctx, s.key(threadID))
	if err != nil || !found {
		return HarnessThreadWatermark{}, err
	}
	return watermarkFromRow(row), nil
}

func (s *HarnessConversationStore) LoadSequencedEntriesRange(ctx context.Context, threadID harness.ThreadID, afterSeq, upToSeq *int64) ([]HarnessSequencedEntry, error) {
	if (afterSeq != nil && *afterSeq < 0) || (upToSeq != nil && *upToSeq < 0) {
		return nil, harness.ErrInvalidHistoryOrder
	}
	rows, err := s.mapper().LoadEntriesRange(ctx, s.key(threadID), afterSeq, upToSeq)
	if err != nil {
		return nil, err
	}
	result := make([]HarnessSequencedEntry, 0, len(rows))
	for _, row := range rows {
		entry, err := decodeHarnessEntryRow(row)
		if err != nil {
			return nil, err
		}
		result = append(result, HarnessSequencedEntry{
			Seq:      entry.Seq,
			ID:       entry.ID,
			Kind:     entry.Kind,
			TurnUUID: entry.TurnUUID,
			TimeMs:   entry.TimeMs,
			RawData:  row.EntryData,
			Entry:    entry,
		})
	}
	return result, nil
}

func (s *HarnessConversationStore) LoadHistory(ctx context.Context, threadID harness.ThreadID) ([]harness.Message, *int64, error) {
	wm, err := s.LoadWatermark(ctx, threadID)
	if err != nil || !wm.Exists {
		return nil, nil, err
	}
	var afterSeq *int64
	if wm.CompactedThroughSeq > 0 {
		cut := wm.CompactedThroughSeq
		afterSeq = &cut
	}
	var upToSeq *int64
	if wm.TailSeq > 0 {
		tail := wm.TailSeq
		upToSeq = &tail
	}
	entries, err := s.LoadSequencedEntriesRange(ctx, threadID, afterSeq, upToSeq)
	if err != nil {
		return nil, nil, err
	}
	if !isContiguousHarnessEntries(entries, wm.CompactedThroughSeq+1, wm.TailSeq) {
		return nil, nil, ErrInvalidState
	}
	rawEntries := make([]harness.SequencedEntry, len(entries))
	for i, item := range entries {
		rawEntries[i] = item.Entry
	}
	surface, err := harness.FoldSurfaceWithSummaryFormatter(rawEntries, harnessSummaryMessage)
	if err != nil {
		return nil, nil, err
	}
	if surface.TailSeq != wm.TailSeq || surface.CheckpointSeq != wm.CheckpointSeq || surface.CompactedThroughSeq != wm.CompactedThroughSeq {
		return nil, nil, ErrInvalidState
	}
	if surface.CheckpointSeq > 0 {
		compacted := surface.CompactedThroughSeq
		return surface.Messages, &compacted, nil
	}
	return surface.Messages, nil, nil
}

func isContiguousHarnessEntries(entries []HarnessSequencedEntry, startSeq, endSeq int64) bool {
	if endSeq < startSeq {
		return len(entries) == 0
	}
	wantLen := int(endSeq - startSeq + 1)
	if len(entries) != wantLen {
		return false
	}
	for i, entry := range entries {
		if entry.Seq != startSeq+int64(i) {
			return false
		}
	}
	return true
}

func harnessSummaryMessage(summary string) harness.UserMessage {
	if strings.Contains(summary, "<compacted-summary>") {
		return harness.UserMessage{
			Text: summary,
			Source: &harness.UserMessageSource{
				Kind: harness.MessageSourceCompactionCheckpoint,
			},
		}
	}
	return harness.UserMessage{Text: "[Compacted conversation summary]\n" + summary}
}
