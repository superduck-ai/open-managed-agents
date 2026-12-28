package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/samber/lo"
	"github.com/superduck-ai/yourbatis"
)

// MaxScheduledDeploymentsPerOrganization is the org-level ceiling for non-archived
// deployments that still have a schedule.
const MaxScheduledDeploymentsPerOrganization = 1000

type Deployment struct {
	// RuntimeUserUUID is inherited by scheduled sessions, independently of API keys.
	RuntimeUserUUID       string
	UUID                  string
	ExternalID            string
	OrganizationUUID      string
	WorkspaceUUID         string
	CreatedByAPIKeyUUID   string
	EnvironmentUUID       string
	EnvironmentExternalID string
	AgentUUID             string
	AgentExternalID       string
	AgentVersion          int
	AgentSnapshot         json.RawMessage
	Name                  string
	Description           *string
	Metadata              json.RawMessage
	InitialEvents         json.RawMessage
	Resources             json.RawMessage
	ResourceSecrets       json.RawMessage
	VaultIDs              json.RawMessage
	Budget                json.RawMessage
	Schedule              json.RawMessage
	LastRunAt             *time.Time
	Status                string
	PausedReason          json.RawMessage
	CreatedAt             time.Time
	UpdatedAt             time.Time
	ArchivedAt            *time.Time
	DeletedAt             *time.Time
}

type DeploymentRun struct {
	UUID                 string
	ExternalID           string
	OrganizationUUID     string
	WorkspaceUUID        string
	CreatedByAPIKeyUUID  string
	DeploymentUUID       string
	DeploymentExternalID string
	AgentUUID            string
	AgentExternalID      string
	AgentVersion         int
	AgentSnapshot        json.RawMessage
	SessionExternalID    *string
	Error                json.RawMessage
	TriggerType          string
	ScheduledAt          *time.Time
	CreatedAt            time.Time
	DeletedAt            *time.Time
}

type DeploymentPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type DeploymentRunPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListDeploymentsPageParams struct {
	WorkspaceUUID   string
	Limit           int
	Cursor          *DeploymentPageCursor
	IncludeArchived bool
	AgentExternalID string
	Status          string
	CreatedAtGTE    *time.Time
	CreatedAtLTE    *time.Time
}

type ListDeploymentRunsPageParams struct {
	WorkspaceUUID        string
	Limit                int
	Cursor               *DeploymentRunPageCursor
	DeploymentExternalID string
	TriggerType          string
	HasError             *bool
	CreatedAtGT          *time.Time
	CreatedAtGTE         *time.Time
	CreatedAtLT          *time.Time
	CreatedAtLTE         *time.Time
}

type CreateManualDeploymentRunInput struct {
	DeploymentExternalID string
	Session              CreateSessionInput
	Events               []SessionEvent
	Run                  DeploymentRun
	Now                  time.Time
}

type UpdateDeploymentInput struct {
	Deployment       Deployment
	ScheduleProvided bool
}

type DeploymentSchedule struct {
	WorkspaceUUID string
	ExternalID    string
	Schedule      []byte
}

type ApplyScheduledOccurrenceInput struct {
	Deployment        Deployment
	ScheduledAt       time.Time
	Session           *CreateSessionInput
	Events            []SessionEvent
	Run               DeploymentRun
	AutoPauseReason   json.RawMessage
	ArchiveDeployment bool
	Now               time.Time
}

// DeploymentTransaction shares a Yourbatis transaction with deployment schedule writes.
// The callback must not retain, commit, or roll back the transaction.
func (d *DB) DeploymentTransaction(ctx context.Context, fn func(*yourbatis.Tx) error) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return fn(executor.(*yourbatis.Tx))
	})
}

func (d *DB) CreateDeploymentTx(ctx context.Context, tx *yourbatis.Tx, deployment Deployment) (Deployment, error) {
	mapper := NewDeploymentMapper(tx)
	if len(deployment.Schedule) > 0 {
		if err := checkScheduledDeploymentQuota(ctx, mapper, deployment.OrganizationUUID); err != nil {
			return Deployment{}, err
		}
	}
	row, err := mapper.Insert(ctx, deploymentWriteParamsFrom(deployment))
	if err != nil {
		return Deployment{}, err
	}
	return row.deployment(), nil
}

