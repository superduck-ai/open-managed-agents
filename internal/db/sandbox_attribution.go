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

type SandboxPhaseTransition struct {
	OrganizationUUID    string
	WorkspaceUUID       string
	SandboxUUID         string
	NextState           string
	NextPhase           string
	StopReason          *string
	ProviderSandboxID   *string
	LeaseExpiresAt      *time.Time
	PortProtectedUntil  *time.Time
	RequireRunning      bool
	RequireRunningLease bool
	RequireResumable    bool
	ExpectedPauseAt     time.Time
}

type sandboxPhaseSnapshotRow struct {
	PrevState              string     `db:"prev_state"`
	PrevPhaseState         string     `db:"prev_phase_state"`
	PrevPhaseStartedAt     time.Time  `db:"prev_phase_started_at"`
	PrevLeaseExpiresAt     *time.Time `db:"prev_lease_expires_at"`
	PrevPortProtectedUntil *time.Time `db:"prev_port_protected_until"`
	DBNow                  time.Time  `db:"db_now"`
}

func (r sandboxPhaseSnapshotRow) delta() SandboxPhaseDelta {
	return computePhaseDelta(r.PrevState, r.PrevPhaseState, r.PrevPhaseStartedAt, r.PrevLeaseExpiresAt, r.PrevPortProtectedUntil, r.DBNow)
}

func sandboxPhaseDeltas(rows []sandboxPhaseSnapshotRow) []SandboxPhaseDelta {
	deltas := make([]SandboxPhaseDelta, 0, len(rows))
	for _, row := range rows {
		deltas = append(deltas, row.delta())
	}
	return deltas
}

func phaseDeltaForBucket(phase string, elapsedMS int64) SandboxPhaseDelta {
	if elapsedMS <= 0 {
		return SandboxPhaseDelta{}
	}
	switch phase {
	case SandboxPhasePreparing:
		return SandboxPhaseDelta{PreparingMS: elapsedMS}
	case SandboxPhaseToolExecuting:
		return SandboxPhaseDelta{ToolExecutingMS: elapsedMS}
	case SandboxPhasePortServing:
		return SandboxPhaseDelta{PortServingMS: elapsedMS}
	case SandboxPhaseIdleRunning:
		return SandboxPhaseDelta{IdleRunningMS: elapsedMS}
	case SandboxPhasePaused:
		return SandboxPhaseDelta{PausedMS: elapsedMS}
	case SandboxPhaseStopping:
		return SandboxPhaseDelta{StoppingMS: elapsedMS}
	default:
		return SandboxPhaseDelta{}
	}
}

func computePhaseDelta(prevState, prevPhase string, prevStartedAt time.Time, prevLeaseExpiresAt, prevPortProtectedUntil *time.Time, now time.Time) SandboxPhaseDelta {
	if prevState == "stopped" || prevState == "failed" || prevPhase == SandboxPhaseTerminal {
		return SandboxPhaseDelta{}
	}
	if now.Before(prevStartedAt) {
		now = prevStartedAt
	}
	if !now.After(prevStartedAt) {
		return SandboxPhaseDelta{}
	}
	runningPhase := prevPhase == SandboxPhaseIdleRunning || prevPhase == SandboxPhaseToolExecuting || prevPhase == SandboxPhasePortServing
	if !runningPhase {
		return phaseDeltaForBucket(prevPhase, now.Sub(prevStartedAt).Milliseconds())
	}
	runEnd := now
	var pausedMS int64
	if prevLeaseExpiresAt != nil && !prevLeaseExpiresAt.After(now) {
		if !prevLeaseExpiresAt.After(prevStartedAt) {
			return SandboxPhaseDelta{PausedMS: now.Sub(prevStartedAt).Milliseconds()}
		}
		runEnd = *prevLeaseExpiresAt
		pausedMS = now.Sub(*prevLeaseExpiresAt).Milliseconds()
	}
	if prevPhase == SandboxPhasePortServing && prevPortProtectedUntil != nil && prevPortProtectedUntil.Before(runEnd) {
		delta := SandboxPhaseDelta{PausedMS: pausedMS}
		if prevPortProtectedUntil.After(prevStartedAt) {
			delta.PortServingMS = prevPortProtectedUntil.Sub(prevStartedAt).Milliseconds()
			delta.IdleRunningMS = runEnd.Sub(*prevPortProtectedUntil).Milliseconds()
		} else {
			delta.IdleRunningMS = runEnd.Sub(prevStartedAt).Milliseconds()
		}
		return delta
	}
	delta := phaseDeltaForBucket(prevPhase, runEnd.Sub(prevStartedAt).Milliseconds())
	delta.PausedMS += pausedMS
	return delta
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

func transitionIdleSandboxTx(ctx context.Context, executor yourbatis.Executor, params environmentSandboxIdleTransitionParams) (sandboxPhaseSnapshotRow, error) {
	mapper := NewEnvironmentSandboxMapper(executor)
	id, found, err := mapper.LockIdleCodeSession(ctx, params)
	if err != nil {
		return sandboxPhaseSnapshotRow{}, err
	}
	if found {
		params.CodeSessionUUID = &id
	}
	return mapper.TransitionIdleSandboxAtomic(ctx, params)
}

func (d *DB) transitionIdleSandboxAtomic(ctx context.Context, params environmentSandboxIdleTransitionParams) (sandboxPhaseSnapshotRow, bool, error) {
	var row sandboxPhaseSnapshotRow
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		row, err = transitionIdleSandboxTx(ctx, executor, params)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return sandboxPhaseSnapshotRow{}, false, nil
	}
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, row.delta())
	}
	return row, err == nil, err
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

