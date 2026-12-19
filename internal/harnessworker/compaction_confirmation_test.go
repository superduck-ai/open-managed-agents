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
	committedID      string
	committedPrunes  []cloudharness.ToolPruneTarget
	useConfirmer     bool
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

type confirmingSummaryStore struct {
	*ambiguousSummaryStore
}

func (s *confirmingSummaryStore) ConfirmCompactionCommit(
	_ context.Context,
	_ cloudharness.ThreadID,
	compactionID string,
	summary string,
	compactedThroughSeq int64,
	retainedToolPrunes []cloudharness.ToolPruneTarget,
) (bool, error) {
	s.reads++
	if s.loadErr != nil {
		return false, s.loadErr
	}
	if s.saved == nil || s.committedID != compactionID || s.saved.UpToOrder != compactedThroughSeq || s.saved.Summary != summary {
		return false, nil
	}
	if len(s.committedPrunes) != len(retainedToolPrunes) {
		return false, nil
	}
	for i := range retainedToolPrunes {
		if s.committedPrunes[i] != retainedToolPrunes[i] {
			return false, nil
		}
	}
	return true, nil
}

func TestCompactionSaveConfirmation(t *testing.T) {
	text := compaction.FrameSummary("summary")
	match := &cloudharness.CompactionSummary{Summary: text, UpToOrder: 8}
	prunes := []cloudharness.ToolPruneTarget{{EntrySeq: 9, CallID: "c1", HeadChars: 10, TailChars: 5}}
	for _, tc := range []struct {
		name   string
		store  ambiguousSummaryStore
		reads  int
		wantOK bool
		pruned compaction.PruneResult
		seqs   []int64
	}{
		{name: "failed read", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, loadErr: errors.New("unavailable")}, reads: 1, wantOK: false},
		{name: "not committed", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded}, reads: 1, wantOK: false},
		{name: "different content", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: &cloudharness.CompactionSummary{Summary: "other", UpToOrder: 8}}, reads: 1, wantOK: false},
		{name: "different position", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: &cloudharness.CompactionSummary{Summary: text, UpToOrder: 9}}, reads: 1, wantOK: false},
		{name: "fenced", store: ambiguousSummaryStore{saveErr: db.ErrWorkerEpochMismatch, saved: match}, reads: 0, wantOK: false},
		{name: "explicit invalid state", store: ambiguousSummaryStore{saveErr: db.ErrInvalidState, saved: match, committedID: "checkpoint", useConfirmer: true}, reads: 0, wantOK: false},
		{name: "different compaction id", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "other-id", useConfirmer: true}, reads: 1, wantOK: false},
		{
			name:   "different retained tool prunes",
			store:  ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "checkpoint", committedPrunes: prunes, useConfirmer: true},
			reads:  1,
			wantOK: false,
		},
		{name: "lost response confirmed", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "checkpoint", useConfirmer: true}, reads: 1, wantOK: true},
		{name: "lost response fallback", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match}, reads: 1, wantOK: true},
		{name: "normal", store: ambiguousSummaryStore{}, reads: 0, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &workerCompactionRuntime{}
			w := &Worker{turnStarter: &tc.store}
			var summaryStore compactionSummaryStore = &tc.store
			if tc.store.useConfirmer {
				summaryStore = &confirmingSummaryStore{ambiguousSummaryStore: &tc.store}
			}
			seqs := tc.seqs
			if len(seqs) == 0 {
				seqs = []int64{8}
			}
			gotOK := w.persistInStepSummary(t.Context(), rt, stepScope{summaryStore: summaryStore, loadedSeqs: seqs}, compactionbasic.CompactionEvent{ThreadID: "thread", Pruned: tc.pruned, Result: &compaction.CompactionResult{Summary: "summary", CompactionID: "checkpoint"}})
			if tc.store.writes != 1 || tc.store.reads != tc.reads || gotOK != tc.wantOK {
				t.Fatalf("writes=%d reads=%d ok=%t, want writes=1 reads=%d ok=%t", tc.store.writes, tc.store.reads, gotOK, tc.reads, tc.wantOK)
			}
		})
	}
}
