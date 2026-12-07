package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	SandboxPhasePreparing     = "preparing"
	SandboxPhaseToolExecuting = "tool_executing"
	SandboxPhasePortServing   = "port_serving"
	SandboxPhaseIdleRunning   = "idle_running"
	SandboxPhasePaused        = "paused"
	SandboxPhaseStopping      = "stopping"
	SandboxPhaseTerminal      = "terminal"
)

type SandboxPhaseDelta struct {
	PreparingMS     int64
	ToolExecutingMS int64
	PortServingMS   int64
	IdleRunningMS   int64
	PausedMS        int64
	StoppingMS      int64
}

func (d SandboxPhaseDelta) TotalMS() int64 {
	return d.PreparingMS + d.ToolExecutingMS + d.PortServingMS + d.IdleRunningMS + d.PausedMS + d.StoppingMS
}

func (d *SandboxPhaseDelta) add(other SandboxPhaseDelta) {
	d.PreparingMS += other.PreparingMS
	d.ToolExecutingMS += other.ToolExecutingMS
	d.PortServingMS += other.PortServingMS
	d.IdleRunningMS += other.IdleRunningMS
	d.PausedMS += other.PausedMS
	d.StoppingMS += other.StoppingMS
}

type SandboxAttribution struct {
	SandboxUUID        string
	ProviderSandboxID  string
	State              string
	PhaseState         string
	PhaseStartedAt     time.Time
	CreatedAt          time.Time
	StoppedAt          *time.Time
	LeaseExpiresAt     *time.Time
	ProviderLeaseCount int64
	PreparingMS        int64
	ToolExecutingMS    int64
	PortServingMS      int64
	IdleRunningMS      int64
	PausedMS           int64
	StoppingMS         int64
}

func (a SandboxAttribution) TotalMS() int64 {
	return a.PreparingMS + a.ToolExecutingMS + a.PortServingMS + a.IdleRunningMS + a.PausedMS + a.StoppingMS
}

func (a SandboxAttribution) BilledRunningMS() int64 {
	return a.PreparingMS + a.ToolExecutingMS + a.PortServingMS + a.IdleRunningMS + a.StoppingMS
}

func (a SandboxAttribution) EffectiveUtilization() float64 {
	if denom := a.BilledRunningMS(); denom > 0 {
		return float64(a.ToolExecutingMS+a.PortServingMS) / float64(denom)
	}
	return 0
}

func (a SandboxAttribution) ProjectedAt(now time.Time) SandboxAttribution {
	if a.PhaseState == SandboxPhaseTerminal || a.State == "failed" || a.State == "stopped" {
		a.PhaseState = SandboxPhaseTerminal
		return a
	}
	delta := computePhaseDelta(a.PhaseState, a.PhaseStartedAt, a.LeaseExpiresAt, now)
	a.PreparingMS, a.ToolExecutingMS, a.PortServingMS = a.PreparingMS+delta.PreparingMS, a.ToolExecutingMS+delta.ToolExecutingMS, a.PortServingMS+delta.PortServingMS
	a.IdleRunningMS, a.PausedMS, a.StoppingMS = a.IdleRunningMS+delta.IdleRunningMS, a.PausedMS+delta.PausedMS, a.StoppingMS+delta.StoppingMS
	if a.PhaseState == SandboxPhaseIdleRunning && a.LeaseExpiresAt != nil && !a.LeaseExpiresAt.After(now) {
		a.PhaseState, a.State = SandboxPhasePaused, "paused"
	}
	a.PhaseStartedAt = now
	return a
}

type SandboxPhaseTransition struct {
	OrganizationUUID  string
	WorkspaceUUID     string
	SandboxUUID       string
	NextState         string
	NextPhase         string
	StopReason        *string
	ProviderSandboxID *string
	LeaseExpiresAt    *time.Time
	IncrementLease    bool
}

