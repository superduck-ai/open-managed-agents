package harnessworker

import (
	"context"
	"errors"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type ambiguousSummaryStore struct {
	*recordingTurnStarter
	saved            *cloudharness.CompactionSummary
	saveErr, loadErr error
	reads, writes    int
}

func (s *ambiguousSummaryStore) PublishHarnessCompactedEvent(_ context.Context, _ db.HarnessTurnClaim, _ string, _ int64, summary *db.HarnessStepSummary) error {
	if summary == nil || summary.UpToSeq != 8 || summary.ThreadID != "thread" || summary.Summary != compaction.FrameSummary("summary") {
		return db.ErrInvalidState
	}
	s.writes++
	return s.saveErr
}

func (s *ambiguousSummaryStore) LoadLatestCompactionSummaryUpTo(context.Context, cloudharness.ThreadID, *int64) (*cloudharness.CompactionSummary, error) {
	s.reads++
	return s.saved, s.loadErr
}

func TestCompactionSaveConfirmation(t *testing.T) {
	text := compaction.FrameSummary("summary")
	match := &cloudharness.CompactionSummary{Summary: text, UpToOrder: 8}
	for _, tc := range []struct {
		name          string
		store         ambiguousSummaryStore
		reads, epochs int
	}{
		{"failed read", ambiguousSummaryStore{saveErr: context.DeadlineExceeded, loadErr: errors.New("unavailable")}, 1, 0},
		{"not committed", ambiguousSummaryStore{saveErr: context.DeadlineExceeded}, 1, 0},
		{"different content", ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: &cloudharness.CompactionSummary{Summary: "other", UpToOrder: 8}}, 1, 0},
		{"different position", ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: &cloudharness.CompactionSummary{Summary: text, UpToOrder: 9}}, 1, 0},
		{"fenced", ambiguousSummaryStore{saveErr: db.ErrWorkerEpochMismatch, saved: match}, 0, 0},
		{"lost response", ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match}, 1, 1},
		{"normal", ambiguousSummaryStore{}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &workerCompactionRuntime{summaryEpoch: map[cloudharness.ThreadID]int64{}}
			w := &Worker{turnStarter: &tc.store}
			w.persistInStepSummary(t.Context(), rt, stepScope{summaryStore: &tc.store, loadedSeqs: []int64{8}}, compactionbasic.CompactionEvent{ThreadID: "thread", Result: &compaction.CompactionResult{Summary: "summary", CompactionID: "checkpoint"}})
			if tc.store.writes != 1 || tc.store.reads != tc.reads || len(rt.summaryEpoch) != tc.epochs {
				t.Fatalf("writes=%d reads=%d epochs=%d", tc.store.writes, tc.store.reads, len(rt.summaryEpoch))
			}
		})
	}
}
