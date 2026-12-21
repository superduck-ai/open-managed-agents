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
	PoolEntryUUID         *string   `db:"pool_entry_uuid"`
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

type SandboxLifecycleMapper interface {
	ListRemovedForSession(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]sandboxLifecycleRow, error)
	ListCandidates(ctx context.Context, cutoff, creatingCutoff time.Time, after string, limit int, reclaim bool) ([]sandboxLifecycleRow, error)
	FindTarget(ctx context.Context, scope sandboxLifecycleScope) (sandboxLifecycleRow, bool, error)
	LockTarget(ctx context.Context, scope sandboxLifecycleScope) (sandboxLifecycleRow, bool, error)
	Claim(ctx context.Context, codeSessionUUID, sandboxUUID string, cutoff time.Time) (int64, error)
	BeginRemovalStop(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]sandboxPhaseSnapshotRow, error)
	BeginCodeSessionTerminationStop(ctx context.Context, organizationUUID, workspaceUUID, codeSessionExternalID string) ([]sandboxPhaseSnapshotRow, error)
	ReconcileExpiredRunning(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPhaseSnapshotRow, error)
}
