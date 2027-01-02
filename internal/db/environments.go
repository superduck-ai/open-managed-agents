package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type Environment struct {
	UUID                string
	ExternalID          string
	OrganizationUUID    string
	WorkspaceUUID       string
	CreatedByAPIKeyUUID string
	Name                string
	Description         string
	Config              json.RawMessage
	Metadata            json.RawMessage
	Scope               *string
	Provider            string
	ResolvedTemplate    string
	ResolvedBuildJobID  *int64
	ResolvedPackages    json.RawMessage
	BuildJobID          *int64
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ArchivedAt          *time.Time
	DeletedAt           *time.Time
}

type EnvironmentPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListEnvironmentsPageParams struct {
	WorkspaceUUID   string
	Limit           int
	Cursor          *EnvironmentPageCursor
	IncludeArchived bool
	ArchivedOnly    bool
	Search          string
}

type EnvironmentKey struct {
	UUID                  string
	ExternalID            string
	OrganizationUUID      string
	WorkspaceUUID         string
	WorkspaceExternalID   string
	EnvironmentUUID       string
	EnvironmentExternalID string
}

type EnvironmentWork struct {
	QueuedAt              *time.Time
	TraceParent           string
	UUID                  string
	ExternalID            string
	OrganizationUUID      string
	WorkspaceUUID         string
	EnvironmentUUID       string
	EnvironmentExternalID string
	SessionUUID           string
	SessionExternalID     string
	Metadata              json.RawMessage
	Secret                *string
	State                 string
	ClaimedByWorkerID     *string
	ClaimExpiresAt        *time.Time
	AcknowledgedAt        *time.Time
	StartedAt             *time.Time
	LatestHeartbeatAt     *time.Time
	HeartbeatTTLSeconds   *int
	StopRequestedAt       *time.Time
	StoppedAt             *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
	DeletedAt             *time.Time
}

type EnvironmentWorkPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListEnvironmentWorkPageParams struct {
	WorkspaceUUID         string
	EnvironmentExternalID string
	Limit                 int
	Cursor                *EnvironmentWorkPageCursor
}

type WorkHeartbeatResult struct {
	Work          EnvironmentWork
	TTLSeconds    int
	LeaseExtended bool
	LastHeartbeat string
}

type EnvironmentWorkStats struct {
	Depth          int
	Pending        int
	OldestQueuedAt *time.Time
	WorkersPolling *int
}

type EnvironmentSandbox struct {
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
	Metadata              json.RawMessage
	LastError             *string
	CreatedAt             time.Time
	UpdatedAt             time.Time
	StoppedAt             *time.Time
}

func (d *DB) CreateEnvironment(ctx context.Context, env Environment) (Environment, error) {
	mapper := NewEnvironmentMapper(d.mapperDB)
	row, err := mapper.Insert(ctx, environmentWriteParamsFrom(env))
	if isUniqueViolation(err) {
		return Environment{}, ErrDuplicate
	}
	if err != nil {
		return Environment{}, err
	}
	return row.environment(), nil
}

func (d *DB) GetEnvironment(ctx context.Context, workspaceUUID string, externalID string) (Environment, error) {
	mapper := NewEnvironmentMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Environment{}, mapNoRows(err)
	}
	return row.environment(), nil
}

func (d *DB) ArchiveEnvironment(ctx context.Context, workspaceUUID string, externalID string) (Environment, bool, error) {
	var current Environment
	var changed bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentMapper(executor)
		row, err := mapper.ArchiveByExternalID(ctx, workspaceUUID, externalID)
		if errors.Is(err, sql.ErrNoRows) {
			row, err = mapper.FindByExternalID(ctx, workspaceUUID, externalID)
			current = row.environment()
			return mapNoRows(err)
		}
		if err != nil {
			return err
		}
		current, changed = row.environment(), true
		return markEnvironmentPrebuildTemplates(ctx, executor, workspaceUUID, row.UUID, "", nil, "environment_archived", time.Now().UTC())
	})
	return current, changed && err == nil, err
}

