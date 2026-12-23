package sessions

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const maxSettlementRetries = 3

func retryableModelEnd(ref db.HarnessTurnRef, phase db.HarnessModelPhase, completion *db.HarnessModelCompletion) bool {
	return phase == db.HarnessModelEnd && ref.EffectiveThreadUUID() == ref.SessionUUID && completion != nil && completion.Pending == nil && !completion.Compact && completion.CompactionSummary == "" && len(completion.ContinueMessages) == 0
}

func retryHarnessSettlement(ctx context.Context, attempt func() ([]db.SessionEvent, error, bool), exhaust func() ([]db.SessionEvent, error)) ([]db.SessionEvent, error) {
	for retries := 0; ; retries++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		events, err, writeFailed := attempt()
		if !writeFailed || !db.IsRetryableTransactionRollback(err) {
			return events, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if retries == maxSettlementRetries {
			return exhaust()
		}
		base := (20 * time.Millisecond) << retries
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(base + rand.N(base)):
		}
	}
}

type harnessModelWrite func(context.Context, db.HarnessModelPhase, []db.SessionEvent, *db.HarnessModelCompletion) ([]db.SessionEvent, error)

func (h *Handler) commitHarnessModel(ctx context.Context, ref db.HarnessTurnRef, phase db.HarnessModelPhase, events []db.SessionEvent, completion *db.HarnessModelCompletion, record harnessModelWrite) ([]db.SessionEvent, bool, error) {
	if phase == db.HarnessModelStart {
		stored, err := h.commitAndPublishHarnessEventsAsync(ctx, ref.SessionUUID, func() ([]db.SessionEvent, error) {
			return record(ctx, phase, events, completion)
		})
		return stored, false, err
	}
	attempt := func() ([]db.SessionEvent, error, bool) {
		var writeErr error
		stored, err := h.commitAndPublishHarnessEvents(ctx, ref.SessionUUID, func() ([]db.SessionEvent, error) {
			var batch []db.SessionEvent
			batch, writeErr = record(ctx, phase, events, completion)
			return batch, writeErr
		})
		return stored, err, writeErr != nil
	}
	if !retryableModelEnd(ref, phase, completion) {
		stored, err, _ := attempt()
		return stored, false, err
	}
	exhausted := false
	stored, err := retryHarnessSettlement(ctx, attempt, func() ([]db.SessionEvent, error) {
		exhausted = true
		return h.commitAndPublishHarnessEvents(ctx, ref.SessionUUID, func() ([]db.SessionEvent, error) {
			return record(ctx, db.HarnessModelTerminalError, nil, &db.HarnessModelCompletion{ErrorType: "api_error"})
		})
	})
	return stored, exhausted, err
}
