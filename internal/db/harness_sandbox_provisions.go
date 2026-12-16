package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const (
	HarnessSandboxProvisionQueued    = "queued"
	HarnessSandboxProvisionRunning   = "running"
	HarnessSandboxProvisionReady     = "ready"
	HarnessSandboxProvisionFailed    = "failed"
	HarnessSandboxProvisionCancelled = "cancelled"
)

type HarnessSandboxProvision struct {
	UUID             string
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	CodeSessionUUID  string
	Generation       int64
	State            string
	Attempt          int
	MaxAttempts      int
	DeadlineAt       time.Time
	WorkerUUID       *string
	SandboxUUID      *string
	NextRetryAt      time.Time
	PublishedAt      *time.Time
	LeaseExpiresAt   *time.Time
	LastError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type HarnessSandboxParkOutcome string

const (
	HarnessSandboxParkIgnored      HarnessSandboxParkOutcome = "ignored"
	HarnessSandboxParkSandboxReady HarnessSandboxParkOutcome = "sandbox_ready"
	HarnessSandboxParkParked       HarnessSandboxParkOutcome = "parked"
)

type HarnessSandboxParkResult struct {
	Outcome       HarnessSandboxParkOutcome
	Provision     HarnessSandboxProvision
	ShouldPublish bool
}

type HarnessSandboxProvisionClaimOutcome string

const (
	HarnessSandboxProvisionClaimIgnored      HarnessSandboxProvisionClaimOutcome = "ignored"
	HarnessSandboxProvisionClaimAlreadyReady HarnessSandboxProvisionClaimOutcome = "already_ready"
	HarnessSandboxProvisionClaimFailed       HarnessSandboxProvisionClaimOutcome = "failed"
	HarnessSandboxProvisionClaimClaimed      HarnessSandboxProvisionClaimOutcome = "claimed"
)

type HarnessSandboxProvisionClaim struct {
	Outcome             HarnessSandboxProvisionClaimOutcome
	Provision           HarnessSandboxProvision
	CodeSession         CodeSession
	PreviousSandboxUUID string
}

type HarnessSandboxProvisionFailureOutcome string

const (
	HarnessSandboxProvisionOutcomeIgnored        HarnessSandboxProvisionFailureOutcome = "ignored"
	HarnessSandboxProvisionOutcomeRetryScheduled HarnessSandboxProvisionFailureOutcome = "retry_scheduled"
	HarnessSandboxProvisionOutcomeFailed         HarnessSandboxProvisionFailureOutcome = "failed"
)

type HarnessSandboxProvisionFailureResult struct {
	Outcome   HarnessSandboxProvisionFailureOutcome
	Provision HarnessSandboxProvision
}

type HarnessSandboxProvisionRecovery struct {
	Outcome         HarnessSandboxProvisionFailureOutcome
	Provision       HarnessSandboxProvision
	StaleProviderID string
}

type HarnessFailedWaitingSandboxTool struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	ThreadUUID       string
	ThreadExternalID string
	CodeSessionUUID  string
	Turn             HarnessTurnRef
	ToolUUID         string
	CallID           string
	ToolName         string
	Generation       int64
	LastError        string
}

var errProvisionCASConflict = errors.New("sandbox provision cas conflict")

func (r harnessProvisionSessionRow) activeCloudHarness() bool {
	return r.DeletedAt == nil && r.ArchivedAt == nil && r.Status != "terminated" && r.ExecutionRuntime == sessioncontract.CloudHarnessRuntime
}

func (r harnessSandboxProvisionRow) provision() HarnessSandboxProvision {
	return HarnessSandboxProvision{
		UUID:             r.UUID,
		OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID:    r.WorkspaceUUID,
		SessionUUID:      r.SessionUUID,
		CodeSessionUUID:  r.CodeSessionUUID,
		Generation:       r.Generation,
		State:            r.State,
		Attempt:          r.Attempt,
		MaxAttempts:      r.MaxAttempts,
		DeadlineAt:       r.DeadlineAt,
		WorkerUUID:       r.WorkerUUID,
		SandboxUUID:      r.SandboxUUID,
		NextRetryAt:      r.NextRetryAt,
		PublishedAt:      r.PublishedAt,
		LeaseExpiresAt:   r.LeaseExpiresAt,
		LastError:        r.LastError,
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
	}
}