func (d *DB) DeleteEnvironment(ctx context.Context, workspaceUUID string, externalID string) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		environmentMapper := NewEnvironmentMapper(executor)
		workMapper := NewEnvironmentWorkMapper(executor)
		environmentUUID, err := environmentMapper.LockUUIDByExternalID(ctx, workspaceUUID, externalID)
		if err != nil {
			return mapNoRows(err)
		}
		activeWork, err := workMapper.CountActive(ctx, workspaceUUID, environmentUUID)
		if err != nil {
			return err
		}
		if activeWork > 0 {
			return ErrInvalidState
		}
		rowsAffected, err := environmentMapper.SoftDeleteByUUID(ctx, workspaceUUID, environmentUUID)
		if err != nil {
			return err
		}
		if rowsAffected == 0 {
			return ErrNotFound
		}
		return markEnvironmentPrebuildTemplates(ctx, executor, workspaceUUID, environmentUUID, "", nil, "environment_deleted", time.Now().UTC())
	})
}

func (d *DB) ListEnvironmentsPage(ctx context.Context, params ListEnvironmentsPageParams) ([]Environment, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewEnvironmentMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, environmentPageParams(params))
	if err != nil {
		return nil, false, err
	}
	environments := environmentsFromRows(rows)
	hasMore := len(environments) > params.Limit
	if hasMore {
		environments = environments[:params.Limit]
	}
	return environments, hasMore, nil
}

func (d *DB) CreateEnvironmentKey(ctx context.Context, key EnvironmentKey, keyHash string) error {
	mapper := NewEnvironmentKeyMapper(d.mapperDB)
	return mapper.Upsert(ctx, environmentKeyUpsertParams{
		ExternalID: key.ExternalID, OrganizationUUID: key.OrganizationUUID,
		WorkspaceUUID: key.WorkspaceUUID, EnvironmentUUID: key.EnvironmentUUID,
		EnvironmentExternalID: key.EnvironmentExternalID, KeyHash: keyHash,
	})
}

func (d *DB) GetEnvironmentKey(ctx context.Context, keyHash string) (EnvironmentKey, error) {
	mapper := NewEnvironmentKeyMapper(d.mapperDB)
	row, err := mapper.FindAndTouchByHash(ctx, keyHash)
	if err != nil {
		return EnvironmentKey{}, mapNoRows(err)
	}
	return row.key(), nil
}

func (d *DB) CreateEnvironmentWork(ctx context.Context, work EnvironmentWork) (EnvironmentWork, error) {
	work.State = coalesceWorkState(work.State)
	row, err := NewEnvironmentWorkMapper(d.mapperDB).Insert(ctx, environmentWorkWriteParamsFrom(work))
	return row.work(), err
}

func (d *DB) GetEnvironmentWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string) (EnvironmentWork, error) {
	mapper := NewEnvironmentWorkMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, environmentExternalID, workExternalID)
	if err != nil {
		return EnvironmentWork{}, mapNoRows(err)
	}
	return row.work(), nil
}

func (d *DB) GetLatestEnvironmentWorkForSession(ctx context.Context, workspaceUUID string, environmentExternalID, sessionUUID string) (EnvironmentWork, error) {
	mapper := NewEnvironmentWorkMapper(d.mapperDB)
	row, err := mapper.FindLatestBySession(ctx, workspaceUUID, environmentExternalID, sessionUUID)
	if err != nil {
		return EnvironmentWork{}, mapNoRows(err)
	}
	return row.work(), nil
}

func (d *DB) ListEnvironmentWorkPage(ctx context.Context, params ListEnvironmentWorkPageParams) ([]EnvironmentWork, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewEnvironmentWorkMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, environmentWorkPageParams(params))
	if err != nil {
		return nil, false, err
	}
	work := environmentWorkFromRows(rows)
	hasMore := len(work) > params.Limit
	if hasMore {
		work = work[:params.Limit]
	}
	return work, hasMore, nil
}

func (d *DB) PollEnvironmentWork(ctx context.Context, workspaceUUID string, environmentExternalID, workerID string, claimFor time.Duration) (*EnvironmentWork, error) {
	if claimFor <= 0 {
		claimFor = 5 * time.Second
	}
	var claimed *EnvironmentWork
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		if workerID != "" {
			pollMapper := NewEnvironmentWorkerPollMapper(executor)
			if err := pollMapper.Upsert(ctx, workspaceUUID, environmentExternalID, workerID); err != nil {
				return err
			}
		}
		workMapper := NewEnvironmentWorkMapper(executor)
		row, err := workMapper.ClaimForEnvironment(
			ctx,
			workspaceUUID,
			environmentExternalID,
			nullableWorkerID(workerID),
			time.Now().UTC().Add(claimFor),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		work := row.work()
		claimed = &work
		return nil
	})
	return claimed, err
}