func (d *DB) GetDeployment(ctx context.Context, workspaceUUID string, externalID string) (Deployment, error) {
	mapper := NewDeploymentMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Deployment{}, mapNoRows(err)
	}
	return row.deployment(), nil
}

// UpdateDeploymentTx reports property and schedule changes under the row lock.
func (d *DB) UpdateDeploymentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID string, externalID string, input UpdateDeploymentInput) (Deployment, bool, bool, error) {
	mapper := NewDeploymentMapper(tx)
	current, err := mapper.LockByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Deployment{}, false, false, mapNoRows(err)
	}
	if current.ArchivedAt != nil {
		return Deployment{}, false, false, ErrInvalidState
	}
	next := input.Deployment
	scheduleChanged := input.ScheduleProvided && !sameJSON(current.Schedule, next.Schedule)
	if scheduleChanged && len(current.Schedule) == 0 && len(next.Schedule) > 0 {
		if err := checkScheduledDeploymentQuota(ctx, mapper, current.OrganizationUUID); err != nil {
			return Deployment{}, false, false, err
		}
	}

	if !scheduleChanged && current.Name == next.Name &&
		sameOptionalString(current.Description, next.Description) && sameDeploymentExecution(current.deployment(), next) {
		return current.deployment(), false, false, nil
	}

	params := deploymentWriteParamsFrom(next)
	params.WorkspaceUUID = workspaceUUID
	params.ExternalID = externalID
	params.ScheduleChanged = scheduleChanged
	row, err := mapper.UpdateByExternalID(ctx, params)
	if err != nil {
		return Deployment{}, false, false, mapNoRows(err)
	}
	return row.deployment(), true, scheduleChanged, nil
}

func checkScheduledDeploymentQuota(ctx context.Context, mapper DeploymentMapper, organizationUUID string) error {
	count, err := mapper.CountScheduledByOrganization(ctx, organizationUUID)
	if err != nil {
		return err
	}
	if count >= MaxScheduledDeploymentsPerOrganization {
		return ErrLimitExceeded
	}
	return nil
}

// ArchiveDeploymentTx keeps repeated archives unchanged and re-reads within the transaction.
func (d *DB) ArchiveDeploymentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID string, externalID string) (Deployment, bool, error) {
	mapper := NewDeploymentMapper(tx)
	row, err := mapper.ArchiveByExternalID(ctx, workspaceUUID, externalID)
	if errors.Is(err, sql.ErrNoRows) {
		row, err = mapper.FindByExternalID(ctx, workspaceUUID, externalID)
		return row.deployment(), false, mapNoRows(err)
	}
	if err != nil {
		return Deployment{}, false, mapNoRows(err)
	}
	return row.deployment(), true, nil
}

// PauseDeploymentTx reports a status transition, preserving existing paused-reason updates.
func (d *DB) PauseDeploymentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID string, externalID string, pausedReason json.RawMessage) (Deployment, bool, error) {
	mapper := NewDeploymentMapper(tx)
	current, err := mapper.LockByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Deployment{}, false, mapNoRows(err)
	}
	if current.ArchivedAt != nil {
		return Deployment{}, false, ErrNotFound
	}
	if current.Status == "paused" && sameJSON(current.PausedReason, pausedReason) {
		return current.deployment(), false, nil
	}
	row, err := mapper.PauseByExternalID(ctx, workspaceUUID, externalID, agentJSONArg(pausedReason))
	if err != nil {
		return Deployment{}, false, mapNoRows(err)
	}
	return row.deployment(), current.Status != "paused", nil
}

// UnpauseDeploymentTx reports whether a paused deployment resumed under the row lock.
func (d *DB) UnpauseDeploymentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID string, externalID string) (Deployment, bool, error) {
	mapper := NewDeploymentMapper(tx)
	current, err := mapper.LockByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Deployment{}, false, mapNoRows(err)
	}
	if current.ArchivedAt != nil {
		return Deployment{}, false, ErrNotFound
	}
	if current.Status != "paused" {
		return current.deployment(), false, nil
	}
	row, err := mapper.UnpauseByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Deployment{}, false, mapNoRows(err)
	}
	return row.deployment(), true, nil
}

