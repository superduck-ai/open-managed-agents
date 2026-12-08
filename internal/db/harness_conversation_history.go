package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type HarnessThreadWatermark struct {
	Exists              bool
	FreshContext        bool
	MessageCount        int64
	StateVersion        uint64
	LatestSummaryAt     int64
	LatestSummaryDigest string
}

func HarnessSummaryDigest(summary string) string {
	sum := sha256.Sum256([]byte(summary))
	return hex.EncodeToString(sum[:])
}

func watermarkFromRow(row harnessWatermarkRow) HarnessThreadWatermark {
	return HarnessThreadWatermark{
		Exists:              true,
		FreshContext:        row.Fresh,
		MessageCount:        row.MessageCount,
		StateVersion:        row.StateVersion,
		LatestSummaryAt:     row.LatestSummarySeq,
		LatestSummaryDigest: row.LatestSummaryDigest,
	}
}

type HarnessSequencedMessage struct {
	Seq     int64
	ID      string
	RawData string
	Message harness.Message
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

func (s *HarnessConversationStore) LoadSequencedHistoryRange(ctx context.Context, threadID harness.ThreadID, startFrom, upTo *int64) ([]HarnessSequencedMessage, error) {
	if (startFrom != nil && *startFrom < 0) || (upTo != nil && *upTo < 0) {
		return nil, harness.ErrInvalidHistoryOrder
	}
	rows, err := s.mapper().LoadSequencedMessages(ctx, s.key(threadID), startFrom, upTo)
	if err != nil {
		return nil, err
	}
	result := make([]HarnessSequencedMessage, 0, len(rows))
	for _, row := range rows {
		msg, err := decodeHarnessMessage(row.MessageData)
		if err != nil {
			return nil, err
		}
		result = append(result, HarnessSequencedMessage{
			Seq:     row.MessageSeq,
			ID:      row.MessageID,
			RawData: row.MessageData,
			Message: msg,
		})
	}
	return result, nil
}

func (s *HarnessConversationStore) LoadAncestorPrefix(ctx context.Context, threadID harness.ThreadID) ([]harness.Message, error) {
	return s.loadAncestorHistory(ctx, threadID)
}

func (s *HarnessConversationStore) LoadHistoryWithAncestors(ctx context.Context, threadID harness.ThreadID) ([]harness.Message, *int64, uint, error) {
	summary, err := s.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	if summary != nil {
		remaining, err := s.LoadHistoryUpTo(ctx, threadID, &summary.UpToOrder, nil)
		return append([]harness.Message{harnessSummaryMessage(summary.Summary)}, remaining...), &summary.UpToOrder, 0, err
	}
	history, err := s.loadAncestorHistory(ctx, threadID)
	if err != nil {
		return nil, nil, 0, err
	}
	prefix := uint(len(history))
	leaf, err := s.LoadHistoryUpTo(ctx, threadID, nil, nil)
	return append(history, leaf...), nil, prefix, err
}

func (s *HarnessConversationStore) loadAncestorHistory(ctx context.Context, threadID harness.ThreadID) ([]harness.Message, error) {
	fresh, err := s.IsFreshContextThread(ctx, threadID)
	if err != nil || fresh {
		return nil, err
	}
	ancestors, err := s.GetAncestorChain(ctx, threadID)
	if err != nil {
		return nil, err
	}
	ancestors, err = s.inheritedHarnessAncestors(ctx, ancestors)
	if err != nil {
		return nil, err
	}
	history, start, remaining, err := s.ancestorCompaction(ctx, ancestors)
	if err != nil {
		return nil, err
	}
	for _, ancestor := range remaining {
		messages, err := s.LoadHistoryUpTo(ctx, ancestor.ThreadID, start, &ancestor.UpToOrder)
		if err != nil {
			return nil, err
		}
		history = append(history, messages...)
		start = nil
	}
	return history, nil
}

func (s *HarnessConversationStore) inheritedHarnessAncestors(ctx context.Context, ancestors []harness.Ancestor) ([]harness.Ancestor, error) {
	for i := len(ancestors) - 1; i >= 0; i-- {
		fresh, err := s.IsFreshContextThread(ctx, ancestors[i].ThreadID)
		if err != nil {
			return nil, err
		}
		if fresh {
			return ancestors[i:], nil
		}
	}
	return ancestors, nil
}

func (s *HarnessConversationStore) ancestorCompaction(ctx context.Context, ancestors []harness.Ancestor) ([]harness.Message, *int64, []harness.Ancestor, error) {
	for i := len(ancestors) - 1; i >= 0; i-- {
		ancestor := ancestors[i]
		summary, err := s.LoadLatestCompactionSummaryUpTo(ctx, ancestor.ThreadID, &ancestor.UpToOrder)
		if err != nil {
			return nil, nil, nil, err
		}
		if summary != nil {
			return []harness.Message{harnessSummaryMessage(summary.Summary)}, &summary.UpToOrder, ancestors[i:], nil
		}
	}
	return nil, nil, ancestors, nil
}

func harnessSummaryMessage(summary string) harness.UserMessage {
	return harness.UserMessage{Text: "[Compacted conversation summary]\n" + summary}
}