func (r harnessFailedWaitingToolRow) item() HarnessFailedWaitingSandboxTool {
	threadExternalID := "root"
	if r.ThreadExternalID != nil && *r.ThreadExternalID != "" {
		threadExternalID = *r.ThreadExternalID
	}
	return HarnessFailedWaitingSandboxTool{
		OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID:    r.WorkspaceUUID,
		SessionUUID:      r.SessionUUID,
		ThreadUUID:       r.ThreadUUID,
		ThreadExternalID: threadExternalID,
		CodeSessionUUID:  r.CodeSessionUUID,
		Turn: HarnessTurnRef{
			UUID:             r.ExecutionTurnUUID,
			OrganizationUUID: r.OrganizationUUID,
			WorkspaceUUID:    r.WorkspaceUUID,
			SessionUUID:      r.SessionUUID,
			ThreadUUID:       r.ThreadUUID,
		},
		ToolUUID:   r.ToolUUID,
		CallID:     r.CallID,
		ToolName:   r.ToolName,
		Generation: r.Generation,
		LastError:  r.LastError,
	}
}

func lockActiveProvisionSessionAndCodeSessionTx(
	ctx context.Context,
	mapper HarnessSandboxProvisionMapper,
	sessionUUID string,
	codeSessionUUID string,
) (harnessProvisionSessionRow, codeSessionRow, bool, error) {
	sessionRow, found, err := mapper.LockSessionByUUID(ctx, sessionUUID)
	if err != nil || !found {
		return harnessProvisionSessionRow{}, codeSessionRow{}, false, err
	}
	codeRow, codeFound, err := mapper.LockCodeSessionByUUID(ctx, codeSessionUUID)
	if err != nil || !codeFound {
		return sessionRow, codeSessionRow{}, false, err
	}
	active := sessionRow.activeCloudHarness() && codeRow.DeletedAt == nil && codeRow.Status == "active" && codeRow.SessionUUID == sessionRow.UUID
	return sessionRow, codeRow, active, nil
}

