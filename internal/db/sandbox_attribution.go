package db

import (
	"context"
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
	denom := a.BilledRunningMS()
	if denom <= 0 {
		return 0
	}
	return float64(a.ToolExecutingMS+a.PortServingMS) / float64(denom)
}

func (a SandboxAttribution) ProjectedAt(now time.Time) SandboxAttribution {
	projected := a
	if projected.PhaseState == SandboxPhaseTerminal || projected.State == "failed" || projected.State == "stopped" {
		projected.PhaseState = SandboxPhaseTerminal
		return projected
	}
	delta := computePhaseDelta(projected.PhaseState, projected.PhaseStartedAt, projected.LeaseExpiresAt, now)
	projected.PreparingMS += delta.PreparingMS
	projected.ToolExecutingMS += delta.ToolExecutingMS
	projected.PortServingMS += delta.PortServingMS
	projected.IdleRunningMS += delta.IdleRunningMS
	projected.PausedMS += delta.PausedMS
	projected.StoppingMS += delta.StoppingMS
	if projected.PhaseState == SandboxPhaseIdleRunning && projected.LeaseExpiresAt != nil && !projected.LeaseExpiresAt.After(now) {
		projected.PhaseState = SandboxPhasePaused
		projected.State = "paused"
	}
	projected.PhaseStartedAt = now
	return projected
}

type SandboxPhaseTransition struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SandboxUUID      string
	NextState        string
	NextPhase        string
	StopReason       *string
	LeaseExpiresAt   *time.Time
	IncrementLease   bool
}

func computePhaseDelta(phase string, startedAt time.Time, leaseExpiresAt *time.Time, now time.Time) SandboxPhaseDelta {
	if phase == SandboxPhaseTerminal || !now.After(startedAt) {
		return SandboxPhaseDelta{}
	}
	if phase == SandboxPhaseIdleRunning && leaseExpiresAt != nil && !leaseExpiresAt.After(now) {
		var delta SandboxPhaseDelta
		if leaseExpiresAt.After(startedAt) {
			delta.IdleRunningMS = leaseExpiresAt.Sub(startedAt).Milliseconds()
			delta.PausedMS = now.Sub(*leaseExpiresAt).Milliseconds()
		} else {
			delta.PausedMS = now.Sub(startedAt).Milliseconds()
		}
		return delta
	}
	elapsed := now.Sub(startedAt).Milliseconds()
	if elapsed <= 0 {
		return SandboxPhaseDelta{}
	}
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
	case "running":
		return SandboxPhaseIdleRunning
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
		return
	}
	d.sandboxPhaseObserver.Store(&observer)
}

func (d *DB) notifySandboxPhaseDelta(ctx context.Context, delta SandboxPhaseDelta) {
	if d == nil || delta.TotalMS() <= 0 {
		return
	}
	if observer := d.sandboxPhaseObserver.Load(); observer != nil && *observer != nil {
		(*observer)(ctx, delta)
	}
}

func (d *DB) notifySandboxPhaseDeltas(ctx context.Context, deltas []SandboxPhaseDelta) {
	for _, delta := range deltas {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
}

func (d *DB) TransitionSandboxPhase(ctx context.Context, input SandboxPhaseTransition) (SandboxAttribution, SandboxPhaseDelta, error) {
	var attribution SandboxAttribution
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		attribution, delta, txErr = transitionSandboxPhaseTx(ctx, executor, input)
		return txErr
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return attribution, delta, err
}

func (d *DB) TryPauseSandboxIfIdle(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	var delta SandboxPhaseDelta
	var paused bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockCodeSessionForSandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID); err != nil {
			return err
		}
		row, found, err := mapper.LockByUUID(ctx, organizationUUID, workspaceUUID, sandboxUUID)
		if err != nil || !found {
			return err
		}
		if row.State != "running" {
			return nil
		}
		now, err := mapper.Now(ctx)
		if err != nil {
			return err
		}
		if row.PhaseState == SandboxPhasePortServing && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(now) {
			return nil
		}
		activeCalls, err := mapper.CountActiveToolCallsForSandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID)
		if err != nil || activeCalls > 0 {
			return err
		}
		_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, row, now, SandboxPhaseTransition{
			OrganizationUUID: organizationUUID,
			WorkspaceUUID:    workspaceUUID,
			SandboxUUID:      sandboxUUID,
			NextState:        "paused",
			NextPhase:        SandboxPhasePaused,
		})
		if err != nil {
			return err
		}
		paused = true
		return nil
	})
	if err == nil && paused {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return delta, paused, err
}

func transitionSandboxPhaseTx(ctx context.Context, executor yourbatis.Executor, input SandboxPhaseTransition) (SandboxAttribution, SandboxPhaseDelta, error) {
	mapper := NewEnvironmentSandboxMapper(executor)
	row, found, err := mapper.LockByUUID(ctx, input.OrganizationUUID, input.WorkspaceUUID, input.SandboxUUID)
	if err != nil {
		return SandboxAttribution{}, SandboxPhaseDelta{}, err
	}
	if !found {
		return SandboxAttribution{}, SandboxPhaseDelta{}, ErrNotFound
	}
	now, err := mapper.Now(ctx)
	if err != nil {
		return SandboxAttribution{}, SandboxPhaseDelta{}, err
	}
	if row.State == "stopped" || row.State == "failed" {
		return row.attribution(), SandboxPhaseDelta{}, nil
	}
	return settleSandboxPhaseRowTx(ctx, mapper, row, now, input)
}

