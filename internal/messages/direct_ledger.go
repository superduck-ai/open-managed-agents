package messages

import (
	"context"
	"errors"
	"time"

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

const tokenWriteTimeout = 250 * time.Millisecond

func (t *directRoundTripper) armTokenAttempt(ctx context.Context, o *responseObservation, model string) func() {
	e := t.executor
	if e.ledger == nil {
		return nil
	}
	lease := t.scope.Lease
	ref := lease.Ref
	ref.ThreadUUID = ref.EffectiveThreadUUID()
	o.request.LedgerAttemptUUID = ""
	o.request.LedgerReplay = nil
	a := db.HarnessLLMAttempt{Recoverable: true, UUID: uuid.NewString(), OperationUUID: t.operation, StartID: o.request.StartID, Model: model, Ref: ref, Epoch: lease.Epoch}
	writeCtx, cancel := context.WithTimeout(ctx, tokenWriteTimeout)
	defer cancel()
	a.Price = o.request.TokenPrice()
	if t.scope.OnStart == nil {
		calculator, err := e.calculator.Scope(writeCtx, ref.OrganizationUUID, ref.WorkspaceUUID, model)
		if err != nil {
			e.logger.WarnContext(ctx, "load token price", "attempt_uuid", a.UUID, "error", err)
		} else {
			a.Price = calculator.PriceSnapshot(model)
		}
	}
	armErr := e.ledger.ArmHarnessLLM(writeCtx, a)
	if armErr != nil {
		e.logger.WarnContext(ctx, "arm LLM token attempt", "attempt_uuid", a.UUID, "error", armErr)
	} else {
		o.request.LedgerAttemptUUID = a.UUID
	}
	return func() {
		t.state.mu.Lock()
		evidence := tokenEvidence(o.result)
		t.state.mu.Unlock()
		if armErr != nil {
			o.request.LedgerReplay = &db.HarnessLedgerReplay{Attempt: a, Evidence: evidence}
			return
		}
		settleCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), tokenWriteTimeout)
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