func (d *DB) TryPauseSandboxIfIdle(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (time.Time, *time.Time, bool, error) {
	row, paused, err := d.transitionIdleSandboxAtomic(ctx, environmentSandboxIdleTransitionParams{
		OrganizationUUID: organizationUUID, WorkspaceUUID: workspaceUUID, SandboxUUID: sandboxUUID,
		AllowedStates: []string{"running"}, NextState: "paused", NextPhase: SandboxPhasePaused,
	})
	return row.DBNow, row.PrevLeaseExpiresAt, paused, err
}

func (d *DB) FinishSandboxPause(ctx context.Context, sandbox EnvironmentSandbox) (bool, error) {
	rows, err := NewEnvironmentSandboxMapper(d.mapperDB).FinishPause(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, sandbox.PhaseStartedAt)
	return rows == 1, err
}

func (d *DB) AbortSandboxPause(ctx context.Context, sandbox EnvironmentSandbox, restoreLeaseExpiresAt *time.Time) (bool, error) {
	rows, err := NewEnvironmentSandboxMapper(d.mapperDB).AbortPause(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, sandbox.PhaseStartedAt, restoreLeaseExpiresAt)
	return rows == 1, err
}

func (d *DB) SettleSandboxToolExecutionIfIdle(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (bool, error) {
	var row sandboxPhaseSnapshotRow
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		params := environmentSandboxIdleTransitionParams{
			OrganizationUUID: organizationUUID,
			WorkspaceUUID:    workspaceUUID,
			SandboxUUID:      sandboxUUID,
		}
		mapper := NewEnvironmentSandboxMapper(executor)
		id, found, err := mapper.LockIdleCodeSession(ctx, params)
		if err != nil {
			return err
		}
		if found {
			params.CodeSessionUUID = &id
		}
		row, err = mapper.SettleToolExecutionIfIdle(ctx, params)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, row.delta())
	}
	return err == nil, err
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
	if input.RequireRunning && row.State != "running" {
		return SandboxPhaseDelta{}, ErrSandboxNotRunning
	}
	if input.RequireResumable {
		switch row.State {
		case "paused":
			if row.PausePending || !row.PhaseStartedAt.Equal(input.ExpectedPauseAt) {
				return SandboxPhaseDelta{}, ErrSandboxPauseChanged
			}
		case "running":
		default:
			return SandboxPhaseDelta{}, ErrSandboxNotRunning
		}
	}
	if row.State == "stopped" || row.State == "failed" {
		return SandboxPhaseDelta{}, nil
	}
	nextState := input.NextState
	if nextState == "" {
		nextState = row.State
	}
	hasRunningToolCall := false
	if nextState == "running" && (row.PhaseState == SandboxPhaseToolExecuting || input.NextPhase == SandboxPhaseToolExecuting) {
		hasRunningToolCall, err = mapper.HasRunningToolCall(ctx, row.OrganizationUUID, row.WorkspaceUUID, row.UUID)
		if err != nil {
			return SandboxPhaseDelta{}, err
		}
	}
	return settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, input, hasRunningToolCall)
}

