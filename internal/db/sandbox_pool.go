package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

type SandboxPoolKey struct {
	OrganizationUUID  string `json:"organization_uuid"`
	WorkspaceUUID     string `json:"workspace_uuid"`
	EnvironmentUUID   string `json:"environment_uuid"`
	Template          string `json:"template"`
	NetworkPolicyHash string `json:"network_policy_hash"`
}

type SandboxPoolEntry struct {
	UUID              string
	OrganizationUUID  string
	WorkspaceUUID     string
	EnvironmentUUID   string
	Template          string
	NetworkPolicyHash string
	ProviderSandboxID string
	State             string
	LeasedSandboxUUID *string
	LeaseCount        int64
	LastLeasedAt      time.Time
	LastReleasedAt    *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DestroyedAt       *time.Time
}

func (r sandboxPoolReleaseRow) entry() SandboxPoolEntry {
	return SandboxPoolEntry{
		UUID: r.UUID, OrganizationUUID: r.OrganizationUUID, WorkspaceUUID: r.WorkspaceUUID,
		EnvironmentUUID: r.EnvironmentUUID, Template: r.Template, NetworkPolicyHash: r.NetworkPolicyHash,
		ProviderSandboxID: r.ProviderSandboxID, State: r.State, LeasedSandboxUUID: r.LeasedSandboxUUID,
		LeaseCount: r.LeaseCount, LastLeasedAt: r.LastLeasedAt, LastReleasedAt: r.LastReleasedAt,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DestroyedAt: r.DestroyedAt,
	}
}

func (d *DB) GetSandboxPoolKeyByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (SandboxPoolKey, bool, error) {
	row, found, err := NewSandboxPoolMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID, poolEntryUUID)
	if err != nil || !found {
		return SandboxPoolKey{}, false, err
	}
	return SandboxPoolKey{row.OrganizationUUID, row.WorkspaceUUID, row.EnvironmentUUID, row.Template, row.NetworkPolicyHash}, true, nil
}

func (d *DB) RegisterLeasedPoolSandbox(ctx context.Context, key SandboxPoolKey, providerSandboxID, sandboxUUID string) (SandboxPoolEntry, error) {
	var entry SandboxPoolEntry
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		row, err := NewSandboxPoolMapper(executor).InsertLeased(ctx, uuid.NewV4().String(), key, providerSandboxID, sandboxUUID, time.Now().UTC())
		if err != nil {
			return err
		}
		if _, err := NewEnvironmentSandboxMapper(executor).BindPoolEntry(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID, row.UUID, providerSandboxID); err != nil {
			return err
		}
		entry = SandboxPoolEntry(row)
		return nil
	})
	return entry, err
}

func (d *DB) AcquirePooledSandbox(ctx context.Context, key SandboxPoolKey, sandboxUUID string) (SandboxPoolEntry, bool, error) {
	row, err := NewSandboxPoolMapper(d.mapperDB).AcquireIdle(ctx, key, sandboxUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return SandboxPoolEntry{}, false, nil
	}
	return SandboxPoolEntry(row), err == nil, err
}

func (d *DB) ClaimPausedSandboxForPoolSteal(ctx context.Context, key SandboxPoolKey) (EnvironmentSandbox, SandboxPhaseDelta, bool, error) {
	var stolen EnvironmentSandbox
	var delta SandboxPhaseDelta
	var claimed bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxUUID, found, err := NewSandboxPoolMapper(executor).FindStealablePausedSandbox(ctx, key)
		if err != nil || !found {
			return err
		}
		mapper := NewEnvironmentSandboxMapper(executor)
		reason := "pool_returning"
		deltaRow, err := mapper.TransitionIdleSandboxAtomic(ctx, environmentSandboxIdleTransitionParams{
			OrganizationUUID: key.OrganizationUUID, WorkspaceUUID: key.WorkspaceUUID, SandboxUUID: sandboxUUID,
			AllowedStates: []string{"paused"}, RequirePoolEntry: true,
			NextState: "stopping", NextPhase: SandboxPhaseStopping, StopReason: &reason,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		row, found, err := mapper.FindByUUID(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID)
		if err != nil || !found {
			return err
		}
		delta, stolen, claimed = deltaRow.delta(), row.sandbox(), true
		return nil
	})
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return stolen, delta, claimed, err
}

func (d *DB) BeginSandboxPoolReturn(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	reason := "pool_returning"
	return d.transitionIdleSandboxAtomic(ctx, environmentSandboxIdleTransitionParams{
		OrganizationUUID: organizationUUID, WorkspaceUUID: workspaceUUID, SandboxUUID: sandboxUUID,
		AllowedStates: []string{"running", "paused"}, RequirePoolEntry: true,
		NextState: "stopping", NextPhase: SandboxPhaseStopping, StopReason: &reason,
	})
}

func (d *DB) RetractAndReleaseSandboxToPool(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, maxIdlePerKey int) (SandboxPoolEntry, []SandboxPoolEntry, bool, error) {
	poolMapper := NewSandboxPoolMapper(d.mapperDB)
	row, err := poolMapper.RetractAndReleaseBySandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return SandboxPoolEntry{}, nil, false, nil
	}
	if err != nil {
		return SandboxPoolEntry{}, nil, false, err
	}
	released := row.entry()
	d.notifySandboxPhaseDelta(ctx, SandboxPhaseDelta{
		row.PreparingDeltaMS, row.ToolExecutingDeltaMS, row.PortServingDeltaMS,
		row.IdleRunningDeltaMS, row.PausedDeltaMS, row.StoppingDeltaMS,
	})
	if maxIdlePerKey < 0 || int(row.IdleCount) <= maxIdlePerKey {
		return released, nil, true, nil
	}
	key := SandboxPoolKey{row.OrganizationUUID, row.WorkspaceUUID, row.EnvironmentUUID, row.Template, row.NetworkPolicyHash}
	victims, err := poolMapper.ClaimExcessIdle(ctx, key, int(row.IdleCount)-maxIdlePerKey)
	return released, poolEntriesFromRows(victims), true, err
}

func (d *DB) ClaimExpiredPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]SandboxPoolEntry, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).ClaimExpiredIdle(ctx, cutoff, normalizePoolLimit(limit))
	return poolEntriesFromRows(rows), err
}

func (d *DB) ClaimOrphanedLeasedPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]SandboxPoolEntry, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).ClaimOrphanedLeased(ctx, cutoff, normalizePoolLimit(limit))
	return poolEntriesFromRows(rows), err
}

func (d *DB) ListDrainingPooledSandboxes(ctx context.Context, limit int) ([]SandboxPoolEntry, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).ListDraining(ctx, normalizePoolLimit(limit))
	return poolEntriesFromRows(rows), err
}

func normalizePoolLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}

func poolEntriesFromRows(rows []sandboxPoolRow) []SandboxPoolEntry {
	entries := make([]SandboxPoolEntry, len(rows))
	for i, row := range rows {
		entries[i] = SandboxPoolEntry(row)
	}
	return entries
}

func (d *DB) MarkPoolSandboxDraining(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDrainingByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) MarkPoolSandboxDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDestroyedByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) CountLivePooledSandboxesForKey(ctx context.Context, key SandboxPoolKey) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountLiveForKey(ctx, key)
}

func (d *DB) CountPendingCreatingSandboxesForKey(ctx context.Context, key SandboxPoolKey) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountPendingCreatingForKey(ctx, key)
}
