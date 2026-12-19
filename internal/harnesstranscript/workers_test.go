package harnesstranscript

import (
	"errors"
	"fmt"
	"testing"
)

func TestSealJobError(t *testing.T) {
	if got := sealJobError(nil); got != nil {
		t.Fatalf("sealJobError(nil) = %v, want nil", got)
	}
	other := errors.New("transient error")
	if got := sealJobError(other); got != other {
		t.Fatalf("sealJobError(other) = %v, want original error", got)
	}
	wrapped := fmt.Errorf("wrap: %w", ErrSegmentTooLarge)
	got := sealJobError(wrapped)
	if !errors.Is(got, ErrSegmentTooLarge) {
		t.Fatalf("sealJobError(ErrSegmentTooLarge) = %v, want errors.Is(ErrSegmentTooLarge)", got)
	}
	if got == wrapped {
		t.Fatalf("sealJobError(ErrSegmentTooLarge) was not wrapped with river.JobCancel")
	}
}