func (d *DB) PollNextEnvironmentWork(ctx context.Context, workerID string, claimFor time.Duration) (*EnvironmentWork, error) {
	if claimFor <= 0 {
		claimFor = 5 * time.Second
	}
	row, err := NewEnvironmentWorkMapper(d.mapperDB).ClaimNext(
		ctx,
		nullableWorkerID(workerID),
		time.Now().UTC().Add(claimFor),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	work := row.work()
	return &work, nil
}

func (d *DB) GetEnvironmentByUUID(ctx context.Context, workspaceUUID, environmentUUID string) (Environment, error) {
	mapper := NewEnvironmentMapper(d.mapperDB)
	row, err := mapper.FindByUUID(ctx, workspaceUUID, environmentUUID)
	if err != nil {
		return Environment{}, mapNoRows(err)
	}
	return row.environment(), nil
}

func (d *DB) AckEnvironmentWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string) (EnvironmentWork, error) {
	row, err := NewEnvironmentWorkMapper(d.mapperDB).AckByExternalID(
		ctx,
		workspaceUUID,
		environmentExternalID,
		workExternalID,
	)
	return row.work(), mapNoRows(err)
}

func (d *DB) UpdateEnvironmentWorkMetadata(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string, metadata json.RawMessage) (EnvironmentWork, error) {
	row, err := NewEnvironmentWorkMapper(d.mapperDB).UpdateMetadata(ctx, environmentWorkMetadataParams{
		WorkspaceUUID: workspaceUUID, EnvironmentExternalID: environmentExternalID,
		WorkExternalID: workExternalID, Metadata: agentJSONArg(metadata),
	})
	return row.work(), mapNoRows(err)
}

func (d *DB) HeartbeatEnvironmentWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID, expectedLastHeartbeat string, ttlSeconds int, format func(time.Time) string) (WorkHeartbeatResult, error) {
	ttlSeconds = normalizedHeartbeatTTL(ttlSeconds)
	var result WorkHeartbeatResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentWorkMapper(executor)
		currentRow, err := mapper.LockByExternalID(ctx, workspaceUUID, environmentExternalID, workExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		current := currentRow.work()
		nextState := current.State
		if nextState == "stopping" || nextState == "stopped" {
			currentTTL := 0
			if current.HeartbeatTTLSeconds != nil {
				currentTTL = *current.HeartbeatTTLSeconds
			}
			result = workHeartbeatResult(current, currentTTL, false, format)
			return nil
		}
		if !matchesExpectedHeartbeat(current.LatestHeartbeatAt, expectedLastHeartbeat, format) {
			return ErrPreconditionFailed
		}
		if nextState == "queued" || nextState == "starting" {
			nextState = "active"
		}
		updatedRow, err := mapper.Heartbeat(ctx, environmentWorkHeartbeatParams{
			WorkspaceUUID: workspaceUUID, EnvironmentExternalID: environmentExternalID,
			WorkUUID: current.UUID, State: nextState, TTLSeconds: ttlSeconds,
		})
		if err != nil {
			return mapNoRows(err)
		}
		result = workHeartbeatResult(updatedRow.work(), ttlSeconds, true, format)
		return nil
	})
	return result, err
}

func (d *DB) StopEnvironmentWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string, force bool) (EnvironmentWork, error) {
	nextState := "stopped"
	if !force {
		nextState = "stopping"
	}
	row, err := NewEnvironmentWorkMapper(d.mapperDB).Stop(ctx, environmentWorkStopParams{
		WorkspaceUUID: workspaceUUID, EnvironmentExternalID: environmentExternalID,
		WorkExternalID: workExternalID, State: nextState,
	})
	return row.work(), mapNoRows(err)
}

func (d *DB) RequeueEnvironmentWorkIfRecoverable(ctx context.Context, work EnvironmentWork, retryAt time.Time, allowInitial bool) (bool, error) {
	mapper := NewEnvironmentWorkMapper(d.mapperDB)
	rowsAffected, err := mapper.RequeueIfRecoverable(ctx, environmentWorkRecoveryRetryParams{
		OrganizationUUID: work.OrganizationUUID,
		WorkspaceUUID:    work.WorkspaceUUID,
		EnvironmentUUID:  work.EnvironmentUUID,
		WorkUUID:         work.UUID,
		AllowInitial:     allowInitial,
		RetryAt:          retryAt,
	})
	return rowsAffected == 1, err
}

