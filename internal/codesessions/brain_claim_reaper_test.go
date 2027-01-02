package codesessions

import (
	"testing"
	"time"
)

func TestBrainClaimReaperScheduleSpec(t *testing.T) {
	args := brainClaimReapArgs{}
	if args.Kind() != BrainClaimReaperQueue {
		t.Fatalf("kind = %q, want %q", args.Kind(), BrainClaimReaperQueue)
	}
	opts := args.InsertOpts()
	if opts.Queue != BrainClaimReaperQueue || opts.MaxAttempts != 1 || opts.UniqueOpts.ByPeriod != 15*time.Second {
		t.Fatalf("insert opts = %+v", opts)
	}
	reaper := NewBrainClaimReaper(nil, nil, nil)
	if reaper.PeriodicJob() == nil {
		t.Fatal("PeriodicJob returned nil")
	}
}