func settleSandboxPhaseRowTx(ctx context.Context, mapper EnvironmentSandboxMapper, row environmentSandboxMapperRow, now time.Time, input SandboxPhaseTransition, hasRunningToolCall bool) (SandboxPhaseDelta, error) {
	if row.PhaseState == SandboxPhaseTerminal {
		return SandboxPhaseDelta{}, nil
	}
	if input.RequireRunningLease && (row.State != "running" || row.LeaseExpiresAt == nil) {
		return SandboxPhaseDelta{}, nil
	}
	nextState := input.NextState
	if nextState == "" {
		nextState = row.State
	}
	if row.State == "stopping" && nextState != "stopping" && nextState != "stopped" && nextState != "failed" {
		return SandboxPhaseDelta{}, nil
	}
	if now.Before(row.PhaseStartedAt) {
		now = row.PhaseStartedAt
	}
	requestedPhase := input.NextPhase
	if requestedPhase == "" {
		requestedPhase = phaseForSandboxState(nextState)
	}
	delta := computePhaseDelta(row.State, row.PhaseState, row.PhaseStartedAt, row.LeaseExpiresAt, row.PortProtectedUntil, now)
	leaseExpiresAt := row.LeaseExpiresAt
	if input.LeaseExpiresAt != nil {
		if row.State == "running" && nextState == "running" && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(*input.LeaseExpiresAt) {
			leaseExpiresAt = row.LeaseExpiresAt
		} else {
			leaseExpiresAt = input.LeaseExpiresAt
		}
	}
	portProtectedUntil := input.PortProtectedUntil
	if requestedPhase == SandboxPhasePortServing && portProtectedUntil == nil && leaseExpiresAt != nil {
		portProtectedUntil = leaseExpiresAt
	}
	nextPhase := resolveRunningSandboxPhase(row, nextState, requestedPhase, portProtectedUntil, now, hasRunningToolCall)
	if nextState == "paused" || nextState == "stopping" || nextState == "stopped" || nextState == "failed" {
		leaseExpiresAt = nil
	}
	var stoppedAt *time.Time
	if nextState == "stopped" || nextState == "failed" {
		stoppedAt, nextPhase, portProtectedUntil = &now, SandboxPhaseTerminal, nil
	}
	_, err := mapper.UpdatePhase(ctx, environmentSandboxPhaseParams{
		OrganizationUUID: row.OrganizationUUID, WorkspaceUUID: row.WorkspaceUUID, SandboxUUID: row.UUID,
		State: nextState, StopReason: input.StopReason, ProviderSandboxID: input.ProviderSandboxID,
		PhaseState: nextPhase, PhaseStartedAt: now,
		LeaseExpiresAt: leaseExpiresAt, PortProtectedUntil: portProtectedUntil, StoppedAt: stoppedAt, UpdatedAt: now,
	})
	return delta, err
}

func resolveRunningSandboxPhase(row environmentSandboxMapperRow, nextState, requestedPhase string, portProtectedUntil *time.Time, now time.Time, hasRunningToolCall bool) string {
	if nextState != "running" {
		return requestedPhase
	}
	if hasRunningToolCall && (row.PhaseState == SandboxPhaseToolExecuting || requestedPhase == SandboxPhaseToolExecuting) {
		return SandboxPhaseToolExecuting
	}
	if (portProtectedUntil != nil && portProtectedUntil.After(now)) || (row.PortProtectedUntil != nil && row.PortProtectedUntil.After(now)) {
		return SandboxPhasePortServing
	}
	if requestedPhase == SandboxPhaseToolExecuting {
		return SandboxPhaseIdleRunning
	}
	return requestedPhase
}
