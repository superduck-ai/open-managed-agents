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

func (r sandboxPoolReleaseRow) delta() SandboxPhaseDelta {
	return computePhaseDelta(r.PrevState, r.PrevPhaseState, r.PrevPhaseStartedAt, r.PrevLeaseExpiresAt, r.PrevPortProtectedUntil, r.DBNow)
}

func (d *DB) GetSandboxPoolEntryByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (SandboxPoolEntry, bool, error) {
	row, found, err := NewSandboxPoolMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID, poolEntryUUID)
	if err != nil || !found {
		return SandboxPoolEntry{}, false, err
	}
	return SandboxPoolEntry(row), true, nil
}

func (d *DB) GetSandboxPoolKeyByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (SandboxPoolKey, bool, error) {
	entry, found, err := d.GetSandboxPoolEntryByUUID(ctx, organizationUUID, workspaceUUID, poolEntryUUID)
	if err != nil || !found {
		return SandboxPoolKey{}, false, err
	}
	return SandboxPoolKey{entry.OrganizationUUID, entry.WorkspaceUUID, entry.EnvironmentUUID, entry.Template, entry.NetworkPolicyHash}, true, nil
}

func (d *DB) RegisterLeasedPoolSandbox(ctx context.Context, key SandboxPoolKey, providerSandboxID, sandboxUUID string) (SandboxPoolEntry, error) {
	var entry SandboxPoolEntry
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxPoolMapper(executor)
		if err := mapper.LockCreates(ctx, key.EnvironmentUUID); err != nil {
			return err
		}
		row, err := mapper.InsertLeased(ctx, uuid.NewV4().String(), key, providerSandboxID, sandboxUUID, time.Now().UTC())
		if err != nil {
			return err
		}
		rows, err := NewEnvironmentSandboxMapper(executor).BindPoolEntry(ctx, key, sandboxUUID, row.UUID, providerSandboxID)
		if err != nil {
			return err
		}
		if rows == 0 {
			return sql.ErrNoRows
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

func (d *DB) RecordOrphanDrainingPoolSandbox(ctx context.Context, key SandboxPoolKey, providerSandboxID string) error {
	if providerSandboxID == "" || key.NetworkPolicyHash == "" {
		return ErrInvalidState
	}
	_, err := NewSandboxPoolMapper(d.mapperDB).InsertDraining(ctx, uuid.NewV4().String(), key, providerSandboxID, time.Now().UTC())
	return err
}

func (d *DB) BeginSandboxPoolReturn(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	reason := "pool_returning"
	row, began, err := d.transitionIdleSandboxAtomic(ctx, environmentSandboxIdleTransitionParams{
		OrganizationUUID: organizationUUID, WorkspaceUUID: workspaceUUID, SandboxUUID: sandboxUUID,
		AllowedStates: []string{"running", "paused"}, RequirePoolEntry: true, RequireSessionIdle: true,
		NextState: "stopping", NextPhase: SandboxPhaseStopping, StopReason: &reason,
	})
	return row.delta(), began, err
}

type StalePoolReservation struct {
	SandboxUUID       string
	OrganizationUUID  string
	WorkspaceUUID     string
	EnvironmentUUID   string
	Template          string
	NetworkPolicyHash string
	PhaseStartedAt    time.Time
}

func (r StalePoolReservation) PoolKey() SandboxPoolKey {
	return SandboxPoolKey{
		OrganizationUUID:  r.OrganizationUUID,
		WorkspaceUUID:     r.WorkspaceUUID,
		EnvironmentUUID:   r.EnvironmentUUID,
		Template:          r.Template,
		NetworkPolicyHash: r.NetworkPolicyHash,
	}
}

func (d *DB) RetireFailedPoolLeaseAndClearBinding(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID, providerSandboxID, sandboxUUID string, destroyed bool) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		poolMapper := NewSandboxPoolMapper(executor)
		var poolRows int64
		var err error
		if destroyed {
			poolRows, err = poolMapper.MarkDestroyedBySandbox(ctx, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID)
		} else {
			poolRows, err = poolMapper.MarkDrainingBySandbox(ctx, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID)
		}
		if err != nil {
			return err
		}
		if poolRows != 1 {
			return ErrInvalidState
		}
		sbxRows, err := NewEnvironmentSandboxMapper(executor).ClearPoolBinding(ctx, organizationUUID, workspaceUUID, sandboxUUID, poolEntryUUID, providerSandboxID)
		if err != nil {
			return err
		}
		if sbxRows != 1 {
			return ErrInvalidState
		}
		return nil
	})
}

