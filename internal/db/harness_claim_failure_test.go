package db

import (
	"context"
	"errors"
	"testing"
)

func TestClaimFailurePhase(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if claimFailure(ctx, "commit", nil) != nil || claimFailure(t.Context(), "transaction", ErrWorkerEpochMismatch) != ErrWorkerEpochMismatch {
		t.Fatal("unexpected wrapper")
	}
	for _, phase := range []string{"commit", "unknown", "transaction", "begin", "lookup"} {
		err := claimFailure(ctx, phase, context.Canceled)
		var failure *HarnessClaimFailure
		if !errors.As(err, &failure) || !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() || failure.Phase != phase || failure.BeforeCommit() != (phase != "commit" && phase != "unknown") {
			t.Fatal(phase, err)
		}
	}
}
