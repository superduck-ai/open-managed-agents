package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SandboxLifecycleMapper -sql ./sandbox_lifecycle_mapper.xml -out ./sandbox_lifecycle_mapper.sqlmap.gen.go -dialect postgres

type sandboxLifecycleRow struct {
	OrganizationUUID      string    `db:"organization_uuid"`
	WorkspaceUUID         string    `db:"workspace_uuid"`
	SessionExternalID     string    `db:"session_external_id"`
	CodeSessionExternalID string    `db:"code_session_external_id"`
	CodeSessionUUID       string    `db:"code_session_uuid"`
	SandboxUUID           string    `db:"sandbox_uuid"`
	ProviderSandboxID     string    `db:"provider_sandbox_id"`
	State                 string    `db:"state"`
	StopReason            *string   `db:"stop_reason"`
	PhaseStartedAt        time.Time `db:"phase_started_at"`
	OrphanReason          string    `db:"orphan_reason"`
}

type sandboxLifecycleScope struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SandboxUUID      string
}

type sandboxPhaseDeltaRow struct {
	PreparingMS     int64 `db:"preparing_ms"`
	ToolExecutingMS int64 `db:"tool_executing_ms"`
	PortServingMS   int64 `db:"port_serving_ms"`
	IdleRunningMS   int64 `db:"idle_running_ms"`
	PausedMS        int64 `db:"paused_ms"`
	StoppingMS      int64 `db:"stopping_ms"`
}

func (r sandboxPhaseDeltaRow) delta() SandboxPhaseDelta {
	return SandboxPhaseDelta{
		PreparingMS:     r.PreparingMS,
		ToolExecutingMS: r.ToolExecutingMS,
		PortServingMS:   r.PortServingMS,
		IdleRunningMS:   r.IdleRunningMS,
		PausedMS:        r.PausedMS,
		StoppingMS:      r.StoppingMS,
	}
}

func sandboxPhaseDeltas(rows []sandboxPhaseDeltaRow) []SandboxPhaseDelta {
	deltas := make([]SandboxPhaseDelta, 0, len(rows))
	for _, row := range rows {
		deltas = append(deltas, row.delta())
	}
	return deltas
}

type SandboxLifecycleMapper interface {
	ListRemovedForSession(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]sandboxLifecycleRow, error)
	ListCandidates(ctx context.Context, cutoff, creatingCutoff time.Time, after string, limit int, reclaim bool) ([]sandboxLifecycleRow, error)
	FindTarget(ctx context.Context, scope sandboxLifecycleScope) (sandboxLifecycleRow, bool, error)
	LockTarget(ctx context.Context, scope sandboxLifecycleScope) (sandboxLifecycleRow, bool, error)
	Claim(ctx context.Context, codeSessionUUID, sandboxUUID string, cutoff time.Time) (int64, error)
	BeginStop(ctx context.Context, scope sandboxLifecycleScope, stopReason string) (int64, error)
	BeginOrphanStop(ctx context.Context, scope sandboxLifecycleScope, stopReason string) (int64, error)
	FinishStop(ctx context.Context, scope sandboxLifecycleScope) (int64, error)
	BeginRemovalStop(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]sandboxPhaseDeltaRow, error)
	BeginCodeSessionTerminationStop(ctx context.Context, organizationUUID, workspaceUUID, codeSessionExternalID string) ([]sandboxPhaseDeltaRow, error)
	ReconcileExpiredRunning(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPhaseDeltaRow, error)
}
