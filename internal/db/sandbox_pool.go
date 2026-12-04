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
	OrganizationUUID  string
	WorkspaceUUID     string
	EnvironmentUUID   string
	Template          string
	NetworkPolicyHash string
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

func (k SandboxPoolKey) mapperParams() sandboxPoolKeyParams {
	return sandboxPoolKeyParams{
		OrganizationUUID:  k.OrganizationUUID,
		WorkspaceUUID:     k.WorkspaceUUID,
		EnvironmentUUID:   k.EnvironmentUUID,
		Template:          k.Template,
		NetworkPolicyHash: k.NetworkPolicyHash,
	}
}

func (r sandboxPoolRow) entry() SandboxPoolEntry {
	return SandboxPoolEntry{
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

func (d *DB) GetSandboxPoolKeyByUUID(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) (SandboxPoolKey, bool, error) {
	row, found, err := NewSandboxPoolMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID, poolEntryUUID)
	if err != nil || !found {
		return SandboxPoolKey{}, false, err
	}
	return SandboxPoolKey{
		OrganizationUUID:  row.OrganizationUUID,
		WorkspaceUUID:     row.WorkspaceUUID,
		EnvironmentUUID:   row.EnvironmentUUID,
		Template:          row.Template,
		NetworkPolicyHash: row.NetworkPolicyHash,
	}, true, nil
}

func (d *DB) RegisterLeasedPoolSandbox(ctx context.Context, key SandboxPoolKey, providerSandboxID, sandboxUUID string) (SandboxPoolEntry, error) {
	var entry SandboxPoolEntry
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		poolMapper := NewSandboxPoolMapper(executor)
		row, err := poolMapper.InsertLeased(ctx, sandboxPoolInsertParams{
			UUID:              uuid.NewV4().String(),
			OrganizationUUID:  key.OrganizationUUID,
			WorkspaceUUID:     key.WorkspaceUUID,
			EnvironmentUUID:   key.EnvironmentUUID,
			Template:          key.Template,
			NetworkPolicyHash: key.NetworkPolicyHash,
			ProviderSandboxID: providerSandboxID,
			LeasedSandboxUUID: sandboxUUID,
			Now:               time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		if _, err := NewEnvironmentSandboxMapper(executor).BindPoolEntry(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID, row.UUID, providerSandboxID); err != nil {
			return err
		}
		entry = row.entry()
		return nil
	})
	return entry, err
}

func (d *DB) AcquirePooledSandbox(ctx context.Context, key SandboxPoolKey, sandboxUUID string) (SandboxPoolEntry, bool, error) {
	var entry SandboxPoolEntry
	var acquired bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		poolMapper := NewSandboxPoolMapper(executor)
		row, err := poolMapper.AcquireIdle(ctx, key.mapperParams(), sandboxUUID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := NewEnvironmentSandboxMapper(executor).BindPoolEntryAndResetPreparing(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID, row.UUID, row.ProviderSandboxID)
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrInvalidState
		}
		entry = row.entry()
		acquired = true
		return nil
	})
	return entry, acquired, err
}

func (d *DB) ClaimPausedSandboxForPoolSteal(ctx context.Context, key SandboxPoolKey) (EnvironmentSandbox, SandboxPhaseDelta, bool, error) {
	var stolen EnvironmentSandbox
	var delta SandboxPhaseDelta
	var claimed bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxUUID, found, err := NewSandboxPoolMapper(executor).FindStealablePausedSandbox(ctx, key.mapperParams())
		if err != nil || !found {
			return err
		}
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockCodeSessionForSandbox(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID); err != nil {
			return err
		}
		row, locked, err := mapper.LockForPoolOp(ctx, key.OrganizationUUID, key.WorkspaceUUID, sandboxUUID)
		if err != nil || !locked {
			return err
		}
		if row.State != "paused" || row.ProviderSandboxID == nil || *row.ProviderSandboxID == "" || row.PoolEntryUUID == nil || *row.PoolEntryUUID == "" {
			return nil
		}
		now := row.DBNow
		if row.PhaseState == SandboxPhasePortServing && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(now) {
			return nil
		}
		if row.HasActiveToolCalls {
			return nil
		}
		reason := "pool_returning"
		_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, row, now, SandboxPhaseTransition{
			OrganizationUUID: key.OrganizationUUID,
			WorkspaceUUID:    key.WorkspaceUUID,
			SandboxUUID:      sandboxUUID,
			NextState:        "stopping",
			NextPhase:        SandboxPhaseStopping,
			StopReason:       &reason,
		})
		if err != nil {
			return err
		}
		stolen = row.sandbox()
		stolen.State = "stopping"
		stolen.StopReason = &reason
		claimed = true
		return nil
	})
	if err == nil && claimed {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return stolen, delta, claimed, err
}

