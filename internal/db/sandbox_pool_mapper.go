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

type SandboxPoolMapper interface {
	FindByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (sandboxPoolRow, bool, error)
	InsertLeased(ctx context.Context, poolUUID string, key SandboxPoolKey, providerSandboxID, leasedSandboxUUID string, now time.Time) (sandboxPoolRow, error)
	AcquireIdle(ctx context.Context, key SandboxPoolKey, sandboxUUID string) (sandboxPoolRow, error)
	RetractAndReleaseBySandbox(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (sandboxPoolReleaseRow, error)
	CountLiveForKey(ctx context.Context, key SandboxPoolKey) (int64, error)
	CountPendingCreatingForKey(ctx context.Context, key SandboxPoolKey) (int64, error)
	FindStealablePausedSandbox(ctx context.Context, key SandboxPoolKey) (string, bool, error)
	ClaimExcessIdle(ctx context.Context, key SandboxPoolKey, limit int) ([]sandboxPoolRow, error)
	ClaimExpiredIdle(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ClaimOrphanedLeased(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ListDraining(ctx context.Context, limit int) ([]sandboxPoolRow, error)
	MarkDrainingByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
	MarkDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
}
