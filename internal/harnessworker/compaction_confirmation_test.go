package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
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
			rt := &workerCompactionRuntime{}
			w := &Worker{turnStarter: &tc.store}
			w.persistInStepSummary(t.Context(), rt, stepScope{summaryStore: &tc.store, loadedSeqs: []int64{8}}, compactionbasic.CompactionEvent{ThreadID: "thread", Result: &compaction.CompactionResult{Summary: "summary", CompactionID: "checkpoint"}})
			if tc.store.writes != 1 || tc.store.reads != tc.reads || rt.summaryEpochLen() != tc.epochs {
				t.Fatalf("writes=%d reads=%d epochs=%d", tc.store.writes, tc.store.reads, rt.summaryEpochLen())
			}
		})
	}
}

func TestWorkerCompactionRuntimeSummaryEpochIsBoundedAndSkipsZeroEntries(t *testing.T) {
	rt := &workerCompactionRuntime{
		imageOffload: imageoffload.NewEngine(imageoffload.EngineOptions{}),
		toolPrune:    pruner.NewProjectionEngine(pruner.ProjectionOptions{}),
		summaryEpoch: newSummaryEpochCache(),
	}

	rt.syncSummaryEpoch("t-uncompacted", nil)
	zero := int64(0)
	rt.syncSummaryEpoch("t-zero", &zero)
	if rt.summaryEpochLen() != 0 {
		t.Fatalf("expected uncompacted threads not to be stored, got len=%d", rt.summaryEpochLen())
	}

	rt.imageOffload.ReplaceRecorded("t-compacted", []imageoffload.Decision{{
		Targets: []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}},
	}})
	rt.toolPrune.Record("t-compacted", []pruner.ProjectionTarget{{MessageIndex: 0, HeadChars: 10, TailChars: 10}})

	epoch1 := int64(5)
	rt.syncSummaryEpoch("t-compacted", &epoch1)
	if rt.summaryEpochLen() != 1 {
		t.Fatalf("expected 1 summary epoch entry, got %d", rt.summaryEpochLen())
	}
	if len(rt.imageOffload.Decisions("t-compacted")) != 0 {
		t.Fatal("expected epoch transition 0->5 to reset imageOffload")
	}

	rt.imageOffload.ReplaceRecorded("t-compacted", []imageoffload.Decision{{
		Targets: []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}},
	}})
	rt.syncSummaryEpoch("t-compacted", &epoch1)
	if len(rt.imageOffload.Decisions("t-compacted")) != 1 {
		t.Fatal("expected same summary epoch not to reset imageOffload")
	}

	rt.syncSummaryEpoch("t-compacted", nil)
	if rt.summaryEpochLen() != 0 || len(rt.imageOffload.Decisions("t-compacted")) != 0 {
		t.Fatalf("expected rollback to 0 to remove entry and reset imageOffload, len=%d", rt.summaryEpochLen())
	}

	for i := range defaultSummaryEpochMaxThreads + 64 {
		rt.recordSummaryEpoch(cloudharness.ThreadID(fmt.Sprintf("t-%d", i)), int64(i+1))
	}
	if rt.summaryEpochLen() != defaultSummaryEpochMaxThreads {
		t.Fatalf("summaryEpochLen=%d, want cap %d", rt.summaryEpochLen(), defaultSummaryEpochMaxThreads)
	}
}
