package db

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const defaultStaleCreatingAge = 3 * time.Minute

var errSkipSandboxReclamation = errors.New("skip sandbox reclamation")

type SandboxReclaimTarget struct {
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionExternalID string
	SandboxUUID       string
	ProviderSandboxID string
	Reclaiming        bool
	Orphan            bool
	OrphanReason      string
}

func (t SandboxReclaimTarget) scope() sandboxLifecycleScope {
	return sandboxLifecycleScope{OrganizationUUID: t.OrganizationUUID, WorkspaceUUID: t.WorkspaceUUID, SandboxUUID: t.SandboxUUID}
}

func (d *DB) ListRemovedSessionSandboxes(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]SandboxReclaimTarget, error) {
	rows, err := NewSandboxLifecycleMapper(d.mapperDB).ListRemovedForSession(ctx, organizationUUID, workspaceUUID, sessionUUID)
	if err != nil {
		return nil, err
	}
	return sandboxReclaimTargets(rows), nil
}

func (d *DB) ListSandboxReclaimCandidates(ctx context.Context, cutoff time.Time, after string, limit int, reclaim bool) ([]SandboxReclaimTarget, error) {
	rows, err := NewSandboxLifecycleMapper(d.mapperDB).ListCandidates(ctx, cutoff, time.Now().UTC().Add(-defaultStaleCreatingAge), after, limit, reclaim)
	if err != nil {
		return nil, err
	}
	return sandboxReclaimTargets(rows), nil
}

func sandboxReclaimTargets(rows []sandboxLifecycleRow) []SandboxReclaimTarget {
	targets := make([]SandboxReclaimTarget, 0, len(rows))
	for _, row := range rows {
		targets = append(targets, row.reclaimTarget())
	}
	return targets
}

func lockReclaimTargetTx(ctx context.Context, executor yourbatis.Executor, target SandboxReclaimTarget) (sandboxLifecycleRow, bool, error) {
	mapper := NewSandboxLifecycleMapper(executor)
	current, found, err := mapper.FindTarget(ctx, target.scope())
	if err != nil || !found {
		return sandboxLifecycleRow{}, false, err
	}
	if _, found, err = NewSessionMapper(executor).LockSessionForEvents(ctx, current.WorkspaceUUID, current.SessionExternalID); err != nil || !found {
		return sandboxLifecycleRow{}, false, err
	}
	if current.CodeSessionExternalID != "" {
		if _, found, err = NewCodeSessionMapper(executor).LockCodeSessionByExternalID(ctx, current.CodeSessionExternalID); err != nil || !found {
			return sandboxLifecycleRow{}, false, err
		}
	}
	return mapper.LockTarget(ctx, target.scope())
}

func (d *DB) BeginSandboxReclamation(ctx context.Context, target SandboxReclaimTarget, cutoff time.Time, allowNewClaim bool) (SandboxReclaimTarget, bool, error) {
	creatingCutoff := time.Now().UTC().Add(-defaultStaleCreatingAge)
	var claimed bool
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxLifecycleMapper(executor)
		preview, found, err := mapper.FindTarget(ctx, target.scope())
		if err != nil || !found || isActivePoolReturning(preview, creatingCutoff) {
			return err
		}
		var current sandboxLifecycleRow
		lockedForIdle := false
		if preview.State == "stopping" || preview.OrphanReason != "" {
			current, found, err = mapper.LockTarget(ctx, target.scope())
		} else {
			lockedForIdle = true
			current, found, err = lockReclaimTargetTx(ctx, executor, target)
		}
		if err != nil || !found || isActivePoolReturning(current, creatingCutoff) {
			return err
		}
		if current.State == "stopping" {
			ok, txDelta, err := claimStoppingSandboxTx(ctx, executor, current)
			if err != nil || !ok {
				return err
			}
			delta, target, claimed = txDelta, current.reclaimTarget(), true
			return nil
		}
		stopReason := ""
		if orphanReason, eligible := eligibleOrphanReclaimReason(ctx, executor, current, creatingCutoff); eligible {
			if current.State != "creating" && current.State != "running" && current.State != "paused" {
				return nil
			}
			stopReason = orphanReason
		} else {
			if !lockedForIdle || !allowNewClaim || current.CodeSessionUUID == "" || (current.State != "running" && current.State != "paused") {
				return nil
			}
			if rows, err := mapper.Claim(ctx, current.CodeSessionUUID, current.SandboxUUID, cutoff); err != nil || rows == 0 {
				return err
			}
			stopReason = "idle_timeout"
		}
		ok, err := ensurePoolDrainingForSandboxTx(ctx, executor, current)
		if err != nil {
			return err
		}
		if !ok {
			return errSkipSandboxReclamation
		}
		nextPhase := SandboxPhaseStopping
		if current.State == "paused" {
			nextPhase = SandboxPhasePaused
		}
		if delta, err = transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
			OrganizationUUID: current.OrganizationUUID, WorkspaceUUID: current.WorkspaceUUID,
			SandboxUUID: current.SandboxUUID, NextState: "stopping", NextPhase: nextPhase, StopReason: &stopReason,
		}); err != nil {
			return err
		}
		target, claimed = current.reclaimTarget(), true
		target.Reclaiming = true
		return nil
	})
	if errors.Is(err, errSkipSandboxReclamation) {
		return target, false, nil
	}
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return target, claimed, err
}

