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
	StopReason            *string
	Metadata              json.RawMessage
	LastError             *string
	PhaseState            string
	PhaseStartedAt        time.Time
	PreparingMS           int64
	ToolExecutingMS       int64
	PortServingMS         int64
	IdleRunningMS         int64
	PausedMS              int64
	StoppingMS            int64
	LeaseExpiresAt        *time.Time
	ProviderLeaseCount    int64
	PoolEntryUUID         *string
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
	mapper := NewEnvironmentMapper(d.mapperDB)
	row, err := mapper.ArchiveByExternalID(ctx, workspaceUUID, externalID)
	if !errors.Is(err, sql.ErrNoRows) {
		return row.environment(), err == nil, err
	}
	current, loadErr := d.GetEnvironment(ctx, workspaceUUID, externalID)
	return current, false, loadErr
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
		return nil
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
		if !matchesExpectedHeartbeat(current.LatestHeartbeatAt, expectedLastHeartbeat, format) {
			return ErrPreconditionFailed
		}

		nextState := current.State
		leaseExtended := nextState != "stopping" && nextState != "stopped"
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
		updated := updatedRow.work()
		lastHeartbeat := ""
		if updated.LatestHeartbeatAt != nil {
			lastHeartbeat = format(*updated.LatestHeartbeatAt)
		}
		result = WorkHeartbeatResult{
			Work: updated, TTLSeconds: ttlSeconds, LeaseExtended: leaseExtended, LastHeartbeat: lastHeartbeat,
		}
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

func (d *DB) FailEnvironmentSandboxAndRequeueRecovery(
	ctx context.Context,
	sandbox EnvironmentSandbox,
	work EnvironmentWork,
	providerSandboxID string,
	cause error,
	retryAt time.Time,
) (bool, error) {
	requeued := false
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxMapper := NewEnvironmentSandboxMapper(executor)
		workMapper := NewEnvironmentWorkMapper(executor)
		now := time.Now().UTC()
		message := cause.Error()
		if err := sandboxMapper.UpdateState(ctx, environmentSandboxStateParams{
			WorkspaceUUID:     sandbox.WorkspaceUUID,
			ExternalID:        sandbox.ExternalID,
			State:             "failed",
			ProviderSandboxID: optionalEnvironmentString(providerSandboxID),
			LastError:         &message,
			StoppedAt:         &now,
		}); err != nil {
			return err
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
		requeued = rowsAffected == 1
		return nil
	})
	return requeued, err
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
	return d.updateEnvironmentSandboxStateWithReason(ctx, workspaceUUID, externalID, state, nil, providerSandboxID, lastError, stoppedAt)
}

func (d *DB) MarkEnvironmentSandboxRunningWithPhase(ctx context.Context, workspaceUUID, externalID, providerSandboxID, initialPhase string, leaseExpiresAt time.Time) error {
	if initialPhase == "" {
		initialPhase = SandboxPhaseIdleRunning
	}
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		locked, found, err := mapper.LockForStateUpdate(ctx, workspaceUUID, externalID)
		if err != nil || !found {
			return err
		}
		if locked.State == "stopped" && locked.StopReason != nil && (*locked.StopReason == "session_archived" || *locked.StopReason == "session_deleted" || *locked.StopReason == "pool_returned") {
			return nil
		}
		if locked.PhaseState == SandboxPhaseTerminal {
			return nil
		}
		nextState := "running"
		nextPhase := initialPhase
		var nextStopReason *string
		nextLease := &leaseExpiresAt
		if locked.RemovalReason != nil && *locked.RemovalReason != "" {
			nextState = "stopping"
			nextPhase = SandboxPhaseStopping
			nextStopReason = locked.RemovalReason
			nextLease = nil
		}
		_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, locked, locked.DBNow, SandboxPhaseTransition{
			OrganizationUUID:  locked.OrganizationUUID,
			WorkspaceUUID:     locked.WorkspaceUUID,
			SandboxUUID:       locked.UUID,
			NextState:         nextState,
			NextPhase:         nextPhase,
			StopReason:        nextStopReason,
			ProviderSandboxID: &providerSandboxID,
			LeaseExpiresAt:    nextLease,
		})
		return err
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err
}

func (d *DB) MarkEnvironmentSandboxStopping(ctx context.Context, workspaceUUID, externalID, stopReason string, providerSandboxID, lastError *string) error {
	reason := optionalEnvironmentString(stopReason)
	return d.updateEnvironmentSandboxStateWithReason(ctx, workspaceUUID, externalID, "stopping", reason, providerSandboxID, lastError, nil)
}

