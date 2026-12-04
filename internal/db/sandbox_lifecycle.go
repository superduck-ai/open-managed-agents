package db

import (
	"context"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const defaultStaleCreatingAge = 3 * time.Minute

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
	return d.ListSandboxReclaimCandidatesWithCreatingCutoff(ctx, cutoff, time.Now().UTC().Add(-defaultStaleCreatingAge), after, limit, reclaim)
}

func (d *DB) ListSandboxReclaimCandidatesWithCreatingCutoff(ctx context.Context, cutoff, creatingCutoff time.Time, after string, limit int, reclaim bool) ([]SandboxReclaimTarget, error) {
	rows, err := NewSandboxLifecycleMapper(d.mapperDB).ListCandidates(ctx, cutoff, creatingCutoff, after, limit, reclaim)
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

func (d *DB) BeginSandboxReclamation(ctx context.Context, target SandboxReclaimTarget, cutoff time.Time, allowNewClaim bool) (SandboxReclaimTarget, bool, error) {
	return d.BeginSandboxReclamationWithCreatingCutoff(ctx, target, cutoff, time.Now().UTC().Add(-defaultStaleCreatingAge), allowNewClaim)
}

func (d *DB) BeginSandboxReclamationWithCreatingCutoff(ctx context.Context, target SandboxReclaimTarget, cutoff, creatingCutoff time.Time, allowNewClaim bool) (SandboxReclaimTarget, bool, error) {
	var claimed bool
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxLifecycleMapper(executor)
		current, found, err := mapper.FindTarget(ctx, target.scope())
		if err != nil || !found {
			return err
		}
		if isActivePoolReturning(current, creatingCutoff) {
			return nil
		}
		if current.reclaimTarget().Reclaiming {
			target, claimed = current.reclaimTarget(), true
			return nil
		}
		if _, found, err = NewSessionMapper(executor).LockSessionForEvents(ctx, current.WorkspaceUUID, current.SessionExternalID); err != nil || !found {
			return err
		}
		if current.CodeSessionExternalID != "" {
			if _, found, err = NewCodeSessionMapper(executor).LockCodeSessionByExternalID(ctx, current.CodeSessionExternalID); err != nil || !found {
				return err
			}
		}
		current, found, err = mapper.LockTarget(ctx, target.scope())
		if err != nil || !found {
			return err
		}
		if isActivePoolReturning(current, creatingCutoff) {
			return nil
		}
		if current.reclaimTarget().Reclaiming {
			target, claimed = current.reclaimTarget(), true
			return nil
		}
		if orphanReason, eligible := eligibleOrphanReclaimReason(ctx, executor, current, creatingCutoff); eligible {
			rows, err := mapper.BeginOrphanStop(ctx, target.scope(), orphanReason)
			if err != nil || rows == 0 {
				return err
			}
			nextPhase := SandboxPhaseStopping
			if current.State == "paused" {
				nextPhase = SandboxPhasePaused
			}
			_, delta, err = transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
				OrganizationUUID: current.OrganizationUUID,
				WorkspaceUUID:    current.WorkspaceUUID,
				SandboxUUID:      current.SandboxUUID,
				NextState:        "stopping",
				NextPhase:        nextPhase,
				StopReason:       &orphanReason,
			})
			if err != nil {
				return err
			}
			if err := markPoolDrainingTx(ctx, executor, current); err != nil {
				return err
			}
			target, claimed = current.reclaimTarget(), true
			target.Reclaiming = true
			return nil
		}
		if !allowNewClaim || current.CodeSessionUUID == "" {
			return nil
		}
		rows, err := mapper.Claim(ctx, current.CodeSessionUUID, current.SandboxUUID, cutoff)
		if err != nil || rows == 0 {
			return err
		}
		idleReason := "idle_timeout"
		if _, err := mapper.BeginStop(ctx, target.scope(), idleReason); err != nil {
			return err
		}
		nextPhase := SandboxPhaseStopping
		if current.State == "paused" {
			nextPhase = SandboxPhasePaused
		}
		_, delta, err = transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
			OrganizationUUID: current.OrganizationUUID,
			WorkspaceUUID:    current.WorkspaceUUID,
			SandboxUUID:      current.SandboxUUID,
			NextState:        "stopping",
			NextPhase:        nextPhase,
			StopReason:       &idleReason,
		})
		if err != nil {
			return err
		}
		if err := markPoolDrainingTx(ctx, executor, current); err != nil {
			return err
		}
		target, claimed = current.reclaimTarget(), true
		target.Reclaiming = true
		return nil
	})
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return target, claimed, err
}

