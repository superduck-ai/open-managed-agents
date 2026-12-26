package harnessworker

import (
	"context"
	"errors"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var errStepAttemptsExhausted = errors.New("model step recovery attempts exhausted")

func isModelStep(kind string) bool {
	switch kind {
	case "", db.HarnessModelTask, db.HarnessTurnContinueTask, db.HarnessCompactionContinueTask:
		return true
	default:
		return false
	}
}

func shouldFailStep(claim db.HarnessTurnClaim, runErr error) bool {
	return isModelStep(claim.Task.Kind) && (errors.Is(runErr, codesessions.ErrInvalidHarnessInjection) || claim.Attempts >= db.HarnessModelAttempts)
}

func (w *Worker) failRunningStep(ctx context.Context, claim db.HarnessTurnClaim, message jetstream.Msg, cause error) error {
	reason := "recovery_exhausted"
	if errors.Is(cause, codesessions.ErrInvalidHarnessInjection) {
		reason = "invalid_injection"
	}
	w.logger.ErrorContext(ctx, "harness model step failed", "turn_id", claim.Lease.Ref.UUID, "task_id", claim.Task.UUID, "attempts", claim.Attempts, "reason", reason)
	var err error
	if settler, ok := w.turnStarter.(stepFailureSettler); ok {
		err = settler.FailHarnessStep(ctx, claim)
	} else {
		_, err = w.database.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, db.HarnessModelStepFailure, nil, &db.HarnessModelCompletion{ErrorType: "api_error"})
	}
	if err != nil {
		return w.redeliverDelivery(ctx, message, claim.Lease.Ref, retryDelay, err)
	}
	return w.acknowledgeTerminal(ctx, claim, message, "failed")
}
