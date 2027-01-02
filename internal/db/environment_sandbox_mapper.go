package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper EnvironmentSandboxMapper -sql ./environment_sandbox_mapper.xml -out ./environment_sandbox_mapper.sqlmap.gen.go -dialect postgres

type environmentSandboxMapperRow struct {
	UUID                  string     `db:"uuid"`
	ExternalID            string     `db:"external_id"`
	OrganizationUUID      string     `db:"organization_uuid"`
	WorkspaceUUID         string     `db:"workspace_uuid"`
	EnvironmentUUID       string     `db:"environment_uuid"`
	EnvironmentExternalID string     `db:"environment_external_id"`
	WorkUUID              *string    `db:"work_uuid"`
	WorkExternalID        *string    `db:"work_external_id"`
	Provider              string     `db:"provider"`
	Template              string     `db:"template"`
	ProviderSandboxID     *string    `db:"provider_sandbox_id"`
	State                 string     `db:"state"`
	StopReason            *string    `db:"stop_reason"`
	Metadata              []byte     `db:"metadata"`
	LastError             *string    `db:"last_error"`
	PhaseState            string     `db:"phase_state"`
	PhaseStartedAt        time.Time  `db:"phase_started_at"`
	LeaseExpiresAt        *time.Time `db:"lease_expires_at"`
	PortProtectedUntil    *time.Time `db:"port_protected_until"`
	CreatedAt             time.Time  `db:"created_at"`
	UpdatedAt             time.Time  `db:"updated_at"`
	StoppedAt             *time.Time `db:"stopped_at"`
	PausePending          bool       `db:"pause_pending"`
	DBNow                 time.Time  `db:"db_now"`
}

type environmentSandboxWriteParams struct {
	UUID                  string
	ExternalID            string
	OrganizationUUID      string
	WorkspaceUUID         string
	EnvironmentUUID       string
	EnvironmentExternalID string
	WorkUUID              *string
	WorkExternalID        *string
	Provider              string
	Template              string
	ProviderSandboxID     *string
	State                 string
	Metadata              []byte
	LastError             *string
	CreatedAt             time.Time
}

type environmentSandboxStateParams struct {
	WorkspaceUUID     string
	ExternalID        string
	State             string
	StopReason        *string
	ProviderSandboxID *string
	LastError         *string
	StoppedAt         *time.Time
}

type environmentSandboxMarkRunningParams struct {
	WorkspaceUUID     string
	SandboxUUID       string
	ExternalID        string
	ProviderSandboxID string
	InitialPhase      string
	ToolCallReadyAt   time.Time
	LeaseExpiresAt    *time.Time
}

type environmentSandboxRetireCreatingParams struct {
	WorkspaceUUID     string
	SandboxUUID       string
	ExternalID        string
	ProviderSandboxID string
	LastError         string
}

type environmentSandboxFailParams struct {
	WorkspaceUUID     string
	SandboxUUID       string
	ExternalID        string
	ProviderSandboxID *string
	LastError         string
	StoppedAt         time.Time
}

type environmentSandboxForceStopParams struct {
	WorkspaceUUID     string
	ExternalID        string
	ProviderSandboxID string
	LastError         *string
}

type environmentSandboxStopStatusRow struct {
	State             string  `db:"state"`
	ProviderSandboxID *string `db:"provider_sandbox_id"`
}

type environmentSandboxPhaseParams struct {
	OrganizationUUID   string
	WorkspaceUUID      string
	SandboxUUID        string
	State              string
	StopReason         *string
	ProviderSandboxID  *string
	PhaseState         string
	PhaseStartedAt     time.Time
	LeaseExpiresAt     *time.Time
	PortProtectedUntil *time.Time
	StoppedAt          *time.Time
	UpdatedAt          time.Time
}

type environmentSandboxRecoveryParams struct {
	TraceParent           *string
	CodeSessionExternalID string
	ProviderSandboxID     string
	LastError             string
}