func (d *DB) TransferPooledSandboxLease(ctx context.Context, organizationUUID, workspaceUUID, oldSandboxUUID, newSandboxUUID string) (SandboxPoolEntry, SandboxPhaseDelta, bool, error) {
	var entry SandboxPoolEntry
	var delta SandboxPhaseDelta
	var transferred bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockCodeSessionForSandbox(ctx, organizationUUID, workspaceUUID, oldSandboxUUID); err != nil {
			return err
		}
		row, found, err := mapper.LockForPoolOp(ctx, organizationUUID, workspaceUUID, oldSandboxUUID)
		if err != nil || !found {
			return err
		}
		returning := row.State == "stopping" && row.StopReason != nil && *row.StopReason == "pool_returning"
		if !returning || row.PoolEntryUUID == nil || *row.PoolEntryUUID == "" {
			return nil
		}
		if row.HasActiveToolCalls {
			return nil
		}
		reason := "pool_returned"
		_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, SandboxPhaseTransition{
			OrganizationUUID: organizationUUID,
			WorkspaceUUID:    workspaceUUID,
			SandboxUUID:      oldSandboxUUID,
			NextState:        "stopped",
			NextPhase:        SandboxPhaseTerminal,
			StopReason:       &reason,
		})
		if err != nil {
			return err
		}
		poolRow, err := NewSandboxPoolMapper(executor).TransferLeaseBySandbox(ctx, organizationUUID, workspaceUUID, oldSandboxUUID, newSandboxUUID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidState
		}
		if err != nil {
			return err
		}
		rows, err := mapper.BindPoolEntryAndResetPreparing(ctx, organizationUUID, workspaceUUID, newSandboxUUID, poolRow.UUID, poolRow.ProviderSandboxID)
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrInvalidState
		}
		entry = poolRow.entry()
		transferred = true
		return nil
	})
	if err == nil && transferred {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return entry, delta, transferred, err
}

func (d *DB) BeginSandboxPoolReturn(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	var delta SandboxPhaseDelta
	var began bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockCodeSessionForSandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID); err != nil {
			return err
		}
		row, found, err := mapper.LockForPoolOp(ctx, organizationUUID, workspaceUUID, sandboxUUID)
		if err != nil || !found {
			return err
		}
		if row.State != "running" && row.State != "paused" {
			return nil
		}
		if row.PoolEntryUUID == nil || *row.PoolEntryUUID == "" {
			return nil
		}
		now := row.DBNow
		if row.PhaseState == SandboxPhasePortServing && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(now) {
			return nil
		}
		if row.HasActiveToolCalls {
			return nil
		}
		reason := "pool_returning"
		_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, row, now, SandboxPhaseTransition{
			OrganizationUUID: organizationUUID,
			WorkspaceUUID:    workspaceUUID,
			SandboxUUID:      sandboxUUID,
			NextState:        "stopping",
			NextPhase:        SandboxPhaseStopping,
			StopReason:       &reason,
		})
		if err != nil {
			return err
		}
		began = true
		return nil
	})
	if err == nil && began {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return delta, began, err
}

func retractSandboxForPoolReturnTx(ctx context.Context, executor yourbatis.Executor, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	mapper := NewEnvironmentSandboxMapper(executor)
	if _, _, err := mapper.LockCodeSessionForSandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID); err != nil {
		return SandboxPhaseDelta{}, false, err
	}
	row, found, err := mapper.LockForPoolOp(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	if err != nil || !found {
		return SandboxPhaseDelta{}, false, err
	}
	returning := row.State == "stopping" && row.StopReason != nil && *row.StopReason == "pool_returning"
	if !returning && row.State != "running" && row.State != "paused" {
		return SandboxPhaseDelta{}, false, nil
	}
	if row.PoolEntryUUID == nil || *row.PoolEntryUUID == "" || row.HasActiveToolCalls {
		return SandboxPhaseDelta{}, false, nil
	}
	reason := "pool_returned"
	_, delta, err := settleSandboxPhaseRowTx(ctx, mapper, row, row.DBNow, SandboxPhaseTransition{
		OrganizationUUID: organizationUUID,
		WorkspaceUUID:    workspaceUUID,
		SandboxUUID:      sandboxUUID,
		NextState:        "stopped",
		NextPhase:        SandboxPhaseTerminal,
		StopReason:       &reason,
	})
	if err != nil {
		return SandboxPhaseDelta{}, false, err
	}
	return delta, true, nil
}

