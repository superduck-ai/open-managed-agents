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
	saved           *cloudharness.CompactionSummary
	committedID     string
	committedPrunes []cloudharness.ToolPruneTarget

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

func (s *ambiguousSummaryStore) ConfirmCompactionCommit(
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
		{name: "explicit invalid state", store: ambiguousSummaryStore{saveErr: db.ErrInvalidState, saved: match, committedID: "checkpoint"}, reads: 0, wantOK: false},
		{name: "different compaction id", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "other-id"}, reads: 1, wantOK: false},
		{
			name:   "different retained tool prunes",
			store:  ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "checkpoint", committedPrunes: prunes},
			reads:  1,
			wantOK: false,
		},
		{name: "lost response confirmed", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match, committedID: "checkpoint"}, reads: 1, wantOK: true},
		{name: "same content without matching identity", store: ambiguousSummaryStore{saveErr: context.DeadlineExceeded, saved: match}, reads: 1, wantOK: false},
		{name: "normal", store: ambiguousSummaryStore{}, reads: 0, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{turnStarter: &tc.store}
			seqs := tc.seqs
			if len(seqs) == 0 {
				seqs = []int64{8}
			}
			exec := &stepExecution{
				worker:      w,
				params:      stepParams{summaryStore: &tc.store, loadedSeqs: seqs},
				historySeqs: newStepHistorySeqs(seqs, nil, false),
				compaction:  &workerCompactionRuntime{},
			}
			gotOK := w.persistInStepSummary(t.Context(), exec, compactionbasic.CompactionEvent{ThreadID: "thread", Pruned: tc.pruned, Result: &compaction.CompactionResult{Summary: "summary", CompactionID: "checkpoint"}})
			if tc.store.writes != 1 || tc.store.reads != tc.reads || gotOK != tc.wantOK {
				t.Fatalf("writes=%d reads=%d ok=%t, want writes=1 reads=%d ok=%t", tc.store.writes, tc.store.reads, gotOK, tc.reads, tc.wantOK)
			}
		})
	}
}

func TestConsecutiveCompactionBoundaries(t *testing.T) {
	starter := &recordingCompactionStarter{}
	w := &Worker{turnStarter: starter}
	exec := &stepExecution{
		worker:      w,
		params:      stepParams{loadedSeqs: []int64{1, 3, 6, 8, 13}},
		historySeqs: newStepHistorySeqs([]int64{1, 3, 6, 8, 13}, []string{"a", "b", "c", "d", "result"}, false),
		compaction:  &workerCompactionRuntime{},
	}
	event := compactionbasic.CompactionEvent{ThreadID: "thread", OriginalEnd: 5, Result: &compaction.CompactionResult{CompactionID: "first", Summary: "one"}}
	if w.handleInStepCompacted(t.Context(), exec, event) || len(starter.summaries) != 0 {
		t.Fatal("accepted an uncommitted input")
	}
	event.OriginalEnd = 2
	if !w.handleInStepCompacted(t.Context(), exec, event) {
		t.Fatal("first checkpoint rejected")
	}
	event.Result = &compaction.CompactionResult{CompactionID: "second", Summary: "two"}
	event.OriginalEnd = 1
	event.Pruned = compaction.PruneResult{Pruned: []compaction.PrunedToolResult{{Index: 2, CallID: "read"}}}
	if !w.handleInStepCompacted(t.Context(), exec, event) {
		t.Fatal("second checkpoint rejected")
	}
	if exec.historySeqs.messageID(0) != "compaction:second:checkpoint" || exec.historySeqs.messageID(1) != "result" {
		t.Fatalf("ids=%v", exec.historySeqs.ids)
	}
	if len(starter.summaries) != 2 || starter.summaries[0].UpToSeq != 6 || starter.summaries[1].UpToSeq != 8 || len(exec.historySeqs.seqs) != 2 || exec.historySeqs.seqs[0] != 8 || exec.historySeqs.seqs[1] != 13 {
		t.Fatalf("summaries=%+v seqs=%v", starter.summaries, exec.historySeqs.seqs)
	}
	if targets := starter.summaries[1].RetainedToolPrunes; len(targets) != 1 || targets[0].MessageID != "result" || targets[0].EntrySeq != 13 || targets[0].CallID != "read" {
		t.Fatalf("prune targets=%+v", targets)
	}

}