func computePhaseDelta(phase string, startedAt time.Time, leaseExpiresAt *time.Time, now time.Time) SandboxPhaseDelta {
	if phase == SandboxPhaseTerminal || !now.After(startedAt) {
		return SandboxPhaseDelta{}
	}
	if phase == SandboxPhaseIdleRunning && leaseExpiresAt != nil && !leaseExpiresAt.After(now) {
		if leaseExpiresAt.After(startedAt) {
			return SandboxPhaseDelta{IdleRunningMS: leaseExpiresAt.Sub(startedAt).Milliseconds(), PausedMS: now.Sub(*leaseExpiresAt).Milliseconds()}
		}
		return SandboxPhaseDelta{PausedMS: now.Sub(startedAt).Milliseconds()}
	}
	elapsed := now.Sub(startedAt).Milliseconds()
	switch phase {
	case SandboxPhasePreparing:
		return SandboxPhaseDelta{PreparingMS: elapsed}
	case SandboxPhaseToolExecuting:
		return SandboxPhaseDelta{ToolExecutingMS: elapsed}
	case SandboxPhasePortServing:
		return SandboxPhaseDelta{PortServingMS: elapsed}
	case SandboxPhaseIdleRunning:
		return SandboxPhaseDelta{IdleRunningMS: elapsed}
	case SandboxPhasePaused:
		return SandboxPhaseDelta{PausedMS: elapsed}
	case SandboxPhaseStopping:
		return SandboxPhaseDelta{StoppingMS: elapsed}
	default:
		return SandboxPhaseDelta{}
	}
}

func phaseForSandboxState(state string) string {
	switch state {
	case "creating":
		return SandboxPhasePreparing
	case "paused":
		return SandboxPhasePaused
	case "stopping":
		return SandboxPhaseStopping
	case "stopped", "failed":
		return SandboxPhaseTerminal
	default:
		return SandboxPhaseIdleRunning
	}
}

func (d *DB) SetSandboxPhaseObserver(observer func(context.Context, SandboxPhaseDelta)) {
	if d == nil {
		return
	}
	if observer == nil {
		d.sandboxPhaseObserver.Store(nil)
	} else {
		d.sandboxPhaseObserver.Store(&observer)
	}
}

func (d *DB) notifySandboxPhaseDelta(ctx context.Context, delta SandboxPhaseDelta) {
	if d != nil && delta.TotalMS() > 0 {
		if observer := d.sandboxPhaseObserver.Load(); observer != nil && *observer != nil {
			(*observer)(ctx, delta)
		}
	}
}

func (d *DB) notifySandboxPhaseDeltas(ctx context.Context, deltas []SandboxPhaseDelta) {
	for _, delta := range deltas {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
}

func (d *DB) transitionIdleSandboxAtomic(ctx context.Context, params environmentSandboxIdleTransitionParams) (SandboxPhaseDelta, bool, error) {
	row, err := NewEnvironmentSandboxMapper(d.mapperDB).TransitionIdleSandboxAtomic(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return SandboxPhaseDelta{}, false, nil
	}
	if err != nil {
		return SandboxPhaseDelta{}, false, err
	}
	delta := row.delta()
	d.notifySandboxPhaseDelta(ctx, delta)
	return delta, true, nil
}

func (d *DB) TransitionSandboxPhase(ctx context.Context, input SandboxPhaseTransition) (SandboxPhaseDelta, error) {
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		delta, txErr = transitionSandboxPhaseTx(ctx, executor, input)
		return txErr
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return delta, err
}

func (d *DB) TryPauseSandboxIfIdle(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	return d.transitionIdleSandboxAtomic(ctx, environmentSandboxIdleTransitionParams{
		OrganizationUUID: organizationUUID, WorkspaceUUID: workspaceUUID, SandboxUUID: sandboxUUID,
		AllowedStates: []string{"running"}, NextState: "paused", NextPhase: SandboxPhasePaused,
	})
}

func transitionSandboxPhaseTx(ctx context.Context, executor yourbatis.Executor, input SandboxPhaseTransition) (SandboxPhaseDelta, error) {
	mapper := NewEnvironmentSandboxMapper(executor)
	row, found, err := mapper.LockByUUID(ctx, input.OrganizationUUID, input.WorkspaceUUID, input.SandboxUUID)
	if err != nil {
		return SandboxPhaseDelta{}, err
	}
	if !found {
		return SandboxPhaseDelta{}, ErrNotFound
	}
	if row.State == "stopped" || row.State == "failed" {
		return SandboxPhaseDelta{}, nil
	}
	return settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, input)
}