func hasRunningSandboxTx(ctx context.Context, executor yourbatis.Executor, codeSessionExternalID string) (bool, error) {
	_, err := NewEnvironmentSandboxMapper(executor).FindActiveByCodeSessionExternalIDAndWorkerStatuses(
		ctx, codeSessionExternalID, []string{"idle", "running", "requires_action"},
	)
	if errors.Is(err, ErrNotFound) || errors.Is(err, mapNoRows(err)) && mapNoRows(err) == ErrNotFound {
		return false, nil
	}
	if err != nil {
		mapped := mapNoRows(err)
		if errors.Is(mapped, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (d *DB) ParkHarnessToolWaitingSandbox(
	ctx context.Context,
	ref HarnessTurnRef,
	toolUUID string,
	dispatchAttempt int,
	codeSessionUUID string,
	totalBudget time.Duration,
	maxAttempts int,
) (HarnessSandboxParkResult, error) {
	ref = ref.normalized()
	if totalBudget <= 0 {
		totalBudget = 4 * time.Minute
	}
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	var result HarnessSandboxParkResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		provisionMapper := NewHarnessSandboxProvisionMapper(executor)
		sessionRow, codeRow, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, provisionMapper, ref.SessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		if !active || sessionRow.OrganizationUUID != ref.OrganizationUUID || sessionRow.WorkspaceUUID != ref.WorkspaceUUID {
			result = HarnessSandboxParkResult{Outcome: HarnessSandboxParkIgnored}
			return nil
		}
		cloudMapper := NewCloudHarnessMapper(executor)
		turn, turnFound, err := cloudMapper.Lock(ctx, ref)
		if err != nil {
			return err
		}
		if !turnFound || !harnessToolExecutionTurnActive(turn.State) {
			result = HarnessSandboxParkResult{Outcome: HarnessSandboxParkIgnored}
			return nil
		}
		toolRow, toolFound, err := cloudMapper.FindTool(ctx, ref, toolUUID)
		if err != nil {
			return err
		}
		if !toolFound || toolRow.Result != nil || toolRow.Pool != sessioncontract.HarnessToolPoolSandbox ||
			toolRow.DispatchState != HarnessToolDispatchQueued || toolRow.DispatchAttempt != dispatchAttempt {
			result = HarnessSandboxParkResult{Outcome: HarnessSandboxParkIgnored}
			return nil
		}
		ready, err := hasRunningSandboxTx(ctx, executor, codeRow.ExternalID)
		if err != nil {
			return err
		}
		if ready {
			result = HarnessSandboxParkResult{Outcome: HarnessSandboxParkSandboxReady}
			return nil
		}
		activeProvision, found, err := provisionMapper.FindActiveForCodeSession(ctx, codeSessionUUID)
		if err != nil {
			return err
		}
		if !found {
			maxGen, err := provisionMapper.MaxGenerationForCodeSession(ctx, codeSessionUUID)
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			activeProvision, err = provisionMapper.Insert(ctx, harnessSandboxProvisionInsertParams{
				UUID:             uuid.NewString(),
				OrganizationUUID: ref.OrganizationUUID,
				WorkspaceUUID:    ref.WorkspaceUUID,
				SessionUUID:      ref.SessionUUID,
				CodeSessionUUID:  codeSessionUUID,
				Generation:       maxGen + 1,
				MaxAttempts:      maxAttempts,
				DeadlineAt:       now.Add(totalBudget),
				NextRetryAt:      now,
			})
			if err != nil {
				return err
			}
		}
		rows, err := provisionMapper.ParkToolWaitingSandbox(ctx, ref, toolUUID, dispatchAttempt, activeProvision.Generation)
		if err != nil {
			return err
		}
		if rows == 0 {
			return errProvisionCASConflict
		}
		provision := activeProvision.provision()
		result = HarnessSandboxParkResult{
			Outcome:       HarnessSandboxParkParked,
			Provision:     provision,
			ShouldPublish: provision.State == HarnessSandboxProvisionQueued && provision.PublishedAt == nil,
		}
		return nil
	})
	if errors.Is(err, errProvisionCASConflict) {
		return HarnessSandboxParkResult{Outcome: HarnessSandboxParkIgnored}, nil
	}
	return result, err
}

func (d *DB) MarkHarnessSandboxProvisionPublished(ctx context.Context, codeSessionUUID string, generation int64, attempt int) error {
	return NewHarnessSandboxProvisionMapper(d.mapperDB).MarkPublished(ctx, codeSessionUUID, generation, attempt)
}

func (d *DB) ListDispatchableHarnessSandboxProvisions(ctx context.Context, limit int) ([]HarnessSandboxProvision, error) {
	rows, err := NewHarnessSandboxProvisionMapper(d.mapperDB).ListDispatchable(ctx, limit)
	if err != nil {
		return nil, err
	}
	items := make([]HarnessSandboxProvision, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.provision())
	}
	return items, nil
}