func (d *DB) RetractAndReleaseSandboxToPool(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, maxIdlePerKey int) (SandboxPoolEntry, []SandboxPoolEntry, bool, error) {
	var released SandboxPoolEntry
	var victims []SandboxPoolEntry
	var delta SandboxPhaseDelta
	var ok bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sbxRow, found, err := NewEnvironmentSandboxMapper(executor).FindByUUID(ctx, organizationUUID, workspaceUUID, sandboxUUID)
		if err != nil || !found {
			return err
		}
		poolMapper := NewSandboxPoolMapper(executor)
		if err := poolMapper.LockCreates(ctx, sbxRow.EnvironmentUUID); err != nil {
			return err
		}
		row, err := poolMapper.RetractAndReleaseBySandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		released = row.entry()
		delta = row.delta()
		if maxIdlePerKey >= 0 {
			key := SandboxPoolKey{row.OrganizationUUID, row.WorkspaceUUID, row.EnvironmentUUID, row.Template, row.NetworkPolicyHash}
			idleCount, err := poolMapper.CountIdleForKey(ctx, key)
			if err != nil {
				return err
			}
			if int(idleCount) > maxIdlePerKey {
				victimRows, err := poolMapper.ClaimExcessIdle(ctx, key, int(idleCount)-maxIdlePerKey)
				if err != nil {
					return err
				}
				victims = poolEntriesFromRows(victimRows)
			}
		}
		ok = true
		return nil
	})
	if err != nil || !ok {
		return SandboxPoolEntry{}, nil, false, err
	}
	d.notifySandboxPhaseDelta(ctx, delta)
	return released, victims, true, nil
}

func (d *DB) TrimExcessIdlePooledSandboxes(ctx context.Context, key SandboxPoolKey, maxIdlePerKey int) ([]SandboxPoolEntry, error) {
	if maxIdlePerKey < 0 || key.EnvironmentUUID == "" || key.NetworkPolicyHash == "" {
		return nil, nil
	}
	var victims []SandboxPoolEntry
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		poolMapper := NewSandboxPoolMapper(executor)
		if err := poolMapper.LockCreates(ctx, key.EnvironmentUUID); err != nil {
			return err
		}
		pending, err := poolMapper.CountPendingCreatingForKey(ctx, key)
		if err != nil || pending > 0 {
			return err
		}
		idleCount, err := poolMapper.CountIdleForKey(ctx, key)
		if err != nil || int(idleCount) <= maxIdlePerKey {
			return err
		}
		victimRows, err := poolMapper.ClaimExcessIdle(ctx, key, int(idleCount)-maxIdlePerKey)
		if err != nil {
			return err
		}
		victims = poolEntriesFromRows(victimRows)
		return nil
	})
	return victims, err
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

func (d *DB) MarkPoolSandboxDrainingForSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID string) (bool, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).MarkDrainingBySandbox(ctx, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID)
	return rows > 0, err
}

func (d *DB) TouchDrainingPoolSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).TouchDrainingByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) MarkPoolSandboxDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDestroyedByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) MarkPoolSandboxDestroyedForSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID string) (bool, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).MarkDestroyedBySandbox(ctx, organizationUUID, workspaceUUID, providerSandboxID, sandboxUUID)
	return rows > 0, err
}

func (d *DB) StartSandboxPreparation(ctx context.Context, sandbox EnvironmentSandbox) error {
	key := SandboxPoolKey{OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID, EnvironmentUUID: sandbox.EnvironmentUUID, Template: sandbox.Template}
	return startPreparing(ctx, d.mapperDB, key, sandbox.UUID)
}

func startPreparing(ctx context.Context, executor yourbatis.Executor, key SandboxPoolKey, sandboxUUID string) error {
	rows, err := NewEnvironmentSandboxMapper(executor).StartPreparing(ctx, key, sandboxUUID)
	if err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (d *DB) TryReservePoolCreate(ctx context.Context, key SandboxPoolKey, sandboxUUID string, activeCap, maxCreates int) (bool, []SandboxPoolEntry, error) {
	if key.NetworkPolicyHash == "" {
		return false, nil, ErrInvalidState
	}
	var paused []sandboxPoolRow
	var reserved bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxPoolMapper(executor)
		if err := mapper.LockCreates(ctx, key.EnvironmentUUID); err != nil {
			return err
		}
		usage, err := mapper.UsageForKey(ctx, key)
		if err != nil || usage.Idle > 0 || usage.Creating >= maxCreates {
			return err
		}
		if usage.Live+usage.Creating >= activeCap {
			if usage.Paused > 0 {
				paused, err = mapper.ListPausedLeases(ctx, key)
			}
			return err
		}
		reserved = true
		return startPreparing(ctx, executor, key, sandboxUUID)
	})
	if err != nil {
		return false, nil, err
	}
	return reserved, poolEntriesFromRows(paused), nil
}