func settleSandboxPhaseRowTx(ctx context.Context, mapper EnvironmentSandboxMapper, row environmentSandboxMapperRow, now time.Time, input SandboxPhaseTransition) (SandboxPhaseDelta, error) {
	if row.PhaseState == SandboxPhaseTerminal {
		return SandboxPhaseDelta{}, nil
	}
	nextState := input.NextState
	if nextState == "" {
		nextState = row.State
	}
	if row.State == "stopping" && nextState != "stopping" && nextState != "stopped" && nextState != "failed" {
		return SandboxPhaseDelta{}, nil
	}
	nextPhase := input.NextPhase
	if nextPhase == "" {
		nextPhase = phaseForSandboxState(nextState)
	}
	delta := computePhaseDelta(row.PhaseState, row.PhaseStartedAt, row.LeaseExpiresAt, now)
	leaseCount, leaseExpiresAt := row.ProviderLeaseCount, row.LeaseExpiresAt
	if input.IncrementLease {
		leaseCount++
	}
	if input.LeaseExpiresAt != nil {
		leaseExpiresAt = input.LeaseExpiresAt
	}
	if nextState == "paused" || nextState == "stopping" || nextState == "stopped" || nextState == "failed" {
		leaseExpiresAt = nil
	}
	var stoppedAt *time.Time
	if nextState == "stopped" || nextState == "failed" {
		stoppedAt, nextPhase = &now, SandboxPhaseTerminal
	}
	_, err := mapper.UpdatePhase(ctx, environmentSandboxPhaseParams{
		OrganizationUUID: row.OrganizationUUID, WorkspaceUUID: row.WorkspaceUUID, SandboxUUID: row.UUID,
		State: nextState, StopReason: input.StopReason, ProviderSandboxID: input.ProviderSandboxID,
		PhaseState: nextPhase, PhaseStartedAt: now,
		PreparingMS: row.PreparingMS + delta.PreparingMS, ToolExecutingMS: row.ToolExecutingMS + delta.ToolExecutingMS,
		PortServingMS: row.PortServingMS + delta.PortServingMS, IdleRunningMS: row.IdleRunningMS + delta.IdleRunningMS,
		PausedMS: row.PausedMS + delta.PausedMS, StoppingMS: row.StoppingMS + delta.StoppingMS,
		LeaseExpiresAt: leaseExpiresAt, ProviderLeaseCount: leaseCount, StoppedAt: stoppedAt, UpdatedAt: now,
	})
	return delta, err
}

func (d *DB) MarkSandboxPreparingStarted(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) error {
	_, err := NewEnvironmentSandboxMapper(d.mapperDB).ResetPreparingStart(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	return err
}

func (d *DB) GetSandboxAttribution(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxAttribution, error) {
	row, found, err := NewEnvironmentSandboxMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	if err != nil {
		return SandboxAttribution{}, err
	}
	if !found {
		return SandboxAttribution{}, ErrNotFound
	}
	providerID := ""
	if row.ProviderSandboxID != nil {
		providerID = *row.ProviderSandboxID
	}
	return SandboxAttribution{
		SandboxUUID: row.UUID, ProviderSandboxID: providerID, State: row.State,
		PhaseState: row.PhaseState, PhaseStartedAt: row.PhaseStartedAt, CreatedAt: row.CreatedAt,
		StoppedAt: row.StoppedAt, LeaseExpiresAt: row.LeaseExpiresAt, ProviderLeaseCount: row.ProviderLeaseCount,
		PreparingMS: row.PreparingMS, ToolExecutingMS: row.ToolExecutingMS, PortServingMS: row.PortServingMS,
		IdleRunningMS: row.IdleRunningMS, PausedMS: row.PausedMS, StoppingMS: row.StoppingMS,
	}, nil
}