func settleSandboxPhaseRowTx(
	ctx context.Context,
	mapper EnvironmentSandboxMapper,
	row environmentSandboxMapperRow,
	now time.Time,
	input SandboxPhaseTransition,
) (SandboxAttribution, SandboxPhaseDelta, error) {
	if row.PhaseState == SandboxPhaseTerminal {
		return row.attribution(), SandboxPhaseDelta{}, nil
	}
	nextState := input.NextState
	if nextState == "" {
		nextState = row.State
	}
	if row.State == "stopping" && nextState != "stopping" && nextState != "stopped" && nextState != "failed" {
		return row.attribution(), SandboxPhaseDelta{}, nil
	}
	nextPhase := input.NextPhase
	if nextPhase == "" {
		nextPhase = phaseForSandboxState(nextState)
	}
	delta := computePhaseDelta(row.PhaseState, row.PhaseStartedAt, row.LeaseExpiresAt, now)
	leaseCount := row.ProviderLeaseCount
	if input.IncrementLease {
		leaseCount++
	}
	leaseExpiresAt := row.LeaseExpiresAt
	if input.LeaseExpiresAt != nil {
		leaseExpiresAt = input.LeaseExpiresAt
	}
	if nextState == "paused" || nextState == "stopping" || nextState == "stopped" || nextState == "failed" {
		leaseExpiresAt = nil
	}
	var stoppedAt *time.Time
	if nextState == "stopped" || nextState == "failed" {
		stoppedAt = &now
		nextPhase = SandboxPhaseTerminal
	}
	params := environmentSandboxPhaseParams{
		OrganizationUUID:   row.OrganizationUUID,
		WorkspaceUUID:      row.WorkspaceUUID,
		SandboxUUID:        row.UUID,
		State:              nextState,
		StopReason:         input.StopReason,
		PhaseState:         nextPhase,
		PhaseStartedAt:     now,
		PreparingMS:        row.PreparingMS + delta.PreparingMS,
		ToolExecutingMS:    row.ToolExecutingMS + delta.ToolExecutingMS,
		PortServingMS:      row.PortServingMS + delta.PortServingMS,
		IdleRunningMS:      row.IdleRunningMS + delta.IdleRunningMS,
		PausedMS:           row.PausedMS + delta.PausedMS,
		StoppingMS:         row.StoppingMS + delta.StoppingMS,
		LeaseExpiresAt:     leaseExpiresAt,
		ProviderLeaseCount: leaseCount,
		StoppedAt:          stoppedAt,
		UpdatedAt:          now,
	}
	if _, err := mapper.UpdatePhase(ctx, params); err != nil {
		return SandboxAttribution{}, SandboxPhaseDelta{}, err
	}
	row.State = nextState
	row.PhaseState = nextPhase
	row.PhaseStartedAt = now
	row.PreparingMS = params.PreparingMS
	row.ToolExecutingMS = params.ToolExecutingMS
	row.PortServingMS = params.PortServingMS
	row.IdleRunningMS = params.IdleRunningMS
	row.PausedMS = params.PausedMS
	row.StoppingMS = params.StoppingMS
	row.LeaseExpiresAt = leaseExpiresAt
	row.ProviderLeaseCount = leaseCount
	if stoppedAt != nil && row.StoppedAt == nil {
		row.StoppedAt = stoppedAt
	}
	return row.attribution(), delta, nil
}

func (d *DB) MarkSandboxPreparingStarted(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) error {
	_, err := NewEnvironmentSandboxMapper(d.mapperDB).ResetPreparingStart(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	return err
}

func (d *DB) GetSandboxAttribution(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxAttribution, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	row, found, err := mapper.FindByUUID(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	if err != nil {
		return SandboxAttribution{}, err
	}
	if !found {
		return SandboxAttribution{}, ErrNotFound
	}
	return row.attribution(), nil
}

func (r environmentSandboxMapperRow) attribution() SandboxAttribution {
	providerID := ""
	if r.ProviderSandboxID != nil {
		providerID = *r.ProviderSandboxID
	}
	return SandboxAttribution{
		SandboxUUID:        r.UUID,
		ProviderSandboxID:  providerID,
		State:              r.State,
		PhaseState:         r.PhaseState,
		PhaseStartedAt:     r.PhaseStartedAt,
		CreatedAt:          r.CreatedAt,
		StoppedAt:          r.StoppedAt,
		LeaseExpiresAt:     r.LeaseExpiresAt,
		ProviderLeaseCount: r.ProviderLeaseCount,
		PreparingMS:        r.PreparingMS,
		ToolExecutingMS:    r.ToolExecutingMS,
		PortServingMS:      r.PortServingMS,
		IdleRunningMS:      r.IdleRunningMS,
		PausedMS:           r.PausedMS,
		StoppingMS:         r.StoppingMS,
	}
}