func (d *DB) ClaimHarnessSandboxProvision(
	ctx context.Context,
	sessionUUID string,
	codeSessionUUID string,
	generation int64,
	attempt int,
	workerUUID string,
	leaseTTL time.Duration,
) (HarnessSandboxProvisionClaim, error) {
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	var claim HarnessSandboxProvisionClaim
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessSandboxProvisionMapper(executor)
		_, codeRow, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, mapper, sessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		row, found, err := mapper.LockByCodeSessionAndGeneration(ctx, codeSessionUUID, generation)
		if err != nil || !found {
			claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
			return err
		}
		if !active {
			if row.State == HarnessSandboxProvisionQueued || row.State == HarnessSandboxProvisionRunning {
				if _, err := mapper.CancelByUUID(ctx, row.UUID, row.Generation); err != nil {
					return err
				}
			}
			claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
			return nil
		}
		if row.State != HarnessSandboxProvisionQueued || row.Attempt != attempt {
			claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
			return nil
		}
		now := time.Now().UTC()
		if !row.DeadlineAt.After(now) {
			reason := "sandbox provisioning timed out"
			rows, err := mapper.FailQueuedByUUID(ctx, row.UUID, row.Generation, row.Attempt, reason)
			if err != nil {
				return err
			}
			if rows != 1 {
				claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
				return nil
			}
			row.State = HarnessSandboxProvisionFailed
			row.LastError = reason
			claim = HarnessSandboxProvisionClaim{
				Outcome:   HarnessSandboxProvisionClaimFailed,
				Provision: row.provision(),
			}
			return nil
		}
		ready, err := hasRunningSandboxTx(ctx, executor, codeRow.ExternalID)
		if err != nil {
			return err
		}
		if ready {
			rows, err := mapper.MarkReadyFromQueued(ctx, row.UUID, row.Generation, row.Attempt)
			if err != nil {
				return err
			}
			if rows != 1 {
				claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
				return nil
			}
			if _, err := mapper.ReleaseWaitingToolsForGeneration(ctx, row.SessionUUID, row.Generation); err != nil {
				return err
			}
			row.State = HarnessSandboxProvisionReady
			row.LeaseExpiresAt = nil
			claim = HarnessSandboxProvisionClaim{
				Outcome:   HarnessSandboxProvisionClaimAlreadyReady,
				Provision: row.provision(),
			}
			return nil
		}
		leaseExpiresAt := now.Add(leaseTTL)
		rows, err := mapper.MarkRunning(ctx, harnessSandboxProvisionRunningParams{
			CodeSessionUUID: codeSessionUUID,
			Generation:      generation,
			Attempt:         attempt,
			WorkerUUID:      workerUUID,
			LeaseExpiresAt:  leaseExpiresAt,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			claim = HarnessSandboxProvisionClaim{Outcome: HarnessSandboxProvisionClaimIgnored}
			return nil
		}
		previousSandboxUUID := ""
		if row.SandboxUUID != nil {
			previousSandboxUUID = *row.SandboxUUID
		}
		row.State = HarnessSandboxProvisionRunning
		row.WorkerUUID = &workerUUID
		row.LeaseExpiresAt = &leaseExpiresAt
		claim = HarnessSandboxProvisionClaim{
			Outcome:             HarnessSandboxProvisionClaimClaimed,
			Provision:           row.provision(),
			CodeSession:         codeRow.session(),
			PreviousSandboxUUID: previousSandboxUUID,
		}
		return nil
	})
	return claim, err
}

func (r harnessSandboxProvisionRow) ownedBy(sessionUUID, codeSessionUUID string, generation int64, attempt int, workerUUID string) bool {
	now := time.Now()
	return r.SessionUUID == sessionUUID && r.CodeSessionUUID == codeSessionUUID && r.Generation == generation &&
		r.Attempt == attempt && r.State == HarnessSandboxProvisionRunning && r.WorkerUUID != nil && *r.WorkerUUID == workerUUID &&
		r.LeaseExpiresAt != nil && r.LeaseExpiresAt.After(now) && r.DeadlineAt.After(now)
}

func (d *DB) BindCreatingSandboxToProvision(
	ctx context.Context,
	provisionUUID string,
	sessionUUID string,
	codeSessionUUID string,
	generation int64,
	attempt int,
	workerUUID string,
	sandbox EnvironmentSandbox,
) (EnvironmentSandbox, bool, error) {
	var result EnvironmentSandbox
	var bound bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		provisionMapper := NewHarnessSandboxProvisionMapper(executor)
		sessionRow, codeRow, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, provisionMapper, sessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		if !active || sessionRow.OrganizationUUID != sandbox.OrganizationUUID || sessionRow.WorkspaceUUID != sandbox.WorkspaceUUID || codeRow.UUID != codeSessionUUID || codeRow.EnvironmentUUID != sandbox.EnvironmentUUID {
			return ErrInvalidState
		}
		row, found, err := provisionMapper.LockByUUID(ctx, provisionUUID)
		if err != nil || !found {
			return ErrInvalidState
		}
		if !row.ownedBy(sessionUUID, codeSessionUUID, generation, attempt, workerUUID) {
			return ErrInvalidState
		}
		sandboxMapper := NewEnvironmentSandboxMapper(executor)
		current, pendingFound, err := sandboxMapper.FindPendingForCodeSession(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		if pendingFound {
			result = current.sandbox()
			bound = false
			return nil
		}
		sandbox.SessionUUID = &sessionUUID
		sandbox.CodeSessionUUID = &codeSessionUUID
		sandbox.WorkUUID = nil
		sandbox.WorkExternalID = nil
		inserted, err := sandboxMapper.Insert(ctx, environmentSandboxWriteParamsFrom(sandbox))
		if err != nil {
			return err
		}
		rows, err := provisionMapper.BindSandboxUUID(ctx, provisionUUID, generation, attempt, workerUUID, inserted.UUID)
		if err != nil {
			return err
		}
		if rows != 1 {
			return errProvisionCASConflict
		}
		result = inserted.sandbox()
		bound = true
		return nil
	})
	if errors.Is(err, errProvisionCASConflict) {
		return EnvironmentSandbox{}, false, ErrInvalidState
	}
	return result, bound, err
}