func (d *DB) ArchiveDeploymentsByRootAgentTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, agentExternalID string) ([]DeploymentSchedule, error) {
	return NewDeploymentMapper(tx).ArchiveByRootAgent(ctx, workspaceUUID, agentExternalID)
}

func (d *DB) ListDeploymentsPage(ctx context.Context, params ListDeploymentsPageParams) ([]Deployment, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewDeploymentMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, deploymentPageParams(params))
	if err != nil {
		return nil, false, err
	}
	deployments := deploymentsFromRows(rows)
	hasMore := len(deployments) > params.Limit
	if hasMore {
		deployments = deployments[:params.Limit]
	}
	return deployments, hasMore, nil
}

func (d *DB) CreateManualDeploymentRun(ctx context.Context, input CreateManualDeploymentRunInput) (DeploymentRun, Session, SessionThread, []SessionEvent, error) {
	var created DeploymentRun
	var session Session
	var thread SessionThread
	var events []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		deploymentMapper := NewDeploymentMapper(executor)
		runMapper := NewDeploymentRunMapper(executor)
		deploymentRow, err := deploymentMapper.LockByExternalID(ctx, input.Session.Session.WorkspaceUUID, input.DeploymentExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		deployment := deploymentRow.deployment()
		if deployment.ArchivedAt != nil {
			return ErrInvalidState
		}

		session, thread, _, _, err = insertSessionTx(ctx, executor, input.Session)
		if err != nil {
			return err
		}
		result, err := insertSessionHistoryTx(ctx, executor, &session, input.Events, d.RuntimeUSDPerHour())
		if err != nil {
			return err
		}
		events = result.Events
		harnessTurnMapper := NewHarnessTurnMapper(executor)
		for _, event := range events {
			if err := enqueueHarnessTurnTx(ctx, harnessTurnMapper, session, event); err != nil {
				return err
			}
		}

		run := deploymentRunFromDeployment(input.Run, deployment)
		run.SessionExternalID = &session.ExternalID
		run.Error = nil
		createdRow, err := runMapper.Insert(ctx, deploymentRunWriteParamsFrom(run))
		if err != nil {
			return err
		}
		if err := updateDeploymentLastRun(ctx, deploymentMapper, deployment.WorkspaceUUID, deployment.ExternalID, input.Now); err != nil {
			return err
		}
		created = createdRow.run()
		return nil
	})
	return created, session, thread, events, err
}