type EnvironmentSandboxFailResult struct {
	Failed         bool
	Requeued       bool
	SharedProvider bool
	Replaced       bool
}

func pendingReplacementState(
	ctx context.Context,
	mapper EnvironmentSandboxMapper,
	organizationUUID, workspaceUUID, workUUID, sandboxUUID, providerSandboxID string,
) (bool, bool, error) {
	if organizationUUID == "" || workUUID == "" {
		return false, false, nil
	}
	pending, found, err := mapper.FindPendingForWork(ctx, organizationUUID, workspaceUUID, workUUID)
	if err != nil {
		return false, false, err
	}
	replaced := found && pending.UUID != sandboxUUID
	sharedProvider := replaced && providerSandboxID != "" && pending.ProviderSandboxID != nil && *pending.ProviderSandboxID == providerSandboxID
	return replaced, sharedProvider, nil
}

func (d *DB) FailEnvironmentSandboxAndRequeueRecovery(
	ctx context.Context,
	sandbox EnvironmentSandbox,
	work EnvironmentWork,
	providerSandboxID string,
	cause error,
	retryAt time.Time,
) (EnvironmentSandboxFailResult, error) {
	var result EnvironmentSandboxFailResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxMapper := NewEnvironmentSandboxMapper(executor)
		workMapper := NewEnvironmentWorkMapper(executor)
		if _, _, err := sandboxMapper.LockOwnerSession(ctx, sandbox.WorkspaceUUID, sandbox.ExternalID); err != nil {
			return err
		}
		replaced, sharedProvider, err := pendingReplacementState(ctx, sandboxMapper, work.OrganizationUUID, sandbox.WorkspaceUUID, work.UUID, sandbox.UUID, providerSandboxID)
		if err != nil {
			return err
		}
		result.Replaced = replaced
		result.SharedProvider = sharedProvider
		failedRows, err := sandboxMapper.FailOwned(ctx, environmentSandboxFailParams{
			WorkspaceUUID:     sandbox.WorkspaceUUID,
			SandboxUUID:       sandbox.UUID,
			ExternalID:        sandbox.ExternalID,
			ProviderSandboxID: optionalEnvironmentString(providerSandboxID),
			LastError:         cause.Error(),
			StoppedAt:         time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		if failedRows != 1 {
			return nil
		}
		result.Failed = true
		if replaced {
			return nil
		}
		rowsAffected, err := workMapper.RequeueIfRecoverable(ctx, environmentWorkRecoveryRetryParams{
			OrganizationUUID: work.OrganizationUUID,
			WorkspaceUUID:    work.WorkspaceUUID,
			EnvironmentUUID:  work.EnvironmentUUID,
			WorkUUID:         work.UUID,
			RetryAt:          retryAt,
		})
		if err != nil {
			return err
		}
		result.Requeued = rowsAffected == 1
		return nil
	})
	if err != nil {
		return EnvironmentSandboxFailResult{}, err
	}
	return result, nil
}

func (d *DB) EnvironmentWorkStats(ctx context.Context, workspaceUUID string, environmentExternalID string) (EnvironmentWorkStats, error) {
	mapper := NewEnvironmentWorkMapper(d.mapperDB)
	row, err := mapper.Stats(ctx, workspaceUUID, environmentExternalID)
	if err != nil {
		return EnvironmentWorkStats{}, err
	}
	stats := EnvironmentWorkStats{Depth: row.Depth, Pending: row.Pending, OldestQueuedAt: row.OldestQueuedAt}
	if row.WorkersPolling > 0 {
		stats.WorkersPolling = &row.WorkersPolling
	}
	return stats, nil
}

