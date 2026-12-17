package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type HarnessThreadWatermark struct {
	HistoryEpoch        uint64
	Exists              bool
	MessageCount        int64
	StateVersion        uint64
	LatestSummaryAt     int64
	LatestSummaryDigest string
	LatestMessageAt     *time.Time
	ServerNow           *time.Time
}

func HarnessSummaryDigest(summary string) string {
	sum := sha256.Sum256([]byte(summary))
	return hex.EncodeToString(sum[:])
}

func watermarkFromRow(row harnessWatermarkRow) HarnessThreadWatermark {
	return HarnessThreadWatermark{
		Exists:              true,
		HistoryEpoch:        row.HistoryEpoch,
		MessageCount:        row.MessageCount,
		StateVersion:        row.StateVersion,
		LatestSummaryAt:     row.LatestSummarySeq,
		LatestSummaryDigest: row.LatestSummaryDigest,
		LatestMessageAt:     row.LatestMessageAt,
		ServerNow:           row.ServerNow,
	}
}

type HarnessSequencedMessage struct {
	Seq     int64
	ID      string
	TimeMs  int64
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
		var timeMs int64
		if !row.CreatedAt.IsZero() {
			timeMs = row.CreatedAt.UnixMilli()
		}
		result = append(result, HarnessSequencedMessage{
			Seq:     row.MessageSeq,
			ID:      row.MessageID,
			TimeMs:  timeMs,
			RawData: row.MessageData,
			Message: msg,
		})
	}
	return result, nil
}

func (s *HarnessConversationStore) LoadHistory(ctx context.Context, threadID harness.ThreadID) ([]harness.Message, *int64, error) {
	summary, err := s.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	if err != nil {
		return nil, nil, err
	}
	if summary != nil {
		remaining, err := s.LoadHistoryUpTo(ctx, threadID, &summary.UpToOrder, nil)
		return append([]harness.Message{harnessSummaryMessage(summary.Summary)}, remaining...), &summary.UpToOrder, err
	}
	messages, err := s.LoadHistoryUpTo(ctx, threadID, nil, nil)
	return messages, nil, err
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