func (d *DB) ApplyScheduledOccurrenceTx(ctx context.Context, tx *yourbatis.Tx, input ApplyScheduledOccurrenceInput) (DeploymentRun, error) {
	deploymentMapper := NewDeploymentMapper(tx)
	row, err := deploymentMapper.LockByExternalID(ctx, input.Deployment.WorkspaceUUID, input.Deployment.ExternalID)
	if err != nil {
		return DeploymentRun{}, mapNoRows(err)
	}
	deployment := row.deployment()
	if deployment.ArchivedAt != nil || deployment.Status != "active" ||
		!sameJSON(deployment.Schedule, input.Deployment.Schedule) ||
		!sameDeploymentExecution(deployment, input.Deployment) {
		return DeploymentRun{}, ErrStaleSchedule
	}
	if input.ArchiveDeployment {
		_, err := deploymentMapper.ArchiveByExternalID(ctx, deployment.WorkspaceUUID, deployment.ExternalID)
		return DeploymentRun{}, err
	}
	if input.Session != nil {
		workspace, err := NewAdminWorkspaceMapper(tx).FindByIdentifier(
			ctx, deployment.OrganizationUUID, "", deployment.WorkspaceUUID,
		)
		if err != nil {
			return DeploymentRun{}, mapNoRows(err)
		}
		if workspace.ArchivedAt != nil {
			return DeploymentRun{}, ErrWorkspaceArchived
		}
	}

	runMapper := NewDeploymentRunMapper(tx)
	run := deploymentRunFromDeployment(input.Run, deployment)
	run.CreatedByAPIKeyUUID = deployment.CreatedByAPIKeyUUID
	run.TriggerType = "schedule"
	run.ScheduledAt = &input.ScheduledAt
	run.CreatedAt = input.Now
	if input.Session != nil {
		session, _, _, _, err := insertSessionTx(ctx, tx, *input.Session)
		if err != nil {
			return DeploymentRun{}, err
		}
		result, err := insertSessionHistoryTx(ctx, tx, &session, input.Events, d.RuntimeUSDPerHour())
		if err != nil {
			return DeploymentRun{}, err
		}
		harnessTurnMapper := NewHarnessTurnMapper(tx)
		for _, event := range result.Events {
			if err := enqueueHarnessTurnTx(ctx, harnessTurnMapper, session, event); err != nil {
				return DeploymentRun{}, err
			}
		}
		run.SessionExternalID = &session.ExternalID
		run.Error = nil
	} else {
		run.SessionExternalID = nil
	}
	created, err := runMapper.Insert(ctx, deploymentRunWriteParamsFrom(run))
	if err != nil {
		if isUniqueViolationOnConstraint(err, "deployment_runs_schedule_occurrence_idx") {
			return DeploymentRun{}, ErrStaleSchedule
		}
		return DeploymentRun{}, err
	}

	if len(input.AutoPauseReason) > 0 {
		_, err = deploymentMapper.PauseAfterScheduledRun(ctx, pauseScheduledDeploymentParams{
			WorkspaceUUID: deployment.WorkspaceUUID, ExternalID: deployment.ExternalID,
			PausedReason: agentJSONArg(input.AutoPauseReason), LastRunAt: input.Now,
		})
	} else {
		_, err = deploymentMapper.UpdateLastRun(
			ctx, deployment.WorkspaceUUID, deployment.ExternalID, input.Now,
		)
	}
	if err != nil {
		return DeploymentRun{}, err
	}
	return created.run(), nil
}

func sameDeploymentExecution(left Deployment, right Deployment) bool {
	return left.AgentUUID == right.AgentUUID &&
		left.AgentExternalID == right.AgentExternalID &&
		left.AgentVersion == right.AgentVersion &&
		sameJSON(left.AgentSnapshot, right.AgentSnapshot) &&
		sameJSON(left.Budget, right.Budget) &&
		left.EnvironmentUUID == right.EnvironmentUUID &&
		left.EnvironmentExternalID == right.EnvironmentExternalID &&
		sameJSON(left.Metadata, right.Metadata) &&
		sameJSON(left.InitialEvents, right.InitialEvents) &&
		sameJSON(left.Resources, right.Resources) &&
		sameJSON(left.ResourceSecrets, right.ResourceSecrets) &&
		sameJSON(left.VaultIDs, right.VaultIDs)
}

func (d *DB) CreateDeploymentRunFailure(ctx context.Context, deployment Deployment, run DeploymentRun) (DeploymentRun, error) {
	var created DeploymentRun
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		created, err = d.createDeploymentRunFailureWithExecutor(ctx, executor, deployment, run, nil)
		return err
	})
	return created, err
}

func (d *DB) CreateDeploymentRunFailureTx(
	ctx context.Context,
	tx *yourbatis.Tx,
	deployment Deployment,
	run DeploymentRun,
	autoPauseReason json.RawMessage,
) (DeploymentRun, error) {
	return d.createDeploymentRunFailureWithExecutor(ctx, tx, deployment, run, autoPauseReason)
}

func (d *DB) createDeploymentRunFailureWithExecutor(
	ctx context.Context,
	executor yourbatis.Executor,
	deployment Deployment,
	run DeploymentRun,
	autoPauseReason json.RawMessage,
) (DeploymentRun, error) {
	runMapper := NewDeploymentRunMapper(executor)
	deploymentMapper := NewDeploymentMapper(executor)
	run = deploymentRunFromDeployment(run, deployment)
	run.SessionExternalID = nil
	createdRow, err := runMapper.Insert(ctx, deploymentRunWriteParamsFrom(run))
	if err != nil {
		return DeploymentRun{}, err
	}
	if len(autoPauseReason) > 0 {
		_, err = deploymentMapper.PauseAfterScheduledRun(ctx, pauseScheduledDeploymentParams{
			WorkspaceUUID: deployment.WorkspaceUUID,
			ExternalID:    deployment.ExternalID,
			PausedReason:  agentJSONArg(autoPauseReason),
			LastRunAt:     run.CreatedAt,
		})
	} else {
		err = updateDeploymentLastRun(ctx, deploymentMapper, deployment.WorkspaceUUID, deployment.ExternalID, run.CreatedAt)
	}
	if err != nil {
		return DeploymentRun{}, err
	}
	return createdRow.run(), nil
}

