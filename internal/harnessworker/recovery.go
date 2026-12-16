package harnessworker

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type recoverySchedule struct {
	busy    time.Duration
	failure time.Duration
	pages   int
}

func recoveryBackoff(previous, initial, ceiling time.Duration) time.Duration {
	return min(max(previous*2, initial), ceiling)
}

func recoveryJitter(delay time.Duration) time.Duration {
	return delay - rand.N(delay/5+1)
}

func (s *recoverySchedule) delay(result db.RecoveryResult, err error) time.Duration {
	if err != nil {
		s.pages = 0
		s.failure = recoveryBackoff(s.failure, time.Second, 30*time.Second)
		return recoveryJitter(s.failure)
	}
	s.failure = 0
	if result.Settled > 0 {
		*s = recoverySchedule{}
		return 0
	}
	if result.More && s.pages < 3 {
		s.pages++
		return 0
	}
	s.pages = 0
	if result.Busy {
		s.busy = recoveryBackoff(s.busy, 50*time.Millisecond, 500*time.Millisecond)
		return recoveryJitter(s.busy)
	}
	s.busy = 0
	return 5 * time.Second
}

func (w *Worker) recoverTokenUsage(ctx context.Context) {
	w.runTokenRecovery(ctx, w.database.RecoverHarnessUsage)
}

func (w *Worker) runTokenRecovery(ctx context.Context, sweep func(context.Context, int) (db.RecoveryResult, error)) {
	var schedule recoverySchedule
	for ctx.Err() == nil {
		batch, stop := context.WithTimeout(ctx, 4*time.Second)
		result, err := sweep(batch, 64)
		stop()
		delay := schedule.delay(result, err)
		if (err != nil || result.Deferred > 0) && ctx.Err() == nil {
			w.logger.WarnContext(ctx, "recover model token usage", "settled", result.Settled, "deferred", result.Deferred, "retry_delay", delay, "error", errors.Join(err, result.DeferredError))
		}
		if delay == 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
