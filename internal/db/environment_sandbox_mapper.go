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
	PreparingMS           int64      `db:"preparing_ms"`
	ToolExecutingMS       int64      `db:"tool_executing_ms"`
	PortServingMS         int64      `db:"port_serving_ms"`
	IdleRunningMS         int64      `db:"idle_running_ms"`
	PausedMS              int64      `db:"paused_ms"`
	StoppingMS            int64      `db:"stopping_ms"`
	LeaseExpiresAt        *time.Time `db:"lease_expires_at"`
	ProviderLeaseCount    int64      `db:"provider_lease_count"`
	PoolEntryUUID         *string    `db:"pool_entry_uuid"`
	CreatedAt             time.Time  `db:"created_at"`
	UpdatedAt             time.Time  `db:"updated_at"`
	StoppedAt             *time.Time `db:"stopped_at"`
	DBNow                 time.Time  `db:"db_now"`
	HasActiveToolCalls    bool       `db:"has_active_tool_calls"`
	RemovalReason         *string    `db:"removal_reason"`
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
	PoolEntryUUID         *string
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

type environmentSandboxPhaseParams struct {
	OrganizationUUID   string
	WorkspaceUUID      string
	SandboxUUID        string
	State              string
	StopReason         *string
	ProviderSandboxID  *string
	PhaseState         string
	PhaseStartedAt     time.Time
	PreparingMS        int64
	ToolExecutingMS    int64
	PortServingMS      int64
	IdleRunningMS      int64
	PausedMS           int64
	StoppingMS         int64
	LeaseExpiresAt     *time.Time
	ProviderLeaseCount int64
	StoppedAt          *time.Time
	UpdatedAt          time.Time
}

type environmentSandboxRecoveryParams struct {
	TraceParent           *string
	CodeSessionExternalID string
	ProviderSandboxID     string
	LastError             string
}

type environmentSandboxMarkRunningParams struct {
	WorkspaceUUID     string
	ExternalID        string
	ProviderSandboxID string
	InitialPhase      string
	LeaseExpiresAt    time.Time
}

type environmentSandboxPhaseDeltaRow struct {
	PrevPhaseState string `db:"prev_phase_state"`
	PhaseElapsedMS int64  `db:"phase_elapsed_ms"`
}

type environmentSandboxReturnDeltaRow struct {
	PreparingDeltaMS     int64 `db:"preparing_delta_ms"`
	ToolExecutingDeltaMS int64 `db:"tool_executing_delta_ms"`
	PortServingDeltaMS   int64 `db:"port_serving_delta_ms"`
	IdleRunningDeltaMS   int64 `db:"idle_running_delta_ms"`
	PausedDeltaMS        int64 `db:"paused_delta_ms"`
	StoppingDeltaMS      int64 `db:"stopping_delta_ms"`
}

func (r environmentSandboxReturnDeltaRow) phaseDelta() SandboxPhaseDelta {
	return SandboxPhaseDelta{
		PreparingMS:     r.PreparingDeltaMS,
		ToolExecutingMS: r.ToolExecutingDeltaMS,
		PortServingMS:   r.PortServingDeltaMS,
		IdleRunningMS:   r.IdleRunningDeltaMS,
		PausedMS:        r.PausedDeltaMS,
		StoppingMS:      r.StoppingDeltaMS,
	}
}

type EnvironmentSandboxMapper interface {
	FindPendingForWork(ctx context.Context, organizationUUID, workspaceUUID, workUUID string) (environmentSandboxMapperRow, bool, error)
	FindByUUID(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxMapperRow, bool, error)
	LockByUUID(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxMapperRow, bool, error)
	LockForPoolOp(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxMapperRow, bool, error)
	LockByExternalID(ctx context.Context, workspaceUUID, externalID string) (environmentSandboxMapperRow, bool, error)
	MarkRunningAtomic(ctx context.Context, params environmentSandboxMarkRunningParams) (environmentSandboxPhaseDeltaRow, error)
	BeginPoolReturnAtomic(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (environmentSandboxReturnDeltaRow, error)
	Insert(ctx context.Context, params environmentSandboxWriteParams) (environmentSandboxMapperRow, error)
	LockOwnerSession(ctx context.Context, workspaceUUID, sandboxExternalID string) (string, bool, error)
	LockCodeSessionForSandbox(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (string, bool, error)
	UpdateState(ctx context.Context, params environmentSandboxStateParams) error
	UpdatePhase(ctx context.Context, params environmentSandboxPhaseParams) (int64, error)
	ResetPreparingStart(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (int64, error)
	BindPoolEntry(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID, poolEntryUUID, providerSandboxID string) (int64, error)
	BindPoolEntryAndResetPreparing(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID, poolEntryUUID, providerSandboxID string) (int64, error)
	FindActiveForWork(ctx context.Context, workspaceUUID, environmentExternalID, workExternalID string) (environmentSandboxMapperRow, error)
	FindActiveByCodeSessionExternalIDAndWorkerStatuses(ctx context.Context, codeSessionExternalID string, workerStatuses []string) (environmentSandboxMapperRow, error)
	FindResumableByCodeSessionExternalIDAndWorkerStatuses(ctx context.Context, codeSessionExternalID string, workerStatuses []string) (environmentSandboxMapperRow, error)
	ScheduleRecoveryForCodeSession(ctx context.Context, params environmentSandboxRecoveryParams) ([]sandboxPhaseDeltaRow, error)
}