func (d *DB) GetDeploymentRun(ctx context.Context, workspaceUUID string, externalID string) (DeploymentRun, error) {
	mapper := NewDeploymentRunMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return DeploymentRun{}, mapNoRows(err)
	}
	return row.run(), nil
}

func (d *DB) ListDeploymentRunsPage(ctx context.Context, params ListDeploymentRunsPageParams) ([]DeploymentRun, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewDeploymentRunMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, deploymentRunPageParams(params))
	if err != nil {
		return nil, false, err
	}
	runs := deploymentRunsFromRows(rows)
	hasMore := len(runs) > params.Limit
	if hasMore {
		runs = runs[:params.Limit]
	}
	return runs, hasMore, nil
}

func updateDeploymentLastRun(ctx context.Context, mapper DeploymentMapper, workspaceUUID, externalID string, lastRunAt time.Time) error {
	rowsAffected, err := mapper.UpdateLastRun(ctx, workspaceUUID, externalID, lastRunAt)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func deploymentRunFromDeployment(run DeploymentRun, deployment Deployment) DeploymentRun {
	run.OrganizationUUID = deployment.OrganizationUUID
	run.WorkspaceUUID = deployment.WorkspaceUUID
	run.DeploymentUUID = deployment.UUID
	run.DeploymentExternalID = deployment.ExternalID
	run.AgentUUID = deployment.AgentUUID
	run.AgentExternalID = deployment.AgentExternalID
	run.AgentVersion = deployment.AgentVersion
	run.AgentSnapshot = deployment.AgentSnapshot
	return run
}

func deploymentWriteParamsFrom(deployment Deployment) deploymentWriteParams {
	return deploymentWriteParams{
		UUID: deployment.UUID, ExternalID: deployment.ExternalID,
		OrganizationUUID: deployment.OrganizationUUID, WorkspaceUUID: deployment.WorkspaceUUID,
		RuntimeUserUUID:     nullableString(deployment.RuntimeUserUUID),
		CreatedByAPIKeyUUID: nullableString(deployment.CreatedByAPIKeyUUID), EnvironmentUUID: deployment.EnvironmentUUID,
		EnvironmentExternalID: deployment.EnvironmentExternalID, AgentUUID: deployment.AgentUUID,
		AgentExternalID: deployment.AgentExternalID, AgentVersion: deployment.AgentVersion,
		AgentSnapshot: agentJSONArg(deployment.AgentSnapshot), Name: deployment.Name, Description: deployment.Description,
		Metadata: agentJSONArg(deployment.Metadata), InitialEvents: agentJSONArg(deployment.InitialEvents),
		Resources: agentJSONArg(deployment.Resources), ResourceSecrets: agentJSONArg(deployment.ResourceSecrets),
		VaultIDs: agentJSONArg(deployment.VaultIDs), Budget: agentJSONArg(deployment.Budget), Schedule: agentJSONArg(deployment.Schedule),
		LastRunAt: deployment.LastRunAt, Status: deployment.Status, PausedReason: agentJSONArg(deployment.PausedReason),
		CreatedAt: deployment.CreatedAt, UpdatedAt: deployment.UpdatedAt,
	}
}

func deploymentRunWriteParamsFrom(run DeploymentRun) deploymentRunWriteParams {
	return deploymentRunWriteParams{
		UUID: run.UUID, ExternalID: run.ExternalID, OrganizationUUID: run.OrganizationUUID,
		WorkspaceUUID: run.WorkspaceUUID, CreatedByAPIKeyUUID: nullableString(run.CreatedByAPIKeyUUID),
		DeploymentUUID: run.DeploymentUUID, DeploymentExternalID: run.DeploymentExternalID,
		AgentUUID: run.AgentUUID, AgentExternalID: run.AgentExternalID, AgentVersion: run.AgentVersion,
		AgentSnapshot: agentJSONArg(run.AgentSnapshot), SessionExternalID: run.SessionExternalID,
		Error: agentJSONArg(run.Error), TriggerType: run.TriggerType, ScheduledAt: run.ScheduledAt, CreatedAt: run.CreatedAt,
	}
}

func deploymentPageParams(params ListDeploymentsPageParams) deploymentPageMapperParams {
	return deploymentPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, FetchLimit: params.Limit + 1, Cursor: params.Cursor,
		IncludeArchived: params.IncludeArchived, AgentExternalID: params.AgentExternalID,
		Status: params.Status, CreatedAtGTE: params.CreatedAtGTE, CreatedAtLTE: params.CreatedAtLTE,
	}
}