func claimStoppingSandboxTx(ctx context.Context, executor yourbatis.Executor, current sandboxLifecycleRow) (bool, SandboxPhaseDelta, error) {
	isStalePoolReturning := current.StopReason != nil && *current.StopReason == "pool_returning"
	ok, err := ensurePoolDrainingForSandboxTx(ctx, executor, current)
	if err != nil || !ok {
		return false, SandboxPhaseDelta{}, err
	}
	if !isStalePoolReturning {
		return true, SandboxPhaseDelta{}, nil
	}
	reason := "pool_return_timeout"
	delta, err := transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
		OrganizationUUID: current.OrganizationUUID, WorkspaceUUID: current.WorkspaceUUID,
		SandboxUUID: current.SandboxUUID, NextState: "stopping", NextPhase: SandboxPhaseStopping, StopReason: &reason,
	})
	return err == nil, delta, err
}

func ensurePoolDrainingForSandboxTx(ctx context.Context, executor yourbatis.Executor, current sandboxLifecycleRow) (bool, error) {
	if current.PoolEntryUUID == nil || *current.PoolEntryUUID == "" {
		return true, nil
	}
	poolMapper := NewSandboxPoolMapper(executor)
	rows, err := poolMapper.MarkDrainingBySandbox(ctx, current.OrganizationUUID, current.WorkspaceUUID, current.ProviderSandboxID, current.SandboxUUID)
	if err != nil {
		return false, err
	}
	if rows > 0 {
		return true, nil
	}
	entry, found, err := poolMapper.FindByUUID(ctx, current.OrganizationUUID, current.WorkspaceUUID, *current.PoolEntryUUID)
	if err != nil || !found {
		return false, err
	}
	return entry.State == "draining" || entry.State == "destroyed", nil
}

func eligibleOrphanReclaimReason(ctx context.Context, executor yourbatis.Executor, row sandboxLifecycleRow, creatingCutoff time.Time) (string, bool) {
	if row.OrphanReason == "" {
		return "", false
	}
	if row.State != "creating" {
		return row.OrphanReason, true
	}
	sbx, found, err := NewEnvironmentSandboxMapper(executor).FindByUUID(ctx, row.OrganizationUUID, row.WorkspaceUUID, row.SandboxUUID)
	if err != nil || !found || sbx.CreatedAt.After(creatingCutoff) {
		return "", false
	}
	return "stale_creating", true
}

func (d *DB) CompleteSandboxReclamation(ctx context.Context, target SandboxReclaimTarget) (bool, error) {
	var completed bool
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxLifecycleMapper(executor)
		current, found, err := mapper.FindTarget(ctx, target.scope())
		if err != nil || !found {
			return err
		}
		idleTimeout := current.StopReason != nil && *current.StopReason == "idle_timeout"
		if idleTimeout {
			current, found, err = lockReclaimTargetTx(ctx, executor, target)
		} else {
			current, found, err = mapper.LockTarget(ctx, target.scope())
		}
		if err != nil || !found || current.State != "stopping" {
			return err
		}
		delta, err = completeSandboxDestructionTx(ctx, executor, current.reclaimTarget())
		if err != nil {
			return err
		}
		completed = true
		if !idleTimeout {
			return nil
		}
		recoveryDeltas, err := NewEnvironmentSandboxMapper(executor).ScheduleRecoveryForCodeSession(ctx, environmentSandboxRecoveryParams{
			CodeSessionExternalID: current.CodeSessionExternalID, ProviderSandboxID: current.ProviderSandboxID, LastError: "sandbox reclaimed after idle timeout",
		})
		if err != nil {
			return err
		}
		for _, rd := range sandboxPhaseDeltas(recoveryDeltas) {
			delta.add(rd)
		}
		return nil
	})
	if err == nil && completed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return completed, err
}

func completeSandboxDestructionTx(ctx context.Context, executor yourbatis.Executor, target SandboxReclaimTarget) (SandboxPhaseDelta, error) {
	delta, err := transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
		OrganizationUUID: target.OrganizationUUID, WorkspaceUUID: target.WorkspaceUUID,
		SandboxUUID: target.SandboxUUID, NextState: "stopped", NextPhase: SandboxPhaseTerminal,
	})
	if err != nil {
		return SandboxPhaseDelta{}, err
	}
	_, err = NewSandboxPoolMapper(executor).MarkDestroyedBySandbox(ctx, target.OrganizationUUID, target.WorkspaceUUID, target.ProviderSandboxID, target.SandboxUUID)
	return delta, err
}

func (d *DB) ReconcileExpiredRunningSandboxes(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	rows, err := NewSandboxLifecycleMapper(d.mapperDB).ReconcileExpiredRunning(ctx, cutoff, normalizePoolLimit(limit))
	if err != nil {
		return 0, err
	}
	d.notifySandboxPhaseDeltas(ctx, sandboxPhaseDeltas(rows))
	return len(rows), nil
}

func isActivePoolReturning(row sandboxLifecycleRow, staleCutoff time.Time) bool {
	return row.State == "stopping" && row.StopReason != nil && *row.StopReason == "pool_returning" && row.PhaseStartedAt.After(staleCutoff)
}

func (r sandboxLifecycleRow) reclaimTarget() SandboxReclaimTarget {
	return SandboxReclaimTarget{
		OrganizationUUID:  r.OrganizationUUID,
		WorkspaceUUID:     r.WorkspaceUUID,
		SessionExternalID: r.SessionExternalID,
		SandboxUUID:       r.SandboxUUID,
		ProviderSandboxID: r.ProviderSandboxID,
		Reclaiming:        r.State == "stopping",
		Orphan:            r.OrphanReason != "",
		OrphanReason:      r.OrphanReason,
	}
}
