package codesessions

import (
	"context"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
)

func (h *Handler) runRedisHarnessExpiredTurnSweeper(
	ctx context.Context,
	interval time.Duration,
	sweeper *harnesslease.Sweeper,
	onRecovered func(),
) {
	if sweeper == nil {
		return
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sweeper.ReleaseLeader(releaseCtx)
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastOrphanSweep := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.runRedisSweepTick(ctx, sweeper, &lastOrphanSweep, onRecovered)
		}
	}
}

func (h *Handler) runRedisSweepTick(
	ctx context.Context,
	sweeper *harnesslease.Sweeper,
	lastOrphanSweep *time.Time,
	onRecovered func(),
) {
	isLeader, err := sweeper.AcquireOrRenewLeader(ctx)
	if err != nil {
		if ctx.Err() == nil && h.logger != nil {
			h.logger.WarnContext(ctx, "harness redis sweeper leader check failed", "error", err)
		}
		return
	}
	if !isLeader {
		return
	}
	recovered := h.sweepExpiredRedisHarnessLeases(ctx, sweeper)
	if time.Since(*lastOrphanSweep) >= harnesslease.DefaultOrphanInterval {
		*lastOrphanSweep = time.Now()
		recovered += h.reconcileOrphanRedisHarnessTurns(ctx, sweeper)
	}
	if recovered > 0 && onRecovered != nil {
		onRecovered()
	}
}

func (h *Handler) sweepExpiredRedisHarnessLeases(ctx context.Context, sweeper *harnesslease.Sweeper) int {
	if h == nil || h.service == nil || h.service.db == nil {
		return 0
	}
	total := 0
	for range harnessRecoveryMaxBatchesTick {
		if ctx.Err() != nil {
			break
		}
		specs, invalid, err := sweeper.SweepExpired(ctx, harnessRecoveryBatchSize)
		if err != nil {
			if ctx.Err() == nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness redis lease sweep failed", "error", err)
			}
			break
		}
		for _, raw := range invalid {
			if rmErr := sweeper.Remove(ctx, raw); rmErr != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "remove invalid harness redis lease failed", "error", rmErr)
			}
		}
		for _, spec := range specs {
			if h.recoverOneRedisLease(ctx, sweeper, spec, true) {
				total++
			}
		}
		if len(specs)+len(invalid) < harnessRecoveryBatchSize {
			break
		}
	}
	if total > 0 && h.logger != nil {
		h.logger.InfoContext(ctx, "harness expired redis turns recovered", "count", total)
	}
	return total
}

func (h *Handler) reconcileOrphanRedisHarnessTurns(ctx context.Context, sweeper *harnesslease.Sweeper) int {
	if h == nil || h.service == nil || h.service.db == nil {
		return 0
	}
	cutoff := time.Now().Add(-harnesslease.DefaultOrphanAge)
	targets, err := h.service.db.ListStaleRunningRedisHarnessTurns(ctx, cutoff, harnessRecoveryBatchSize)
	if err != nil {
		if ctx.Err() == nil && h.logger != nil {
			h.logger.WarnContext(ctx, "list stale redis harness turns failed", "error", err)
		}
		return 0
	}
	if len(targets) == 0 {
		return 0
	}
	specs := make([]harnesslease.Spec, len(targets))
	members := make([]string, len(targets))
	for i, target := range targets {
		specs[i] = harnesslease.Spec{
			WorkspaceUUID: target.WorkspaceUUID,
			SessionUUID:   target.SessionUUID,
			ThreadUUID:    target.ThreadUUID,
			TurnUUID:      target.TurnUUID,
			TokenHash:     target.TokenHash,
		}
		member, _ := specs[i].EncodeMember()
		members[i] = member
	}
	alive, err := sweeper.CheckAlive(ctx, specs)
	if err != nil {
		if ctx.Err() == nil && h.logger != nil {
			h.logger.WarnContext(ctx, "check stale redis harness turns failed", "error", err)
		}
		return 0
	}
	total := 0
	for i, spec := range specs {
		if members[i] == "" || alive[members[i]] {
			continue
		}
		if h.recoverOneRedisLease(ctx, sweeper, spec, false) {
			total++
		}
	}
	if total > 0 && h.logger != nil {
		h.logger.InfoContext(ctx, "harness orphan redis turns recovered", "count", total)
	}
	return total
}

func (h *Handler) recoverOneRedisLease(ctx context.Context, sweeper *harnesslease.Sweeper, spec harnesslease.Spec, removeOnSuccess bool) bool {
	recovered, batch, err := h.service.db.RecoverHarnessTurnByToken(ctx, db.HarnessTokenLeaseTarget{
		WorkspaceUUID: spec.WorkspaceUUID,
		SessionUUID:   spec.SessionUUID,
		ThreadUUID:    spec.ThreadUUID,
		TurnUUID:      spec.TurnUUID,
		TokenHash:     spec.TokenHash,
	})
	if err != nil {
		if ctx.Err() == nil && h.logger != nil {
			h.logger.WarnContext(ctx, "recover harness turn by token failed", "session_uuid", spec.SessionUUID, "turn_uuid", spec.TurnUUID, "error", err)
		}
		return false
	}
	if removeOnSuccess {
		if rmErr := sweeper.RemoveSpec(ctx, spec); rmErr != nil && h.logger != nil {
			h.logger.WarnContext(ctx, "remove recovered harness redis lease failed", "session_uuid", spec.SessionUUID, "turn_uuid", spec.TurnUUID, "error", rmErr)
		}
	}
	if recovered && batch != nil {
		if publisher, ok := h.service.sink.(PersistedEventPublisher); ok {
			publisher.PublishPersistedSessionEvents(ctx, batch.WorkspaceUUID, batch.SessionExternalID, batch.Events)
		}
	}
	return recovered
}