func (d *DB) RenewHarnessSandboxProvisionLease(
	ctx context.Context,
	provisionUUID string,
	generation int64,
	attempt int,
	workerUUID string,
	leaseTTL time.Duration,
) (bool, error) {
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	rows, err := NewHarnessSandboxProvisionMapper(d.mapperDB).RenewLease(
		ctx, provisionUUID, generation, attempt, workerUUID, time.Now().UTC().Add(leaseTTL),
	)
	return rows == 1, err
}

func (d *DB) CompleteHarnessSandboxProvision(
	ctx context.Context,
	provisionUUID string,
	sessionUUID string,
	codeSessionUUID string,
	workspaceUUID string,
	generation int64,
	attempt int,
	workerUUID string,
	sandboxUUID string,
	providerSandboxID string,
) (bool, int64, error) {
	var completed bool
	var released int64
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		provisionMapper := NewHarnessSandboxProvisionMapper(executor)
		_, _, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, provisionMapper, sessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		if !active {
			return errProvisionCASConflict
		}
		row, found, err := provisionMapper.LockByUUID(ctx, provisionUUID)
		if err != nil {
			return err
		}
		if !found || !row.ownedBy(sessionUUID, codeSessionUUID, generation, attempt, workerUUID) {
			return errProvisionCASConflict
		}
		if row.SandboxUUID == nil || *row.SandboxUUID != sandboxUUID || row.WorkspaceUUID != workspaceUUID {
			return errProvisionCASConflict
		}
		sandboxRows, err := NewEnvironmentSandboxMapper(executor).MarkRunningIfCreating(ctx, workspaceUUID, sandboxUUID, providerSandboxID)
		if err != nil {
			return err
		}
		if sandboxRows != 1 {
			return errProvisionCASConflict
		}
		provisionRows, err := provisionMapper.MarkReady(ctx, provisionUUID, generation, attempt, workerUUID)
		if err != nil {
			return err
		}
		if provisionRows != 1 {
			return errProvisionCASConflict
		}
		released, err = provisionMapper.ReleaseWaitingToolsForGeneration(ctx, sessionUUID, generation)
		if err != nil {
			return err
		}
		completed = true
		return nil
	})
	if errors.Is(err, errProvisionCASConflict) {
		return false, 0, nil
	}
	return completed, released, err
}

func (d *DB) CompleteHarnessSandboxProvisionAlreadyRunning(
	ctx context.Context,
	provisionUUID string,
	sessionUUID string,
	codeSessionUUID string,
	generation int64,
	attempt int,
	workerUUID string,
) (bool, int64, error) {
	var completed bool
	var released int64
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		provisionMapper := NewHarnessSandboxProvisionMapper(executor)
		_, codeRow, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, provisionMapper, sessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		if !active {
			return errProvisionCASConflict
		}
		ready, err := hasRunningSandboxTx(ctx, executor, codeRow.ExternalID)
		if err != nil {
			return err
		}
		if !ready {
			return errProvisionCASConflict
		}
		row, found, err := provisionMapper.LockByUUID(ctx, provisionUUID)
		if err != nil {
			return err
		}
		if !found || !row.ownedBy(sessionUUID, codeSessionUUID, generation, attempt, workerUUID) {
			return errProvisionCASConflict
		}
		provisionRows, err := provisionMapper.MarkReady(ctx, provisionUUID, generation, attempt, workerUUID)
		if err != nil {
			return err
		}
		if provisionRows != 1 {
			return errProvisionCASConflict
		}
		released, err = provisionMapper.ReleaseWaitingToolsForGeneration(ctx, sessionUUID, generation)
		if err != nil {
			return err
		}
		completed = true
		return nil
	})
	if errors.Is(err, errProvisionCASConflict) {
		return false, 0, nil
	}
	return completed, released, err
}