func (d *DB) BeginSandboxDestruction(ctx context.Context, sandbox EnvironmentSandbox, reason string) (bool, error) {
	if sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" || (reason != "pause_failed" && sandbox.PoolEntryUUID == nil) {
		return false, ErrInvalidState
	}
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		delta, err = claimSandboxDestructionTx(ctx, executor, sandbox, reason)
		if err != nil || sandbox.PoolEntryUUID == nil {
			return err
		}
		rows, err := NewSandboxPoolMapper(executor).MarkDrainingBySandbox(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, *sandbox.ProviderSandboxID, sandbox.UUID)
		if err == nil && rows != 1 {
			return errSkipSandboxReclamation
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errSkipSandboxReclamation) {
		return false, nil
	}
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err == nil, err
}

func claimSandboxDestructionTx(ctx context.Context, executor yourbatis.Executor, sandbox EnvironmentSandbox, reason string) (SandboxPhaseDelta, error) {
	switch reason {
	case "pause_failed":
		mapper := NewEnvironmentSandboxMapper(executor)
		row, found, err := mapper.LockByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
		if err != nil {
			return SandboxPhaseDelta{}, err
		}
		if !found || row.State != "paused" || !row.PhaseStartedAt.Equal(sandbox.PhaseStartedAt) || !sameOptionalString(row.PoolEntryUUID, sandbox.PoolEntryUUID) {
			return SandboxPhaseDelta{}, errSkipSandboxReclamation
		}
		return settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, SandboxPhaseTransition{NextState: "stopping", StopReason: &reason}, false)
	case "pool_evicted":
		row, err := transitionIdleSandboxTx(ctx, executor, environmentSandboxIdleTransitionParams{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID, SandboxUUID: sandbox.UUID,
			AllowedStates: []string{"paused"}, RequirePoolEntry: true, RequireSessionIdle: true, ExpectedPoolUUID: sandbox.PoolEntryUUID,
			NextState: "stopping", NextPhase: SandboxPhaseStopping, StopReason: &reason,
		})
		return row.delta(), err
	case "pool_sanitize_failed":
		mapper := NewEnvironmentSandboxMapper(executor)
		row, found, err := mapper.LockByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
		if err != nil {
			return SandboxPhaseDelta{}, err
		}
		if !found || row.State != "stopping" || row.StopReason == nil || *row.StopReason != "pool_returning" {
			return SandboxPhaseDelta{}, errSkipSandboxReclamation
		}
		return settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, SandboxPhaseTransition{NextState: "stopping", StopReason: &reason}, false)
	default:
		return SandboxPhaseDelta{}, ErrInvalidState
	}
}

func (d *DB) CompleteSandboxDestruction(ctx context.Context, sandbox EnvironmentSandbox) error {
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		delta, err = completeSandboxDestructionTx(ctx, executor, SandboxReclaimTarget{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID,
			SandboxUUID: sandbox.UUID, ProviderSandboxID: *sandbox.ProviderSandboxID,
		})
		return err
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err
}

func (d *DB) CountPendingCreatingSandboxesForKey(ctx context.Context, key SandboxPoolKey) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountPendingCreatingForKey(ctx, key)
}

func (d *DB) CountActivePeerSessionsForEnv(ctx context.Context, organizationUUID, workspaceUUID, environmentUUID string) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountActivePeerSessionsForEnv(ctx, organizationUUID, workspaceUUID, environmentUUID)
}

func (d *DB) ListStalePoolReservations(ctx context.Context, cutoff time.Time, limit int) ([]StalePoolReservation, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).ListStaleReservations(ctx, cutoff, normalizePoolLimit(limit))
	if err != nil {
		return nil, err
	}
	out := make([]StalePoolReservation, len(rows))
	for i, row := range rows {
		out[i] = StalePoolReservation(row)
	}
	return out, nil
}

func (d *DB) RetireStalePoolReservation(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (bool, error) {
	rows, err := NewSandboxPoolMapper(d.mapperDB).RetireStaleReservation(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	return rows == 1, err
}