func eligibleOrphanReclaimReason(ctx context.Context, executor yourbatis.Executor, row sandboxLifecycleRow, creatingCutoff time.Time) (string, bool) {
	if row.OrphanReason == "" {
		return "", false
	}
	if row.State == "creating" {
		sbx, found, err := NewEnvironmentSandboxMapper(executor).FindByUUID(ctx, row.OrganizationUUID, row.WorkspaceUUID, row.SandboxUUID)
		if err != nil || !found || sbx.CreatedAt.After(creatingCutoff) {
			return "", false
		}
		return "stale_creating", true
	}
	return row.OrphanReason, true
}

func markPoolDrainingTx(ctx context.Context, executor yourbatis.Executor, row sandboxLifecycleRow) error {
	_, err := NewSandboxPoolMapper(executor).MarkDrainingByProviderID(ctx, row.OrganizationUUID, row.WorkspaceUUID, row.ProviderSandboxID)
	return err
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
		if isIdleTimeoutStopReason(current.StopReason) {
			if _, _, err := NewSessionMapper(executor).LockSessionForEvents(ctx, current.WorkspaceUUID, current.SessionExternalID); err != nil {
				return err
			}
			if current.CodeSessionExternalID != "" {
				if _, _, err := NewCodeSessionMapper(executor).LockCodeSessionByExternalID(ctx, current.CodeSessionExternalID); err != nil {
					return err
				}
			}
		}
		locked, found, err := mapper.LockTarget(ctx, target.scope())
		if err != nil || !found {
			return err
		}
		current = locked
		if current.State != "stopping" {
			return nil
		}
		_, delta, err = transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
			OrganizationUUID: current.OrganizationUUID,
			WorkspaceUUID:    current.WorkspaceUUID,
			SandboxUUID:      current.SandboxUUID,
			NextState:        "stopped",
			NextPhase:        SandboxPhaseTerminal,
		})
		if err != nil {
			return err
		}
		completed = true
		if _, err := NewSandboxPoolMapper(executor).MarkDestroyedByProviderID(ctx, current.OrganizationUUID, current.WorkspaceUUID, current.ProviderSandboxID); err != nil {
			return err
		}
		if !isIdleTimeoutStopReason(current.StopReason) {
			return nil
		}
		recoveryDeltas, err := NewEnvironmentSandboxMapper(executor).ScheduleRecoveryForCodeSession(ctx, environmentSandboxRecoveryParams{
			CodeSessionExternalID: current.CodeSessionExternalID,
			ProviderSandboxID:     current.ProviderSandboxID,
			LastError:             "sandbox reclaimed after idle timeout",
		})
		if err != nil {
			return err
		}
		for _, rd := range sandboxPhaseDeltas(recoveryDeltas) {
			delta.PreparingMS += rd.PreparingMS
			delta.ToolExecutingMS += rd.ToolExecutingMS
			delta.PortServingMS += rd.PortServingMS
			delta.IdleRunningMS += rd.IdleRunningMS
			delta.PausedMS += rd.PausedMS
			delta.StoppingMS += rd.StoppingMS
		}
		return nil
	})
	if err == nil && completed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return completed, err
}

func isIdleTimeoutStopReason(reason *string) bool {
	return reason != nil && *reason == "idle_timeout"
}

