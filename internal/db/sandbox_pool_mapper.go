package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SandboxPoolMapper -sql ./sandbox_pool_mapper.xml -out ./sandbox_pool_mapper.sqlmap.gen.go -dialect postgres

type sandboxPoolRow struct {
	UUID              string     `db:"uuid"`
	OrganizationUUID  string     `db:"organization_uuid"`
	WorkspaceUUID     string     `db:"workspace_uuid"`
	EnvironmentUUID   string     `db:"environment_uuid"`
	Template          string     `db:"template"`
	NetworkPolicyHash string     `db:"network_policy_hash"`
	ProviderSandboxID string     `db:"provider_sandbox_id"`
	State             string     `db:"state"`
	LeasedSandboxUUID *string    `db:"leased_sandbox_uuid"`
	LeaseCount        int64      `db:"lease_count"`
	LastLeasedAt      time.Time  `db:"last_leased_at"`
	LastReleasedAt    *time.Time `db:"last_released_at"`
	CreatedAt         time.Time  `db:"created_at"`
	UpdatedAt         time.Time  `db:"updated_at"`
	DestroyedAt       *time.Time `db:"destroyed_at"`
}

type sandboxPoolKeyParams struct {
	OrganizationUUID  string
	WorkspaceUUID     string
	EnvironmentUUID   string
	Template          string
	NetworkPolicyHash string
}

type sandboxPoolInsertParams struct {
	UUID              string
	OrganizationUUID  string
	WorkspaceUUID     string
	EnvironmentUUID   string
	Template          string
	NetworkPolicyHash string
	ProviderSandboxID string
	LeasedSandboxUUID string
	Now               time.Time
}

type sandboxPoolTransferRow struct {
	UUID              string     `db:"uuid"`
	OrganizationUUID  string     `db:"organization_uuid"`
	WorkspaceUUID     string     `db:"workspace_uuid"`
	EnvironmentUUID   string     `db:"environment_uuid"`
	Template          string     `db:"template"`
	NetworkPolicyHash string     `db:"network_policy_hash"`
	ProviderSandboxID string     `db:"provider_sandbox_id"`
	State             string     `db:"state"`
	LeasedSandboxUUID *string    `db:"leased_sandbox_uuid"`
	LeaseCount        int64      `db:"lease_count"`
	LastLeasedAt      time.Time  `db:"last_leased_at"`
	LastReleasedAt    *time.Time `db:"last_released_at"`
	CreatedAt         time.Time  `db:"created_at"`
	UpdatedAt         time.Time  `db:"updated_at"`
	DestroyedAt       *time.Time `db:"destroyed_at"`
	PrevPhaseState    string     `db:"prev_phase_state"`
	PhaseElapsedMS    int64      `db:"phase_elapsed_ms"`
}

func (r sandboxPoolTransferRow) poolRow() sandboxPoolRow {
	return sandboxPoolRow{
		UUID:              r.UUID,
		OrganizationUUID:  r.OrganizationUUID,
		WorkspaceUUID:     r.WorkspaceUUID,
		EnvironmentUUID:   r.EnvironmentUUID,
		Template:          r.Template,
		NetworkPolicyHash: r.NetworkPolicyHash,
		ProviderSandboxID: r.ProviderSandboxID,
		State:             r.State,
		LeasedSandboxUUID: r.LeasedSandboxUUID,
		LeaseCount:        r.LeaseCount,
		LastLeasedAt:      r.LastLeasedAt,
		LastReleasedAt:    r.LastReleasedAt,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
		DestroyedAt:       r.DestroyedAt,
	}
}

