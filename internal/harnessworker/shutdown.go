package harnessworker

import (
	"cmp"
	"context"
	"errors"

	"github.com/nats-io/nats.go/jetstream"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type workResult struct {
	serving, controlled  bool
	settledState         string
	runErr, heartbeatErr error
}

func (r workResult) shutdownModel(ctx context.Context, claim db.HarnessTurnClaim) bool {
	if !r.serving || ctx.Err() != context.Canceled || r.controlled || r.heartbeatErr != nil || r.runErr == nil {
		return false
	}
	if cmp.Or(claim.Task.Kind, db.HarnessModelTask) != db.HarnessModelTask || claim.Task.ToolUUID != "" || claim.LLMRetry != nil {
		return false
	}
	var deferred *llmretry.DeferredRetryError
	return !errors.As(r.runErr, &deferred) && onlyCancellation(r.runErr, context.Cause(ctx))
}

func onlyCancellation(err, cause error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		parts := joined.Unwrap()
		for _, part := range parts {
			if !onlyCancellation(part, cause) {
				return false
			}
		}
		return len(parts) > 0
	}
	if inner := errors.Unwrap(err); inner != nil {
		return onlyCancellation(inner, cause)
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, cause)
}

func handoffModel(message jetstream.Msg, runErr error) error {
	return errors.Join(errNeedsRedelivery, runErr, message.Nak())
}

func (w *Worker) shutdownClaim(ctx context.Context, serving bool, input deliveryEnvelope, work db.HarnessTurnDelivery, claim db.HarnessTurnClaim, tokenHash string, err error) (bool, error) {
	if !serving || ctx.Err() != context.Canceled || input.Kind != userInputKind || work != input.claim(work.FromTurnsQueue) {
		return false, nil
	}
	var failure *db.HarnessClaimFailure
	if !errors.As(err, &failure) || !onlyCancellation(err, context.Canceled) {
		return false, nil
	}
	if failure.BeforeCommit() {
		return true, nil
	}
	if failure.Phase != "commit" || claim.Lease.Epoch <= 0 || claim.State != "running" || claim.LLMRetry != nil || claim.Task.Kind != "" || claim.Lease.Ref.UUID != input.Turn.UUID || tokenHash == "" {
		return false, nil
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	return w.database.AbandonUnstartedHarnessClaim(settle, claim.Session.ExternalID, claim.Lease, tokenHash)
}

func retryShutdownRelease(ctx context.Context, err error) bool {
	return ctx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, db.ErrWorkerEpochMismatch)
}