func lockIdlePoolReturnTargetTx(ctx context.Context, executor yourbatis.Executor, target SandboxReclaimTarget) (sandboxLifecycleRow, bool, error) {
	mapper := NewSandboxLifecycleMapper(executor)
	current, found, err := mapper.FindTarget(ctx, target.scope())
	if err != nil || !found || current.reclaimTarget().Reclaiming || current.OrphanReason != "" || current.CodeSessionUUID == "" {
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
	current, found, err = mapper.LockTarget(ctx, target.scope())
	if err != nil || !found || current.reclaimTarget().Reclaiming || current.OrphanReason != "" || current.CodeSessionUUID == "" {
		return sandboxLifecycleRow{}, false, err
	}
	return current, true, nil
}

func (d *DB) BeginIdleSandboxPoolReturn(ctx context.Context, target SandboxReclaimTarget, cutoff time.Time, maxIdlePerKey int) (SandboxReclaimTarget, bool, error) {
	if maxIdlePerKey <= 0 {
		return target, false, nil
	}
	var claimed bool
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		current, ok, err := lockIdlePoolReturnTargetTx(ctx, executor, target)
		if err != nil || !ok {
			return err
		}
		sbxMapper := NewEnvironmentSandboxMapper(executor)
		sbxRow, sbxFound, err := sbxMapper.LockByUUID(ctx, current.OrganizationUUID, current.WorkspaceUUID, current.SandboxUUID)
		if err != nil || !sbxFound || sbxRow.PoolEntryUUID == nil || *sbxRow.PoolEntryUUID == "" {
			return err
		}
		idlePeers, err := NewSandboxPoolMapper(executor).CountIdlePeersForEntry(ctx, current.OrganizationUUID, current.WorkspaceUUID, *sbxRow.PoolEntryUUID)
		if err != nil || idlePeers >= int64(maxIdlePerKey) {
			return err
		}
		if hasGit, resErr := sessionHasGitRepositoryResourceTx(ctx, executor, current.WorkspaceUUID, current.SessionExternalID); resErr != nil || hasGit {
			return resErr
		}
		rows, err := NewSandboxLifecycleMapper(executor).Claim(ctx, current.CodeSessionUUID, current.SandboxUUID, cutoff)
		if err != nil || rows == 0 {
			return err
		}
		reason := "pool_returning"
		_, delta, err = settleSandboxPhaseRowTx(ctx, sbxMapper, sbxRow, sbxRow.DBNow, SandboxPhaseTransition{
			OrganizationUUID: current.OrganizationUUID,
			WorkspaceUUID:    current.WorkspaceUUID,
			SandboxUUID:      current.SandboxUUID,
			NextState:        "stopping",
			NextPhase:        SandboxPhaseStopping,
			StopReason:       &reason,
		})
		if err != nil {
			return err
		}
		target, claimed = current.reclaimTarget(), true
		target.Reclaiming = true
		return nil
	})
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return target, claimed, err
}

func sessionHasGitRepositoryResourceTx(ctx context.Context, executor yourbatis.Executor, workspaceUUID, sessionExternalID string) (bool, error) {
	if sessionExternalID == "" {
		return false, nil
	}
	resourceRows, err := NewSessionResourceMapper(executor).List(ctx, workspaceUUID, sessionExternalID, MaxSessionOutputFileResources)
	if err != nil {
		return false, err
	}
	for _, res := range resourceRows {
		if res.ResourceType == "git_repository" {
			return true, nil
		}
	}
	return false, nil
}

func (d *DB) ReconcileExpiredRunningSandboxes(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := NewSandboxLifecycleMapper(d.mapperDB).ReconcileExpiredRunning(ctx, cutoff, limit)
	if err != nil {
		return 0, err
	}
	d.notifySandboxPhaseDeltas(ctx, sandboxPhaseDeltas(rows))
	return len(rows), nil
}

func isActivePoolReturning(row sandboxLifecycleRow, staleCutoff time.Time) bool {
	return row.State == "stopping" &&
		row.StopReason != nil &&
		*row.StopReason == "pool_returning" &&
		row.PhaseStartedAt.After(staleCutoff)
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
