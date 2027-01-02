package codesessions

import (
	"testing"
	"time"
)

func TestBrainClaimReaperConfigurationAndNilSafety(t *testing.T) {
	var nilReaper *BrainClaimReaper
	if count, err := nilReaper.RunOnce(t.Context()); err != nil || count != 0 {
		t.Fatalf("nil reaper RunOnce = (%d, %v), want (0, nil)", count, err)
	}
	reaper := NewBrainClaimReaper(&Service{}, nil)
	if count, err := reaper.RunOnce(t.Context()); err != nil || count != 0 {
		t.Fatalf("empty service reaper RunOnce = (%d, %v), want (0, nil)", count, err)
	}
	args := brainClaimReapArgs{}
	if args.Kind() != BrainClaimReaperQueue {
		t.Fatalf("kind = %q, want %q", args.Kind(), BrainClaimReaperQueue)
	}
	opts := args.InsertOpts()
	if opts.Queue != BrainClaimReaperQueue || opts.MaxAttempts != 1 || opts.UniqueOpts.ByPeriod != 15*time.Second {
		t.Fatalf("insert opts = %+v", opts)
	}
	if reaper.PeriodicJob() == nil {
		t.Fatal("PeriodicJob returned nil")
	}
}