func (d *DB) ScheduleHarnessSandboxProvisionRetryOrFail(
	ctx context.Context,
	provisionUUID string,
	sessionUUID string,
	codeSessionUUID string,
	generation int64,
	attempt int,
	workerUUID string,
	retryable bool,
	retryDelay time.Duration,
	minRemainingBudget time.Duration,
	lastError string,
) (HarnessSandboxProvisionFailureResult, error) {
	var result HarnessSandboxProvisionFailureResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessSandboxProvisionMapper(executor)
		_, _, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, mapper, sessionUUID, codeSessionUUID)
		if err != nil {
			return err
		}
		row, found, err := mapper.LockByUUID(ctx, provisionUUID)
		if err != nil || !found {
			result = HarnessSandboxProvisionFailureResult{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return err
		}
		if !row.ownedBy(sessionUUID, codeSessionUUID, generation, attempt, workerUUID) {
			result = HarnessSandboxProvisionFailureResult{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return nil
		}
		if !active {
			if _, err := mapper.CancelByUUID(ctx, row.UUID, row.Generation); err != nil {
				return err
			}
			result = HarnessSandboxProvisionFailureResult{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return nil
		}
		now := time.Now().UTC()
		if retryable && attempt+1 < row.MaxAttempts && now.Add(retryDelay+minRemainingBudget).Before(row.DeadlineAt) {
			nextRetry := now.Add(retryDelay)
			rows, err := mapper.ScheduleRetry(ctx, harnessSandboxProvisionRetryParams{
				UUID:        row.UUID,
				Generation:  row.Generation,
				Attempt:     row.Attempt,
				WorkerUUID:  workerUUID,
				NextRetryAt: nextRetry,
				LastError:   lastError,
			})
			if err != nil {
				return err
			}
			if rows != 1 {
				result = HarnessSandboxProvisionFailureResult{Outcome: HarnessSandboxProvisionOutcomeIgnored}
				return nil
			}
			row.State = HarnessSandboxProvisionQueued
			row.Attempt = attempt + 1
			row.WorkerUUID = nil
			row.LeaseExpiresAt = nil
			row.PublishedAt = nil
			row.NextRetryAt = nextRetry
			row.LastError = lastError
			result = HarnessSandboxProvisionFailureResult{
				Outcome:   HarnessSandboxProvisionOutcomeRetryScheduled,
				Provision: row.provision(),
			}
			return nil
		}
		rows, err := mapper.MarkFailed(ctx, harnessSandboxProvisionFailParams{
			UUID:       row.UUID,
			Generation: row.Generation,
			Attempt:    row.Attempt,
			WorkerUUID: workerUUID,
			LastError:  lastError,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			result = HarnessSandboxProvisionFailureResult{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return nil
		}
		row.State = HarnessSandboxProvisionFailed
		row.WorkerUUID = nil
		row.LeaseExpiresAt = nil
		row.LastError = lastError
		result = HarnessSandboxProvisionFailureResult{
			Outcome:   HarnessSandboxProvisionOutcomeFailed,
			Provision: row.provision(),
		}
		return nil
	})
	return result, err
}

func (d *DB) RecoverExpiredHarnessSandboxProvisions(
	ctx context.Context,
	limit int,
	retryDelay time.Duration,
	minRemainingBudget time.Duration,
) ([]HarnessSandboxProvisionRecovery, error) {
	candidates, err := NewHarnessSandboxProvisionMapper(d.mapperDB).ListExpiredRunning(ctx, limit)
	if err != nil {
		return nil, err
	}
	recoveries := make([]HarnessSandboxProvisionRecovery, 0, len(candidates))
	for _, candidate := range candidates {
		recovery, err := d.recoverSingleExpiredSandboxProvision(ctx, candidate, retryDelay, minRemainingBudget)
		if err != nil {
			return recoveries, err
		}
		if recovery.Outcome != HarnessSandboxProvisionOutcomeIgnored || recovery.StaleProviderID != "" {
			recoveries = append(recoveries, recovery)
		}
	}
	return recoveries, nil
}

func (d *DB) recoverSingleExpiredSandboxProvision(
	ctx context.Context,
	candidate harnessSandboxProvisionRow,
	retryDelay time.Duration,
	minRemainingBudget time.Duration,
) (HarnessSandboxProvisionRecovery, error) {
	const leaseExpiredMessage = "sandbox provisioning worker lease expired"
	var recovery HarnessSandboxProvisionRecovery
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessSandboxProvisionMapper(executor)
		_, _, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, mapper, candidate.SessionUUID, candidate.CodeSessionUUID)
		if err != nil {
			return err
		}
		row, found, err := mapper.LockByUUID(ctx, candidate.UUID)
		if err != nil || !found {
			recovery = HarnessSandboxProvisionRecovery{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return err
		}
		now := time.Now().UTC()
		if row.State != HarnessSandboxProvisionRunning || row.Attempt != candidate.Attempt || row.LeaseExpiresAt == nil || row.LeaseExpiresAt.After(now) {
			recovery = HarnessSandboxProvisionRecovery{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return nil
		}
		finish := func(outcome HarnessSandboxProvisionFailureOutcome) error {
			recovery.Outcome = outcome
			recovery.Provision = row.provision()
			if row.SandboxUUID == nil {
				return nil
			}
			sandboxes := NewEnvironmentSandboxMapper(executor)
			sandbox, ok, err := sandboxes.FindByUUID(ctx, row.WorkspaceUUID, *row.SandboxUUID)
			if err != nil || !ok || sandbox.State != "creating" || !matchesProvisionSandbox(sandbox, row) {
				return err
			}
			n, err := sandboxes.RetireCreatingByUUID(ctx, row.WorkspaceUUID, sandbox.UUID, leaseExpiredMessage, now)
			if err == nil && n == 1 && sandbox.ProviderSandboxID != nil {
				recovery.StaleProviderID = *sandbox.ProviderSandboxID
			}
			return err
		}
		if !active {
			if _, err := mapper.CancelByUUID(ctx, row.UUID, row.Generation); err != nil {
				return err
			}
			return finish(HarnessSandboxProvisionOutcomeIgnored)
		}
		if row.Attempt+1 < row.MaxAttempts && now.Add(retryDelay+minRemainingBudget).Before(row.DeadlineAt) {
			nextRetry := now.Add(retryDelay)
			rows, err := mapper.RecoverExpiredToRetry(ctx, row.UUID, row.Generation, row.Attempt, nextRetry, leaseExpiredMessage)
			if err != nil {
				return err
			}
			if rows != 1 {
				recovery = HarnessSandboxProvisionRecovery{Outcome: HarnessSandboxProvisionOutcomeIgnored}
				return nil
			}
			row.State = HarnessSandboxProvisionQueued
			row.Attempt++
			row.WorkerUUID = nil
			row.LeaseExpiresAt = nil
			row.PublishedAt = nil
			row.NextRetryAt = nextRetry
			row.LastError = leaseExpiredMessage
			return finish(HarnessSandboxProvisionOutcomeRetryScheduled)
		}
		rows, err := mapper.RecoverExpiredToFailed(ctx, row.UUID, row.Generation, row.Attempt, leaseExpiredMessage)
		if err != nil {
			return err
		}
		if rows != 1 {
			recovery = HarnessSandboxProvisionRecovery{Outcome: HarnessSandboxProvisionOutcomeIgnored}
			return nil
		}
		row.State = HarnessSandboxProvisionFailed
		row.WorkerUUID = nil
		row.LeaseExpiresAt = nil
		row.LastError = leaseExpiredMessage
		return finish(HarnessSandboxProvisionOutcomeFailed)
	})
	return recovery, err
}

func (d *DB) ReleaseReadyWaitingSandboxTools(ctx context.Context, limit int) (int64, error) {
	return NewHarnessSandboxProvisionMapper(d.mapperDB).ReleaseReadyWaitingTools(ctx, limit)
}

func (d *DB) ListFailedWaitingSandboxToolsForGeneration(ctx context.Context, sessionUUID string, generation int64, limit int) ([]HarnessFailedWaitingSandboxTool, error) {
	rows, err := NewHarnessSandboxProvisionMapper(d.mapperDB).ListFailedWaitingToolsForGeneration(ctx, sessionUUID, generation, limit)
	if err != nil {
		return nil, err
	}
	items := make([]HarnessFailedWaitingSandboxTool, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item())
	}
	return items, nil
}

func (d *DB) ListFailedWaitingSandboxTools(ctx context.Context, limit int) ([]HarnessFailedWaitingSandboxTool, error) {
	rows, err := NewHarnessSandboxProvisionMapper(d.mapperDB).ListFailedWaitingTools(ctx, limit)
	if err != nil {
		return nil, err
	}
	items := make([]HarnessFailedWaitingSandboxTool, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item())
	}
	return items, nil
}