func (d *DB) CreateEnvironmentSandbox(ctx context.Context, sandbox EnvironmentSandbox) (EnvironmentSandbox, error) {
	var result EnvironmentSandbox
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if sandbox.WorkUUID != nil && sandbox.WorkExternalID != nil {
			work, err := NewEnvironmentWorkMapper(executor).LockByExternalID(ctx, sandbox.WorkspaceUUID, sandbox.EnvironmentExternalID, *sandbox.WorkExternalID)
			if err != nil {
				return mapNoRows(err)
			}
			if work.OrganizationUUID != sandbox.OrganizationUUID || work.UUID != *sandbox.WorkUUID {
				return ErrNotFound
			}
			if work.State == "stopped" || work.State == "stopping" {
				return ErrInvalidState
			}
			current, found, err := mapper.FindPendingForWork(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, work.UUID)
			if err != nil {
				return err
			}
			if found {
				result = current.sandbox()
				return nil
			}
		}
		row, err := mapper.Insert(ctx, environmentSandboxWriteParamsFrom(sandbox))
		result = row.sandbox()
		return err
	})
	return result, err
}

func (d *DB) GetPendingEnvironmentSandboxForWork(ctx context.Context, work EnvironmentWork) (EnvironmentSandbox, bool, error) {
	row, found, err := NewEnvironmentSandboxMapper(d.mapperDB).FindPendingForWork(ctx, work.OrganizationUUID, work.WorkspaceUUID, work.UUID)
	return row.sandbox(), found, err
}

func (d *DB) UpdateEnvironmentSandboxState(ctx context.Context, workspaceUUID string, externalID, state string, providerSandboxID *string, lastError *string, stoppedAt *time.Time) error {
	_, err := d.updateEnvironmentSandboxState(ctx, workspaceUUID, externalID, state, providerSandboxID, lastError, stoppedAt)
	return err
}

func (d *DB) BindEnvironmentSandboxProvider(ctx context.Context, workspaceUUID, externalID, providerSandboxID string) (bool, error) {
	return d.updateEnvironmentSandboxState(ctx, workspaceUUID, externalID, "creating", &providerSandboxID, nil, nil)
}

func (d *DB) updateEnvironmentSandboxState(ctx context.Context, workspaceUUID string, externalID, state string, providerSandboxID *string, lastError *string, stoppedAt *time.Time) (bool, error) {
	attemptedCommit := false
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		if err := mapper.UpdateState(ctx, environmentSandboxStateParams{
			WorkspaceUUID: workspaceUUID, ExternalID: externalID, State: state,
			ProviderSandboxID: providerSandboxID, LastError: lastError, StoppedAt: stoppedAt,
		}); err != nil {
			return err
		}
		attemptedCommit = true
		return nil
	})
	return attemptedCommit, err
}

func (d *DB) MarkBrainSandboxRunning(ctx context.Context, workspaceUUID, sandboxUUID, externalID, providerSandboxID string) error {
	now := time.Now().UTC()
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		rowsAffected, err := mapper.MarkBrainRunning(ctx, environmentSandboxMarkRunningParams{
			WorkspaceUUID:     workspaceUUID,
			SandboxUUID:       sandboxUUID,
			ExternalID:        externalID,
			ProviderSandboxID: providerSandboxID,
			ToolCallReadyAt:   now,
		})
		if err != nil {
			return err
		}
		if rowsAffected != 1 {
			return ErrInvalidState
		}
		return nil
	})
}

func (d *DB) RetireCreatingEnvironmentSandbox(
	ctx context.Context,
	organizationUUID, workspaceUUID, workUUID, sandboxUUID, externalID, providerSandboxID, lastError string,
) (bool, bool, error) {
	var retired, sharedProvider bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		rowsAffected, err := mapper.RetireCreating(ctx, environmentSandboxRetireCreatingParams{
			WorkspaceUUID:     workspaceUUID,
			SandboxUUID:       sandboxUUID,
			ExternalID:        externalID,
			ProviderSandboxID: providerSandboxID,
			LastError:         lastError,
		})
		if err != nil {
			return err
		}
		retired = rowsAffected == 1
		if providerSandboxID == "" {
			return nil
		}
		_, sharedProvider, err = pendingReplacementState(ctx, mapper, organizationUUID, workspaceUUID, workUUID, sandboxUUID, providerSandboxID)
		return err
	})
	if err != nil {
		return false, false, err
	}
	return retired, sharedProvider, nil
}

func (d *DB) GetEnvironmentSandboxStopStatus(ctx context.Context, workspaceUUID, externalID string) (string, bool, error) {
	row, found, err := NewEnvironmentSandboxMapper(d.mapperDB).FindStopStatus(ctx, workspaceUUID, externalID)
	return row.State, found, err
}