type sandboxPoolReleaseRow struct {
	UUID                 string     `db:"uuid"`
	OrganizationUUID     string     `db:"organization_uuid"`
	WorkspaceUUID        string     `db:"workspace_uuid"`
	EnvironmentUUID      string     `db:"environment_uuid"`
	Template             string     `db:"template"`
	NetworkPolicyHash    string     `db:"network_policy_hash"`
	ProviderSandboxID    string     `db:"provider_sandbox_id"`
	State                string     `db:"state"`
	LeasedSandboxUUID    *string    `db:"leased_sandbox_uuid"`
	LeaseCount           int64      `db:"lease_count"`
	LastLeasedAt         time.Time  `db:"last_leased_at"`
	LastReleasedAt       *time.Time `db:"last_released_at"`
	CreatedAt            time.Time  `db:"created_at"`
	UpdatedAt            time.Time  `db:"updated_at"`
	DestroyedAt          *time.Time `db:"destroyed_at"`
	PreparingDeltaMS     int64      `db:"preparing_delta_ms"`
	ToolExecutingDeltaMS int64      `db:"tool_executing_delta_ms"`
	PortServingDeltaMS   int64      `db:"port_serving_delta_ms"`
	IdleRunningDeltaMS   int64      `db:"idle_running_delta_ms"`
	PausedDeltaMS        int64      `db:"paused_delta_ms"`
	StoppingDeltaMS      int64      `db:"stopping_delta_ms"`
	IdleCount            int64      `db:"idle_count"`
}

func (r sandboxPoolReleaseRow) poolRow() sandboxPoolRow {
	return sandboxPoolRow{
		UUID:              r.UUID,
		OrganizationUUID:  r.OrganizationUUID,
		WorkspaceUUID:     r.WorkspaceUUID,
		EnvironmentUUID:   r.EnvironmentUUID,
		Template:          r.Template,
		NetworkPolicyHash: r.NetworkPolicyHash,
		ProviderSandboxID: r.ProviderSandboxID,
		State:             r.State,
		LeasedSandboxUUID: r.LeasedSandboxUUID,
		LeaseCount:        r.LeaseCount,
		LastLeasedAt:      r.LastLeasedAt,
		LastReleasedAt:    r.LastReleasedAt,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
		DestroyedAt:       r.DestroyedAt,
	}
}

func (r sandboxPoolReleaseRow) phaseDelta() SandboxPhaseDelta {
	return SandboxPhaseDelta{
		PreparingMS:     r.PreparingDeltaMS,
		ToolExecutingMS: r.ToolExecutingDeltaMS,
		PortServingMS:   r.PortServingDeltaMS,
		IdleRunningMS:   r.IdleRunningDeltaMS,
		PausedMS:        r.PausedDeltaMS,
		StoppingMS:      r.StoppingDeltaMS,
	}
}

type SandboxPoolMapper interface {
	FindByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (sandboxPoolRow, bool, error)
	InsertLeased(ctx context.Context, params sandboxPoolInsertParams) (sandboxPoolRow, error)
	AcquireIdle(ctx context.Context, key sandboxPoolKeyParams, sandboxUUID string) (sandboxPoolRow, error)
	TransferLeaseBySandbox(ctx context.Context, organizationUUID, workspaceUUID, oldSandboxUUID, newSandboxUUID string) (sandboxPoolTransferRow, error)
	RetractAndReleaseBySandbox(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (sandboxPoolReleaseRow, error)
	ReleaseBySandbox(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (sandboxPoolRow, error)
	CountIdleForKey(ctx context.Context, key sandboxPoolKeyParams) (int64, error)
	CountIdlePeersForEntry(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (int64, error)
	CountLiveForKey(ctx context.Context, key sandboxPoolKeyParams) (int64, error)
	CountPendingCreatingForKey(ctx context.Context, key sandboxPoolKeyParams) (int64, error)
	FindStealablePausedSandbox(ctx context.Context, key sandboxPoolKeyParams) (string, bool, error)
	ClaimExcessIdle(ctx context.Context, key sandboxPoolKeyParams, limit int) ([]sandboxPoolRow, error)
	ClaimExpiredIdle(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ClaimOrphanedLeased(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ListDraining(ctx context.Context, limit int) ([]sandboxPoolRow, error)
	MarkDrainingByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
	MarkDestroyedByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (int64, error)
	MarkDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
	CountLiveForTenant(ctx context.Context, organizationUUID, workspaceUUID string) (int64, error)
}