func (d *DB) updateEnvironmentSandboxStateWithReason(ctx context.Context, workspaceUUID string, externalID, state string, stopReason, providerSandboxID, lastError *string, stoppedAt *time.Time) error {
	var delta SandboxPhaseDelta
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewEnvironmentSandboxMapper(executor)
		if _, _, err := mapper.LockOwnerSession(ctx, workspaceUUID, externalID); err != nil {
			return err
		}
		locked, found, err := mapper.LockByExternalID(ctx, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		if err := mapper.UpdateState(ctx, environmentSandboxStateParams{
			WorkspaceUUID: workspaceUUID, ExternalID: externalID, State: state,
			StopReason: stopReason, ProviderSandboxID: providerSandboxID, LastError: lastError, StoppedAt: stoppedAt,
		}); err != nil {
			return err
		}
		if !found {
			return nil
		}
		after, foundAfter, err := mapper.FindByUUID(ctx, locked.OrganizationUUID, locked.WorkspaceUUID, locked.UUID)
		if err != nil || !foundAfter {
			return err
		}
		if (after.State != locked.State || after.State == "failed" || after.State == "stopped") && locked.PhaseState != SandboxPhaseTerminal {
			_, delta, err = settleSandboxPhaseRowTx(ctx, mapper, locked, locked.DBNow, SandboxPhaseTransition{
				OrganizationUUID: after.OrganizationUUID,
				WorkspaceUUID:    after.WorkspaceUUID,
				SandboxUUID:      after.UUID,
				NextState:        after.State,
				NextPhase:        phaseForSandboxState(after.State),
				StopReason:       after.StopReason,
			})
			return err
		}
		return nil
	})
	if err == nil {
		d.notifySandboxPhaseDelta(ctx, delta)
	}
	return err
}

func (d *DB) BindEnvironmentSandboxPoolEntry(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID, poolEntryUUID, providerSandboxID string) (bool, error) {
	rows, err := NewEnvironmentSandboxMapper(d.mapperDB).BindPoolEntry(ctx, organizationUUID, workspaceUUID, sandboxUUID, poolEntryUUID, providerSandboxID)
	return rows == 1, err
}

func (d *DB) GetActiveEnvironmentSandboxForWork(ctx context.Context, workspaceUUID string, environmentExternalID, workExternalID string) (EnvironmentSandbox, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	row, err := mapper.FindActiveForWork(ctx, workspaceUUID, environmentExternalID, workExternalID)
	if err != nil {
		return EnvironmentSandbox{}, mapNoRows(err)
	}
	return row.sandbox(), nil
}

func (d *DB) GetRenewableEnvironmentSandboxForCodeSession(ctx context.Context, codeSessionExternalID string) (EnvironmentSandbox, error) {
	return d.getActiveEnvironmentSandboxForCodeSession(ctx, codeSessionExternalID, []string{"running"})
}

func (d *DB) GetResumableEnvironmentSandboxForCodeSession(ctx context.Context, codeSessionExternalID string) (EnvironmentSandbox, error) {
	mapper := NewEnvironmentSandboxMapper(d.mapperDB)
	row, err := mapper.FindResumableByCodeSessionExternalIDAndWorkerStatuses(ctx, codeSessionExternalID, []string{"idle", "running", "requires_action"})
	if err != nil {
		return EnvironmentSandbox{}, mapNoRows(err)
	}
	return row.sandbox(), nil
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
	deltaRows, err := mapper.ScheduleRecoveryForCodeSession(ctx, environmentSandboxRecoveryParams{
		CodeSessionExternalID: codeSessionExternalID,
		ProviderSandboxID:     providerSandboxID,
		LastError:             lastError,
		TraceParent:           nullableString(traceParent),
	})
	if err != nil {
		return false, err
	}
	if len(deltaRows) > 0 {
		d.notifySandboxPhaseDeltas(ctx, sandboxPhaseDeltas(deltaRows))
	}
	return len(deltaRows) > 0, nil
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
		Metadata: agentJSONArg(sandbox.Metadata), LastError: sandbox.LastError,
		PoolEntryUUID: sandbox.PoolEntryUUID, CreatedAt: sandbox.CreatedAt,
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
		ProviderSandboxID: r.ProviderSandboxID, State: r.State, StopReason: r.StopReason,
		Metadata: bytes.Clone(r.Metadata), LastError: r.LastError,
		PhaseState: r.PhaseState, PhaseStartedAt: r.PhaseStartedAt,
		PreparingMS: r.PreparingMS, ToolExecutingMS: r.ToolExecutingMS,
		PortServingMS: r.PortServingMS, IdleRunningMS: r.IdleRunningMS,
		PausedMS: r.PausedMS, StoppingMS: r.StoppingMS,
		LeaseExpiresAt: r.LeaseExpiresAt, ProviderLeaseCount: r.ProviderLeaseCount,
		PoolEntryUUID: r.PoolEntryUUID,
		CreatedAt:     r.CreatedAt, UpdatedAt: r.UpdatedAt, StoppedAt: r.StoppedAt,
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
