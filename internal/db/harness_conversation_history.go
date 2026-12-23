package db

import (
	"context"
	"errors"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

type HarnessThreadWatermark struct {
	Exists              bool
	TailSeq             int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	LatestMessageAt     *time.Time
	ServerNow           *time.Time
	TokenAnchor         *HarnessTokenAnchor
}

func watermarkFromRow(row harnessWatermarkRow) (HarnessThreadWatermark, error) {
	anchor, err := decodeHarnessTokenAnchor(row.TokenAnchor)
	if err != nil {
		return HarnessThreadWatermark{}, err
	}
	return HarnessThreadWatermark{
		Exists:              true,
		TailSeq:             row.TailSeq,
		CheckpointSeq:       row.CheckpointSeq,
		CompactedThroughSeq: row.CompactedThroughSeq,
		LatestMessageAt:     row.LatestMessageAt,
		ServerNow:           row.ServerNow,
		TokenAnchor:         anchor,
	}, nil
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
	return compaction.RestoreSummary(summary)
}

func (s *HarnessConversationStore) LoadWatermark(ctx context.Context, threadID harness.ThreadID) (HarnessThreadWatermark, error) {
	row, found, err := s.mapper().FindWatermark(ctx, s.key(threadID))
	if err != nil || !found {
		return HarnessThreadWatermark{}, err
	}
	return watermarkFromRow(row)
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
	surface, err := s.LoadHistorySurface(ctx, threadID, wm)
	if err != nil {
		return nil, nil, err
	}
	if surface.CheckpointSeq > 0 {
		return surface.Messages, &surface.CompactedThroughSeq, nil
	}
	return surface.Messages, nil, nil
}

func (s *HarnessConversationStore) LoadHistorySurface(ctx context.Context, threadID harness.ThreadID, wm HarnessThreadWatermark) (harness.Surface, error) {
	entries, err := s.LoadSequencedEntriesRange(ctx, threadID, &wm.CompactedThroughSeq, &wm.TailSeq)
	if err != nil {
		return harness.Surface{}, err
	}
	raw := make([]harness.SequencedEntry, len(entries))
	for i, item := range entries {
		raw[i] = item.Entry
	}
	mark := harness.HistoryWatermark{Exists: wm.Exists, TailSeq: wm.TailSeq, CheckpointSeq: wm.CheckpointSeq, CompactedThroughSeq: wm.CompactedThroughSeq}
	surface, err := mark.RestoreSurface(raw, HarnessSummaryMessage)
	if errors.Is(err, harness.ErrInvalidHistoryOrder) {
		return harness.Surface{}, ErrInvalidState
	}
	return surface, err
}
