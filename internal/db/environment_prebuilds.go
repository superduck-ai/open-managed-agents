package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/superduck-ai/yourbatis"
)

func (d *DB) EnvironmentTransaction(ctx context.Context, fn func(*yourbatis.Tx) error) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error { return fn(executor.(*yourbatis.Tx)) })
}
func (d *DB) CreateEnvironmentTx(ctx context.Context, tx *yourbatis.Tx, env Environment) (Environment, error) {
	row, err := NewEnvironmentMapper(tx).Insert(ctx, environmentWriteParamsFrom(env))
	if isUniqueViolation(err) {
		return Environment{}, ErrDuplicate
	}
	return row.environment(), err
}
func (d *DB) LockEnvironmentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, externalID string) (Environment, error) {
	m := NewEnvironmentMapper(tx)
	if _, err := m.LockUUIDByExternalID(ctx, workspaceUUID, externalID); err != nil {
		return Environment{}, mapNoRows(err)
	}
	row, err := m.FindByExternalID(ctx, workspaceUUID, externalID)
	return row.environment(), mapNoRows(err)
}
func (d *DB) UpdateEnvironmentTx(ctx context.Context, tx *yourbatis.Tx, env Environment) (Environment, bool, error) {
	mapper := NewEnvironmentMapper(tx)
	row, err := mapper.UpdateByExternalID(ctx, environmentWriteParamsFrom(env))
	if isUniqueViolation(err) {
		return Environment{}, false, ErrDuplicate
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return row.environment(), err == nil, err
	}
	row, err = mapper.FindByExternalID(ctx, env.WorkspaceUUID, env.ExternalID)
	return row.environment(), false, mapNoRows(err)
}

// Lock the owning environment before updating its build or the River checkpoint.
// Provider requests run outside this transaction.
func (d *DB) LockEnvironmentByUUIDTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, environmentUUID string) (Environment, bool, error) {
	row, found, err := NewEnvironmentMapper(tx).LockByUUID(ctx, workspaceUUID, environmentUUID)
	if err != nil {
		return Environment{}, false, err
	}
	if !found {
		return Environment{}, false, nil
	}
	return row.environment(), true, nil
}

func (d *DB) LockEnvironmentByUUIDIncludingDeletedTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, environmentUUID string) (Environment, bool, error) {
	row, found, err := NewEnvironmentMapper(tx).LockByUUIDIncludingDeleted(ctx, workspaceUUID, environmentUUID)
	if err != nil || !found {
		return Environment{}, false, err
	}
	return row.environment(), true, nil
}

func (d *DB) ResolveEnvironmentPrebuildTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, environmentUUID string, jobID int64, template string, packages json.RawMessage) error {
	rows, err := NewEnvironmentMapper(tx).ResolvePrebuild(ctx, workspaceUUID, environmentUUID, jobID, template, agentJSONArg(packages))
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrInvalidState
	}
	return nil
}
