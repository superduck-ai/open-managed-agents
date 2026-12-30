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
		if err != nil || !found {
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
		if err != nil || !found {
			return err
		}
		if current.State == "stopping" {
			target, claimed = current.reclaimTarget(), true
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
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return target, claimed, err
}

func (d *DB) BeginSandboxDestruction(ctx context.Context, sandbox EnvironmentSandbox, reason string) (bool, error) {
	if sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" || reason != "pause_failed" {
		return false, ErrInvalidState
	}
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		row, found, err := mapper.LockByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
		if err != nil {
			return err
		}
		if !found || row.State != "paused" || !row.PhaseStartedAt.Equal(sandbox.PhaseStartedAt) {
			return errSkipSandboxReclamation
		}
		delta, err = settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, SandboxPhaseTransition{NextState: "stopping", StopReason: &reason}, false)
		return err
	})
	if errors.Is(err, errSkipSandboxReclamation) {
		return false, nil
	}
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err == nil, err
}

func (d *DB) CompleteSandboxDestruction(ctx context.Context, sandbox EnvironmentSandbox) error {
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		delta, err = completeSandboxDestructionTx(ctx, executor, SandboxReclaimTarget{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID,
			SandboxUUID: sandbox.UUID, ProviderSandboxID: *sandbox.ProviderSandboxID,
		})
		return err
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err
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
	return transitionSandboxPhaseTx(ctx, executor, SandboxPhaseTransition{
		OrganizationUUID: target.OrganizationUUID, WorkspaceUUID: target.WorkspaceUUID,
		SandboxUUID: target.SandboxUUID, NextState: "stopped", NextPhase: SandboxPhaseTerminal,
	})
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
