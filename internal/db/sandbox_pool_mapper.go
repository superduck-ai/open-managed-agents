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
	UUID                   string     `db:"uuid"`
	OrganizationUUID       string     `db:"organization_uuid"`
	WorkspaceUUID          string     `db:"workspace_uuid"`
	EnvironmentUUID        string     `db:"environment_uuid"`
	Template               string     `db:"template"`
	NetworkPolicyHash      string     `db:"network_policy_hash"`
	ProviderSandboxID      string     `db:"provider_sandbox_id"`
	State                  string     `db:"state"`
	LeasedSandboxUUID      *string    `db:"leased_sandbox_uuid"`
	LeaseCount             int64      `db:"lease_count"`
	LastLeasedAt           time.Time  `db:"last_leased_at"`
	LastReleasedAt         *time.Time `db:"last_released_at"`
	CreatedAt              time.Time  `db:"created_at"`
	UpdatedAt              time.Time  `db:"updated_at"`
	DestroyedAt            *time.Time `db:"destroyed_at"`
	PrevState              string     `db:"prev_state"`
	PrevPhaseState         string     `db:"prev_phase_state"`
	PrevPhaseStartedAt     time.Time  `db:"prev_phase_started_at"`
	PrevLeaseExpiresAt     *time.Time `db:"prev_lease_expires_at"`
	PrevPortProtectedUntil *time.Time `db:"prev_port_protected_until"`
	DBNow                  time.Time  `db:"db_now"`
}

type stalePoolReservationRow struct {
	SandboxUUID       string    `db:"uuid"`
	OrganizationUUID  string    `db:"organization_uuid"`
	WorkspaceUUID     string    `db:"workspace_uuid"`
	EnvironmentUUID   string    `db:"environment_uuid"`
	Template          string    `db:"template"`
	NetworkPolicyHash string    `db:"pool_create_hash"`
	PhaseStartedAt    time.Time `db:"phase_started_at"`
}

type sandboxPoolUsageRow struct {
	Live     int `db:"live"`
	Idle     int `db:"idle"`
	Paused   int `db:"paused"`
	Creating int `db:"creating"`
}

type SandboxPoolMapper interface {
	FindByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (sandboxPoolRow, bool, error)
	InsertLeased(ctx context.Context, poolUUID string, key SandboxPoolKey, providerSandboxID, leasedSandboxUUID string, now time.Time) (sandboxPoolRow, error)
	InsertDraining(ctx context.Context, poolUUID string, key SandboxPoolKey, providerSandboxID string, now time.Time) (int64, error)
	AcquireIdle(ctx context.Context, key SandboxPoolKey, sandboxUUID string) (sandboxPoolRow, error)
	RetractAndReleaseBySandbox(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (sandboxPoolReleaseRow, error)
	CountIdleForKey(ctx context.Context, key SandboxPoolKey) (int64, error)
	LockCreates(ctx context.Context, environmentUUID string) error
	UsageForKey(ctx context.Context, key SandboxPoolKey) (sandboxPoolUsageRow, error)
	ListPausedLeases(ctx context.Context, key SandboxPoolKey) ([]sandboxPoolRow, error)
	CountPendingCreatingForKey(ctx context.Context, key SandboxPoolKey) (int64, error)
	CountActivePeerSessionsForEnv(ctx context.Context, organizationUUID, workspaceUUID, environmentUUID string) (int64, error)
	ListStaleReservations(ctx context.Context, cutoff time.Time, limit int) ([]stalePoolReservationRow, error)
	RetireStaleReservation(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (int64, error)
	ClaimExcessIdle(ctx context.Context, key SandboxPoolKey, limit int) ([]sandboxPoolRow, error)
	ClaimExpiredIdle(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ClaimOrphanedLeased(ctx context.Context, cutoff time.Time, limit int) ([]sandboxPoolRow, error)
	ListDraining(ctx context.Context, limit int) ([]sandboxPoolRow, error)
	MarkDrainingBySandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID string) (int64, error)
	TouchDrainingByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
	MarkDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) (int64, error)
	MarkDestroyedBySandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID string) (int64, error)
}
