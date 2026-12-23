package messages

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type TokenLedger interface {
	ArmHarnessLLM(context.Context, db.HarnessLLMAttempt) error
	ObserveHarnessLLM(context.Context, db.HarnessLLMAttempt, db.HarnessLLMEvidence) error
}

func (e *DirectExecutor) WithTokenLedger(store TokenLedger) *DirectExecutor {
	e.ledger = store
	return e
}

func (t *directRoundTripper) newTokenAttempt(model string) *db.HarnessLLMAttempt {
	if t.executor.ledger == nil {
		return nil
	}
	lease := t.scope.Lease
	ref := lease.Ref
	ref.ThreadUUID = ref.EffectiveThreadUUID()
	return &db.HarnessLLMAttempt{Recoverable: true, UUID: uuid.NewString(), OperationUUID: t.operation, Model: model, Ref: ref, Epoch: lease.Epoch}
}

func (t *directRoundTripper) armTokenAttempt(ctx context.Context, o *responseObservation, attempt *db.HarnessLLMAttempt) func() {
	if attempt == nil {
		return nil
	}
	e := t.executor
	a := *attempt
	a.StartID = o.request.StartID
	a.Price = o.request.TokenPrice()
	o.request.LedgerReplay = nil
	var armErr error
	if o.request.LedgerAttemptUUID != a.UUID {
		o.request.LedgerAttemptUUID = ""
		writeCtx, cancel := context.WithTimeout(ctx, db.HarnessTokenWriteTimeout)
		defer cancel()
		if t.scope.OnStart == nil {
			calculator, err := e.calculator.Scope(writeCtx, a.Ref.OrganizationUUID, a.Ref.WorkspaceUUID, a.Model)
			if err != nil {
				e.logger.WarnContext(ctx, "load token price", "attempt_uuid", a.UUID, "error", err)
			} else {
				a.Price = calculator.PriceSnapshot(a.Model)
			}
		}
		armErr = e.ledger.ArmHarnessLLM(writeCtx, a)
		if armErr != nil {
			e.logger.WarnContext(ctx, "arm LLM token attempt", "attempt_uuid", a.UUID, "error", armErr)
		} else {
			o.request.LedgerAttemptUUID = a.UUID
		}
	}
	return func() {
		t.state.mu.Lock()
		evidence := tokenEvidence(o.result)
		t.state.mu.Unlock()
		if armErr != nil {
			o.request.LedgerReplay = &db.HarnessLedgerReplay{Attempt: a, Evidence: evidence}
			return
		}
		settleCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), db.HarnessTokenWriteTimeout)
		defer stop()
		if err := e.ledger.ObserveHarnessLLM(settleCtx, a, evidence); err != nil {
			if !errors.Is(err, db.ErrInvalidState) {
				o.request.LedgerReplay = &db.HarnessLedgerReplay{Attempt: a, Evidence: evidence}
			}
			e.logger.WarnContext(ctx, "observe LLM token attempt", "attempt_uuid", a.UUID, "error", err)
		}
	}
}

func tokenEvidence(result codesessions.ModelRequestResult) db.HarnessLLMEvidence {
	return db.HarnessLLMEvidence{Usage: result.Usage.BillingUsage(), Interrupted: result.ErrorType != ""}
}
