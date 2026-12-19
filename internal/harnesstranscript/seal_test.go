package harnesstranscript

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestSegmentPlannerFlushesPrefixBeforeOversizedEntry(t *testing.T) {
	ctx := t.Context()
	planner := segmentPlanner{
		service:   &Service{logger: slog.New(slog.DiscardHandler)},
		targetNum: 100,
		targetRaw: 2000,
		hardLimit: 3000,
		lastSeq:   0,
	}
	for _, item := range []db.HarnessTranscriptEntrySize{{Seq: 1, DataBytes: 100}, {Seq: 2, DataBytes: 100}} {
		done, err := planner.add(ctx, item)
		if err != nil || done {
			t.Fatalf("add %+v = (%t, %v), want (false, nil)", item, done, err)
		}
	}
	done, err := planner.add(ctx, db.HarnessTranscriptEntrySize{Seq: 3, DataBytes: 5000})
	if err != nil || !done || planner.lastSeq != 2 {
		t.Fatalf("oversized after prefix = (done=%t, lastSeq=%d, err=%v), want (true, 2, nil)", done, planner.lastSeq, err)
	}

	next := segmentPlanner{
		service:   &Service{logger: slog.New(slog.DiscardHandler)},
		targetNum: 100,
		targetRaw: 2000,
		hardLimit: 3000,
		lastSeq:   2,
	}
	if _, err := next.add(ctx, db.HarnessTranscriptEntrySize{Seq: 3, DataBytes: next.hardLimit + 1}); !errors.Is(err, ErrSegmentTooLarge) {
		t.Fatalf("standalone oversized = %v, want ErrSegmentTooLarge", err)
	}
	if _, err := next.add(ctx, db.HarnessTranscriptEntrySize{Seq: 5, DataBytes: 10}); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("non-contiguous seq = %v, want ErrIntegrity", err)
	}

	solo := segmentPlanner{
		service:   &Service{logger: slog.New(slog.DiscardHandler)},
		targetNum: 100,
		targetRaw: 2000,
		hardLimit: 3000,
		lastSeq:   0,
	}
	done, err = solo.add(ctx, db.HarnessTranscriptEntrySize{Seq: 1, DataBytes: solo.hardLimit})
	if err != nil || !done || solo.lastSeq != 1 {
		t.Fatalf("estimate>hardLimit but raw<=hardLimit = (done=%t, lastSeq=%d, err=%v), want (true, 1, nil)", done, solo.lastSeq, err)
	}
}