func releasePoolSandboxTx(ctx context.Context, executor yourbatis.Executor, organizationUUID, workspaceUUID, sandboxUUID string, maxIdlePerKey int) (SandboxPoolEntry, []SandboxPoolEntry, bool, error) {
	poolMapper := NewSandboxPoolMapper(executor)
	row, err := poolMapper.ReleaseBySandbox(ctx, organizationUUID, workspaceUUID, sandboxUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return SandboxPoolEntry{}, nil, false, nil
	}
	if err != nil {
		return SandboxPoolEntry{}, nil, false, err
	}
	released := row.entry()
	if maxIdlePerKey < 0 {
		return released, nil, true, nil
	}
	key := sandboxPoolKeyParams{
		OrganizationUUID:  row.OrganizationUUID,
		WorkspaceUUID:     row.WorkspaceUUID,
		EnvironmentUUID:   row.EnvironmentUUID,
		Template:          row.Template,
		NetworkPolicyHash: row.NetworkPolicyHash,
	}
	idleCount, err := poolMapper.CountIdleForKey(ctx, key)
	if err != nil {
		return SandboxPoolEntry{}, nil, false, err
	}
	excess := int(idleCount) - maxIdlePerKey
	if excess <= 0 {
		return released, nil, true, nil
	}
	rows, err := poolMapper.ClaimExcessIdle(ctx, key, excess)
	if err != nil {
		return SandboxPoolEntry{}, nil, false, err
	}
	return released, poolEntriesFromRows(rows), true, nil
}

func (d *DB) RetractSandboxForPoolReturn(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (SandboxPhaseDelta, bool, error) {
	var delta SandboxPhaseDelta
	var retracted bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		delta, retracted, txErr = retractSandboxForPoolReturnTx(ctx, executor, organizationUUID, workspaceUUID, sandboxUUID)
		return txErr
	})
	if err == nil && retracted {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return delta, retracted, err
}

func (d *DB) CompletePoolSandboxReturn(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, maxIdlePerKey int) (SandboxPoolEntry, []SandboxPoolEntry, bool, error) {
	var released SandboxPoolEntry
	var victims []SandboxPoolEntry
	var ok bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		released, victims, ok, txErr = releasePoolSandboxTx(ctx, executor, organizationUUID, workspaceUUID, sandboxUUID, maxIdlePerKey)
		return txErr
	})
	return released, victims, ok, err
}

func (d *DB) RetractAndReleaseSandboxToPool(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string, maxIdlePerKey int) (SandboxPoolEntry, []SandboxPoolEntry, bool, error) {
	var delta SandboxPhaseDelta
	var released SandboxPoolEntry
	var victims []SandboxPoolEntry
	var ok bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var retracted bool
		var txErr error
		delta, retracted, txErr = retractSandboxForPoolReturnTx(ctx, executor, organizationUUID, workspaceUUID, sandboxUUID)
		if txErr != nil || !retracted {
			return txErr
		}
		released, victims, ok, txErr = releasePoolSandboxTx(ctx, executor, organizationUUID, workspaceUUID, sandboxUUID, maxIdlePerKey)
		if txErr != nil {
			return txErr
		}
		if !ok {
			return ErrInvalidState
		}
		return nil
	})
	if err == nil && ok {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	if errors.Is(err, ErrInvalidState) {
		return SandboxPoolEntry{}, nil, false, nil
	}
	return released, victims, ok, err
}

func (d *DB) ClaimExpiredPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]SandboxPoolEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := NewSandboxPoolMapper(d.mapperDB).ClaimExpiredIdle(ctx, cutoff, limit)
	if err != nil {
		return nil, err
	}
	return poolEntriesFromRows(rows), nil
}

func (d *DB) ClaimOrphanedLeasedPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]SandboxPoolEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := NewSandboxPoolMapper(d.mapperDB).ClaimOrphanedLeased(ctx, cutoff, limit)
	if err != nil {
		return nil, err
	}
	return poolEntriesFromRows(rows), nil
}

func (d *DB) ListDrainingPooledSandboxes(ctx context.Context, limit int) ([]SandboxPoolEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := NewSandboxPoolMapper(d.mapperDB).ListDraining(ctx, limit)
	if err != nil {
		return nil, err
	}
	return poolEntriesFromRows(rows), nil
}

func poolEntriesFromRows(rows []sandboxPoolRow) []SandboxPoolEntry {
	entries := make([]SandboxPoolEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, row.entry())
	}
	return entries
}

func (d *DB) MarkPoolSandboxDraining(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDrainingByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) MarkPoolSandboxDestroyed(ctx context.Context, organizationUUID, workspaceUUID, poolEntryUUID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDestroyedByUUID(ctx, organizationUUID, workspaceUUID, poolEntryUUID)
	return err
}

func (d *DB) MarkPoolSandboxDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error {
	_, err := NewSandboxPoolMapper(d.mapperDB).MarkDestroyedByProviderID(ctx, organizationUUID, workspaceUUID, providerSandboxID)
	return err
}

func (d *DB) CountLivePooledSandboxesForKey(ctx context.Context, key SandboxPoolKey) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountLiveForKey(ctx, key.mapperParams())
}

func (d *DB) CountPendingCreatingSandboxesForKey(ctx context.Context, key SandboxPoolKey) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountPendingCreatingForKey(ctx, key.mapperParams())
}

func (d *DB) CountLivePooledSandboxesForTenant(ctx context.Context, organizationUUID, workspaceUUID string) (int64, error) {
	return NewSandboxPoolMapper(d.mapperDB).CountLiveForTenant(ctx, organizationUUID, workspaceUUID)
}