type EnvironmentSandboxForceStopClaim string

const (
	EnvironmentSandboxForceStopClaimed        EnvironmentSandboxForceStopClaim = "claimed"
	EnvironmentSandboxForceStopAlreadyStopped EnvironmentSandboxForceStopClaim = "already_stopped"
	EnvironmentSandboxForceStopUnconfirmed    EnvironmentSandboxForceStopClaim = "unconfirmed"
)

func (d *DB) ClaimEnvironmentSandboxStopping(ctx context.Context, workspaceUUID, externalID, providerSandboxID string) (EnvironmentSandboxForceStopClaim, error) {
	var claim EnvironmentSandboxForceStopClaim
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		rowsAffected, err := mapper.ClaimStopping(ctx, environmentSandboxForceStopParams{
			WorkspaceUUID:     workspaceUUID,
			ExternalID:        externalID,
			ProviderSandboxID: providerSandboxID,
		})
		if err != nil {
			return err
		}
		if rowsAffected > 0 {
			claim = EnvironmentSandboxForceStopClaimed
			return nil
		}
		status, found, err := mapper.FindStopStatus(ctx, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		if found && status.State == "stopped" && status.ProviderSandboxID != nil && *status.ProviderSandboxID == providerSandboxID {
			claim = EnvironmentSandboxForceStopAlreadyStopped
			return nil
		}
		claim = EnvironmentSandboxForceStopUnconfirmed
		return nil
	})
	return claim, err
}

func (d *DB) RecordEnvironmentSandboxStoppingError(ctx context.Context, workspaceUUID, externalID, providerSandboxID, lastError string) (bool, error) {
	var updated bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		rowsAffected, err := mapper.RecordStoppingError(ctx, environmentSandboxForceStopParams{
			WorkspaceUUID:     workspaceUUID,
			ExternalID:        externalID,
			ProviderSandboxID: providerSandboxID,
			LastError:         &lastError,
		})
		if err != nil {
			return err
		}
		updated = rowsAffected > 0
		return nil
	})
	return updated, err
}

func (d *DB) GetActiveEnvironmentSandboxForWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string) (EnvironmentSandbox, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	row, err := mapper.FindActiveForWork(ctx, workspaceUUID, environmentExternalID, workExternalID)
	if err != nil {
		return EnvironmentSandbox{}, mapNoRows(err)
	}
	return row.sandbox(), nil
}

func (d *DB) ListEnvironmentSandboxesForForceStop(ctx context.Context, workspaceUUID string, workUUID string) ([]EnvironmentSandbox, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	rows, err := mapper.ListForForceStop(ctx, workspaceUUID, workUUID)
	if err != nil {
		return nil, err
	}
	sandboxes := make([]EnvironmentSandbox, 0, len(rows))
	for _, row := range rows {
		sandboxes = append(sandboxes, row.sandbox())
	}
	return sandboxes, nil
}

// GetRenewableEnvironmentSandboxForCodeSession resolves the provider sandbox
// owned by a running managed-agent Code Session. Idle and requires-action
// workers intentionally return ErrNotFound so their heartbeats cannot keep the
// sandbox alive indefinitely.
func (d *DB) GetRenewableEnvironmentSandboxForCodeSession(ctx context.Context, codeSessionExternalID string) (EnvironmentSandbox, error) {
	return d.getActiveEnvironmentSandboxForCodeSession(ctx, codeSessionExternalID, []string{"running"})
}

// GetResumableEnvironmentSandboxForCodeSession resolves the provider sandbox
// owned by an active managed-agent Code Session. All valid worker states are
// eligible because a queued user event must wake idle and requires-action
// workers, while a running worker may also need recovery after a missed lease.
func (d *DB) GetResumableEnvironmentSandboxForCodeSession(ctx context.Context, codeSessionExternalID string) (EnvironmentSandbox, error) {
	return d.getActiveEnvironmentSandboxForCodeSession(ctx, codeSessionExternalID, []string{"idle", "running", "requires_action"})
}

func (d *DB) getActiveEnvironmentSandboxForCodeSession(ctx context.Context, codeSessionExternalID string, workerStatuses []string) (EnvironmentSandbox, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	row, err := mapper.FindActiveByCodeSessionExternalIDAndWorkerStatuses(ctx, codeSessionExternalID, workerStatuses)
	if err != nil {
		return EnvironmentSandbox{}, mapNoRows(err)
	}
	return row.sandbox(), nil
}