func deploymentRunPageParams(params ListDeploymentRunsPageParams) deploymentRunPageMapperParams {
	mapperParams := deploymentRunPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, FetchLimit: params.Limit + 1, Cursor: params.Cursor,
		DeploymentExternalID: params.DeploymentExternalID, TriggerType: params.TriggerType,
		CreatedAtGT: params.CreatedAtGT, CreatedAtGTE: params.CreatedAtGTE,
		CreatedAtLT: params.CreatedAtLT, CreatedAtLTE: params.CreatedAtLTE,
	}
	if params.HasError != nil {
		mapperParams.HasErrorFilter = true
		mapperParams.HasError = *params.HasError
	}
	return mapperParams
}

func deploymentsFromRows(rows []deploymentMapperRow) []Deployment {
	return lo.Map(rows, func(row deploymentMapperRow, _ int) Deployment { return row.deployment() })
}

func deploymentRunsFromRows(rows []deploymentRunMapperRow) []DeploymentRun {
	return lo.Map(rows, func(row deploymentRunMapperRow, _ int) DeploymentRun { return row.run() })
}

func (r deploymentMapperRow) deployment() Deployment {
	return Deployment{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, CreatedByAPIKeyUUID: stringFromNullable(r.CreatedByAPIKeyUUID),
		RuntimeUserUUID: stringFromNullable(r.RuntimeUserUUID),
		EnvironmentUUID: r.EnvironmentUUID, EnvironmentExternalID: r.EnvironmentExternalID,
		AgentUUID: r.AgentUUID, AgentExternalID: r.AgentExternalID, AgentVersion: r.AgentVersion,
		AgentSnapshot: bytes.Clone(r.AgentSnapshot), Name: r.Name, Description: r.Description,
		Metadata: bytes.Clone(r.Metadata), InitialEvents: bytes.Clone(r.InitialEvents), Resources: bytes.Clone(r.Resources),
		ResourceSecrets: bytes.Clone(r.ResourceSecrets), VaultIDs: bytes.Clone(r.VaultIDs), Budget: bytes.Clone(r.Budget), Schedule: bytes.Clone(r.Schedule),
		LastRunAt: r.LastRunAt, Status: r.Status, PausedReason: bytes.Clone(r.PausedReason), CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt, ArchivedAt: r.ArchivedAt, DeletedAt: r.DeletedAt,
	}
}

func (r deploymentRunMapperRow) run() DeploymentRun {
	return DeploymentRun{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, CreatedByAPIKeyUUID: stringFromNullable(r.CreatedByAPIKeyUUID),
		DeploymentUUID: r.DeploymentUUID, DeploymentExternalID: r.DeploymentExternalID,
		AgentUUID: r.AgentUUID, AgentExternalID: r.AgentExternalID, AgentVersion: r.AgentVersion,
		AgentSnapshot: bytes.Clone(r.AgentSnapshot), SessionExternalID: r.SessionExternalID,
		Error: bytes.Clone(r.Error), TriggerType: r.TriggerType, ScheduledAt: r.ScheduledAt,
		CreatedAt: r.CreatedAt, DeletedAt: r.DeletedAt,
	}
}