type environmentSandboxIdleTransitionParams struct {
	CodeSessionUUID  *string
	OrganizationUUID string
	WorkspaceUUID    string
	SandboxUUID      string
	AllowedStates    []string
	NextState        string
	NextPhase        string
	StopReason       *string
}

type sandboxStateTransitionRow struct {
	State                  string     `db:"state"`
	PrevState              string     `db:"prev_state"`
	PrevPhaseState         string     `db:"prev_phase_state"`
	PrevPhaseStartedAt     time.Time  `db:"prev_phase_started_at"`
	PrevLeaseExpiresAt     *time.Time `db:"prev_lease_expires_at"`
	PrevPortProtectedUntil *time.Time `db:"prev_port_protected_until"`
	DBNow                  time.Time  `db:"db_now"`
}

func (r sandboxStateTransitionRow) delta() SandboxPhaseDelta {
	return computePhaseDelta(r.PrevState, r.PrevPhaseState, r.PrevPhaseStartedAt, r.PrevLeaseExpiresAt, r.PrevPortProtectedUntil, r.DBNow)
}

type EnvironmentSandboxMapper interface {
	FindPendingForWork(ctx context.Context, organizationUUID, workspaceUUID, workUUID string) (environmentSandboxMapperRow, bool, error)
	FindByUUID(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxMapperRow, bool, error)
	HasRunningToolCall(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (bool, error)
	LockByUUID(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxMapperRow, bool, error)
	MarkRunningAtomic(ctx context.Context, workspaceUUID, externalID, providerSandboxID, initialPhase string, leaseExpiresAt time.Time) (sandboxStateTransitionRow, error)
	FinishPause(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, pauseStartedAt time.Time) (int64, error)
	AbortPause(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, pauseStartedAt time.Time, restoreLeaseExpiresAt *time.Time) (int64, error)
	LockIdleCodeSession(ctx context.Context, params environmentSandboxIdleTransitionParams) (string, bool, error)
	TransitionIdleSandboxAtomic(ctx context.Context, params environmentSandboxIdleTransitionParams) (sandboxPhaseSnapshotRow, error)
	SettleToolExecutionIfIdle(ctx context.Context, params environmentSandboxIdleTransitionParams) (sandboxPhaseSnapshotRow, error)
	Insert(ctx context.Context, params environmentSandboxWriteParams) (environmentSandboxMapperRow, error)
	LockOwnerSession(ctx context.Context, workspaceUUID, sandboxExternalID string) (string, bool, error)
	UpdateState(ctx context.Context, params environmentSandboxStateParams) (sandboxStateTransitionRow, error)
	UpdatePhase(ctx context.Context, params environmentSandboxPhaseParams) (int64, error)
	MarkBrainRunning(ctx context.Context, params environmentSandboxMarkRunningParams) (sandboxStateTransitionRow, error)
	RetireCreating(ctx context.Context, params environmentSandboxRetireCreatingParams) (int64, error)
	FailOwned(ctx context.Context, params environmentSandboxFailParams) (int64, error)
	DeferFailedKillToStopping(ctx context.Context, params environmentSandboxRetireCreatingParams) (sandboxPhaseSnapshotRow, error)
	ClaimStopping(ctx context.Context, params environmentSandboxForceStopParams) (int64, error)
	FindStopStatus(ctx context.Context, workspaceUUID, externalID string) (environmentSandboxStopStatusRow, bool, error)
	RecordStoppingError(ctx context.Context, params environmentSandboxForceStopParams) (int64, error)
	FindActiveForWork(ctx context.Context, workspaceUUID, environmentExternalID, workExternalID string) (environmentSandboxMapperRow, error)
	ListForForceStop(ctx context.Context, workspaceUUID, workUUID string) ([]environmentSandboxMapperRow, error)
	FindByCodeSessionExternalIDAndStates(ctx context.Context, codeSessionExternalID string, sandboxStates, workerStatuses []string) (environmentSandboxMapperRow, error)
	ScheduleRecoveryForCodeSession(ctx context.Context, params environmentSandboxRecoveryParams) ([]sandboxPhaseSnapshotRow, error)
}