// ScheduleEnvironmentSandboxRecoveryForCodeSession atomically retires the
// missing provider sandbox and requeues its active managed-agent work. The
// provider ID comparison makes repeated or concurrent recovery requests safe.
func (d *DB) ScheduleEnvironmentSandboxRecoveryForCodeSession(
	ctx context.Context,
	codeSessionExternalID string,
	providerSandboxID string,
	cause error,
	traceParent string,
) (bool, error) {
	lastError := "provider sandbox not found"
	if cause != nil {
		lastError = cause.Error()
	}
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	rowsAffected, err := mapper.ScheduleRecoveryForCodeSession(ctx, environmentSandboxRecoveryParams{
		CodeSessionExternalID: codeSessionExternalID,
		ProviderSandboxID:     providerSandboxID,
		LastError:             lastError,
		TraceParent:           nullableString(traceParent),
	})
	if err != nil {
		return false, err
	}
	return rowsAffected > 0, nil
}

func normalizedHeartbeatTTL(ttlSeconds int) int {
	if ttlSeconds <= 0 {
		return 60
	}
	if ttlSeconds < 5 {
		return 5
	}
	if ttlSeconds > 300 {
		return 300
	}
	return ttlSeconds
}

func workHeartbeatResult(work EnvironmentWork, ttlSeconds int, leaseExtended bool, format func(time.Time) string) WorkHeartbeatResult {
	lastHeartbeat := ""
	if work.LatestHeartbeatAt != nil {
		lastHeartbeat = format(*work.LatestHeartbeatAt)
	}
	return WorkHeartbeatResult{
		Work: work, TTLSeconds: ttlSeconds, LeaseExtended: leaseExtended, LastHeartbeat: lastHeartbeat,
	}
}

func matchesExpectedHeartbeat(latest *time.Time, expected string, format func(time.Time) string) bool {
	if expected == "" {
		return true
	}
	if expected == "NO_HEARTBEAT" {
		return latest == nil
	}
	return latest != nil && format(*latest) == expected
}

func environmentWriteParamsFrom(env Environment) environmentWriteParams {
	return environmentWriteParams{
		UUID: env.UUID, ExternalID: env.ExternalID, OrganizationUUID: env.OrganizationUUID,
		WorkspaceUUID: env.WorkspaceUUID, CreatedByAPIKeyUUID: nullableString(env.CreatedByAPIKeyUUID),
		Name: env.Name, Description: env.Description,
		Config: agentJSONArg(env.Config), Metadata: agentJSONArg(env.Metadata),
		BuildJobID: env.BuildJobID, Scope: env.Scope, Provider: env.Provider, ResolvedTemplate: env.ResolvedTemplate,
		ResolvedBuildJobID: env.ResolvedBuildJobID, ResolvedPackages: agentJSONArg(env.ResolvedPackages),
		CreatedAt: env.CreatedAt, UpdatedAt: env.UpdatedAt,
	}
}

func environmentPageParams(params ListEnvironmentsPageParams) environmentPageMapperParams {
	return environmentPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, FetchLimit: params.Limit + 1,
		Cursor: params.Cursor, IncludeArchived: params.IncludeArchived,
		ArchivedOnly: params.ArchivedOnly, Search: params.Search,
	}
}

func environmentWorkWriteParamsFrom(work EnvironmentWork) environmentWorkWriteParams {
	return environmentWorkWriteParams{
		UUID: work.UUID, ExternalID: work.ExternalID, OrganizationUUID: work.OrganizationUUID,
		WorkspaceUUID: work.WorkspaceUUID, EnvironmentUUID: work.EnvironmentUUID,
		EnvironmentExternalID: work.EnvironmentExternalID,
		SessionUUID:           work.SessionUUID, Metadata: agentJSONArg(work.Metadata),
		Secret: work.Secret, State: work.State, CreatedAt: work.CreatedAt,
		TraceParent: nullableString(work.TraceParent),
	}
}

func environmentWorkPageParams(params ListEnvironmentWorkPageParams) environmentWorkPageMapperParams {
	return environmentWorkPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, EnvironmentExternalID: params.EnvironmentExternalID,
		FetchLimit: params.Limit + 1, Cursor: params.Cursor,
	}
}

func environmentSandboxWriteParamsFrom(sandbox EnvironmentSandbox) environmentSandboxWriteParams {
	return environmentSandboxWriteParams{
		UUID: sandbox.UUID, ExternalID: sandbox.ExternalID, OrganizationUUID: sandbox.OrganizationUUID,
		WorkspaceUUID: sandbox.WorkspaceUUID, EnvironmentUUID: sandbox.EnvironmentUUID,
		EnvironmentExternalID: sandbox.EnvironmentExternalID, WorkUUID: sandbox.WorkUUID,
		WorkExternalID: sandbox.WorkExternalID, Provider: sandbox.Provider, Template: sandbox.Template,
		ProviderSandboxID: sandbox.ProviderSandboxID, State: sandbox.State,
		Metadata:  agentJSONArg(sandbox.Metadata),
		LastError: sandbox.LastError, CreatedAt: sandbox.CreatedAt,
	}
}

func environmentsFromRows(rows []environmentMapperRow) []Environment {
	environments := make([]Environment, len(rows))
	for index := range rows {
		environments[index] = rows[index].environment()
	}
	return environments
}

func environmentWorkFromRows(rows []environmentWorkMapperRow) []EnvironmentWork {
	work := make([]EnvironmentWork, len(rows))
	for index := range rows {
		work[index] = rows[index].work()
	}
	return work
}

func (r environmentMapperRow) environment() Environment {
	return Environment{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, CreatedByAPIKeyUUID: stringFromNullable(r.CreatedByAPIKeyUUID),
		Name: r.Name, Description: r.Description, Config: bytes.Clone(r.Config), Metadata: bytes.Clone(r.Metadata),
		BuildJobID: r.BuildJobID, Scope: r.Scope, Provider: r.Provider, ResolvedTemplate: r.ResolvedTemplate,
		ResolvedBuildJobID: r.ResolvedBuildJobID, ResolvedPackages: bytes.Clone(r.ResolvedPackages),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		ArchivedAt: r.ArchivedAt, DeletedAt: r.DeletedAt,
	}
}

func (r environmentKeyMapperRow) key() EnvironmentKey {
	return EnvironmentKey{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, WorkspaceExternalID: r.WorkspaceExternalID,
		EnvironmentUUID: r.EnvironmentUUID, EnvironmentExternalID: r.EnvironmentExternalID,
	}
}

func (r environmentWorkMapperRow) work() EnvironmentWork {
	var traceParent string
	if r.TraceParent != nil {
		traceParent = *r.TraceParent
	}
	return EnvironmentWork{
		QueuedAt: r.QueuedAt, TraceParent: traceParent,
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, EnvironmentUUID: r.EnvironmentUUID,
		EnvironmentExternalID: r.EnvironmentExternalID,
		SessionUUID:           r.SessionUUID, SessionExternalID: r.SessionExternalID,
		Metadata: bytes.Clone(r.Metadata),
		Secret:   r.Secret, State: r.State, ClaimedByWorkerID: r.ClaimedByWorkerID,
		ClaimExpiresAt: r.ClaimExpiresAt, AcknowledgedAt: r.AcknowledgedAt, StartedAt: r.StartedAt,
		LatestHeartbeatAt: r.LatestHeartbeatAt, HeartbeatTTLSeconds: r.HeartbeatTTLSeconds,
		StopRequestedAt: r.StopRequestedAt, StoppedAt: r.StoppedAt,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DeletedAt: r.DeletedAt,
	}
}

func (r environmentSandboxMapperRow) sandbox() EnvironmentSandbox {
	return EnvironmentSandbox{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, EnvironmentUUID: r.EnvironmentUUID,
		EnvironmentExternalID: r.EnvironmentExternalID, WorkUUID: r.WorkUUID,
		WorkExternalID: r.WorkExternalID, Provider: r.Provider, Template: r.Template,
		ProviderSandboxID: r.ProviderSandboxID, State: r.State, Metadata: bytes.Clone(r.Metadata),
		LastError: r.LastError, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, StoppedAt: r.StoppedAt,
	}
}

func coalesceWorkState(state string) string {
	if state == "" {
		return "queued"
	}
	return state
}

func nullableWorkerID(workerID string) *string {
	if workerID == "" {
		return nil
	}
	return &workerID
}

func optionalEnvironmentString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
