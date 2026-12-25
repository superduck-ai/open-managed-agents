package db

import (
	"context"
	"slices"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	PrebuildTemplateBuilding      = "building"
	PrebuildTemplateActive        = "active"
	PrebuildTemplatePendingDelete = "pending_delete"
	PrebuildTemplateDeleting      = "deleting"
	PrebuildTemplateDeleted       = "deleted"
	PrebuildTemplateFailed        = "failed"
)

type PrebuildTemplateRecord struct {
	OrganizationUUID string
	WorkspaceUUID    string
	EnvironmentUUID  string
	BuildJobID       *int64
	APIURL           string
	TemplateID       string
	RemoteJobID      string
}

type PrebuildTemplate struct {
	UUID               string
	OrganizationUUID   string
	WorkspaceUUID      string
	EnvironmentUUID    string
	BuildJobID         *int64
	APIURL             string
	TemplateID         string
	State              string
	UnreferencedReason string
	UnreferencedAt     *time.Time
	NextAttemptAt      *time.Time
	AttemptCount       int
	CreatedAt          time.Time
}

type PrebuildTemplateBacklog struct {
	Untracked        int64
	OrphanedActive   int64
	OrphanedBuilding int64
}

type PrebuildTemplateAgedBacklog struct {
	Count        int64
	OldestAgedAt *time.Time
}

type PrebuildTemplateReconciliation struct {
	Adopted          int64
	OrphanedActive   int64
	OrphanedBuilding int64
}

type PrebuildTemplateDueQuery struct {
	EligibleAPIURLs []string
	DryRun          bool
	Cutoff          time.Time
	Now             time.Time
	After           string
	Limit           int
}

type TemplateReclamationRequest struct {
	WorkspaceUUID   string
	TemplateUUID    string
	EligibleAPIURLs []string
	APIURL          string
	Cutoff          time.Time
	Now             time.Time
	LeaseUntil      time.Time
	FenceUntil      time.Time
	CreatingAfter   time.Time
	Deletable       func(templateID string) bool
}

type TemplateReclamationOutcome string

const (
	TemplateReclamationClaimed                 TemplateReclamationOutcome = "claimed"
	TemplateReclamationMissing                 TemplateReclamationOutcome = "missing"
	TemplateReclamationNotDue                  TemplateReclamationOutcome = "not_due"
	TemplateReclamationProtected               TemplateReclamationOutcome = "protected"
	TemplateReclamationStillReferenced         TemplateReclamationOutcome = "still_referenced"
	TemplateReclamationCrossWorkspaceReference TemplateReclamationOutcome = "cross_workspace_reference"
	TemplateReclamationArchivedUnbound         TemplateReclamationOutcome = "archived_unbind_fence"
	TemplateReclamationBlockingSandbox         TemplateReclamationOutcome = "blocking_sandbox"
)

type TemplateReclamation struct {
	Outcome  TemplateReclamationOutcome
	Template PrebuildTemplate
}

type TemplateReclamationResult struct {
	State         string
	NextAttemptAt *time.Time
	HTTPStatus    *int
	LastError     string
	Now           time.Time
}

func (r environmentPrebuildTemplateRow) template() PrebuildTemplate {
	return PrebuildTemplate{
		UUID: r.UUID, OrganizationUUID: r.OrganizationUUID, WorkspaceUUID: r.WorkspaceUUID,
		EnvironmentUUID: r.EnvironmentUUID, BuildJobID: r.BuildJobID, APIURL: r.APIURL, TemplateID: r.TemplateID,
		State: r.State, UnreferencedReason: r.UnreferencedReason, UnreferencedAt: r.UnreferencedAt,
		NextAttemptAt: r.NextAttemptAt, AttemptCount: r.AttemptCount, CreatedAt: r.CreatedAt,
	}
}

func prebuildTemplates(rows []environmentPrebuildTemplateRow) []PrebuildTemplate {
	templates := make([]PrebuildTemplate, 0, len(rows))
	for _, row := range rows {
		templates = append(templates, row.template())
	}
	return templates
}

func prebuildTemplateWriteParams(record PrebuildTemplateRecord, reason string, now time.Time) environmentPrebuildTemplateWriteParams {
	return environmentPrebuildTemplateWriteParams{
		OrganizationUUID: record.OrganizationUUID, WorkspaceUUID: record.WorkspaceUUID,
		EnvironmentUUID: record.EnvironmentUUID, BuildJobID: record.BuildJobID, APIURL: record.APIURL,
		TemplateID: record.TemplateID, RemoteJobID: record.RemoteJobID, Reason: reason, Now: now,
	}
}

func (d *DB) UpsertBuildingPrebuildTemplateTx(ctx context.Context, tx *yourbatis.Tx, record PrebuildTemplateRecord, now time.Time) error {
	return NewEnvironmentPrebuildTemplateMapper(tx).UpsertBuilding(ctx, prebuildTemplateWriteParams(record, "", now))
}

func (d *DB) UpsertActivePrebuildTemplateTx(ctx context.Context, tx *yourbatis.Tx, record PrebuildTemplateRecord, now time.Time) error {
	return NewEnvironmentPrebuildTemplateMapper(tx).UpsertActive(ctx, prebuildTemplateWriteParams(record, "", now))
}

func (d *DB) UpsertPendingDeletePrebuildTemplateTx(ctx context.Context, tx *yourbatis.Tx, record PrebuildTemplateRecord, reason string, now time.Time) error {
	return NewEnvironmentPrebuildTemplateMapper(tx).UpsertPendingDelete(ctx, prebuildTemplateWriteParams(record, reason, now))
}

func (d *DB) MarkEnvironmentPrebuildTemplatesPendingDeleteTx(ctx context.Context, tx *yourbatis.Tx, workspaceUUID, environmentUUID, excludeTemplateID string, buildJobID *int64, reason string, now time.Time) error {
	return markEnvironmentPrebuildTemplates(ctx, tx, workspaceUUID, environmentUUID, excludeTemplateID, buildJobID, reason, now)
}

func markEnvironmentPrebuildTemplates(ctx context.Context, executor yourbatis.Executor, workspaceUUID, environmentUUID, excludeTemplateID string, buildJobID *int64, reason string, now time.Time) error {
	_, err := NewEnvironmentPrebuildTemplateMapper(executor).MarkPendingDeleteForEnvironment(ctx, environmentPrebuildTemplateMarkParams{
		WorkspaceUUID: workspaceUUID, EnvironmentUUID: environmentUUID, ExcludeTemplateID: excludeTemplateID,
		BuildJobID: buildJobID, Reason: reason, Now: now,
	})
	return err
}

func (d *DB) ReconcilePrebuildTemplates(ctx context.Context, limit int, now time.Time) (PrebuildTemplateReconciliation, error) {
	mapper := NewEnvironmentPrebuildTemplateMapper(d.mapperDB)
	var result PrebuildTemplateReconciliation
	var err error
	if result.Adopted, err = mapper.AdoptUntracked(ctx, now); err != nil {
		return result, err
	}
	if result.OrphanedActive, err = mapper.ReconcileOrphanedActive(ctx, limit, now); err != nil {
		return result, err
	}
	result.OrphanedBuilding, err = mapper.ReconcileOrphanedBuilding(ctx, limit, now)
	return result, err
}

func (d *DB) CountPrebuildTemplateBacklog(ctx context.Context) (PrebuildTemplateBacklog, error) {
	row, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).CountBacklog(ctx)
	return PrebuildTemplateBacklog{
		Untracked: row.UntrackedCount, OrphanedActive: row.OrphanedActiveCount, OrphanedBuilding: row.OrphanedBuildingCount,
	}, err
}

func (d *DB) CountAgedPendingPrebuildTemplates(ctx context.Context, eligibleAPIURLs []string, agedBefore time.Time) (PrebuildTemplateAgedBacklog, error) {
	if len(eligibleAPIURLs) == 0 {
		return PrebuildTemplateAgedBacklog{}, nil
	}
	row, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).CountAgedPending(ctx, eligibleAPIURLs, agedBefore)
	return PrebuildTemplateAgedBacklog{Count: row.AgedCount, OldestAgedAt: row.OldestAgedAt}, err
}

func (d *DB) ListStaleBuildingPrebuildTemplates(ctx context.Context, createdBefore time.Time, limit int) ([]PrebuildTemplate, error) {
	rows, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).ListStaleBuilding(ctx, createdBefore, limit)
	return prebuildTemplates(rows), err
}

func (d *DB) MarkStaleBuildingPrebuildTemplateOrphaned(ctx context.Context, template PrebuildTemplate, now time.Time) (bool, error) {
	rows, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).MarkBuildingOrphaned(ctx, template.WorkspaceUUID, template.UUID, now)
	return rows == 1, err
}

func (d *DB) ListDuePrebuildTemplates(ctx context.Context, query PrebuildTemplateDueQuery) ([]PrebuildTemplate, error) {
	if !query.DryRun && len(query.EligibleAPIURLs) == 0 {
		return nil, nil
	}
	rows, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).ListDue(ctx, environmentPrebuildTemplateDueParams{
		EligibleAPIURLs: query.EligibleAPIURLs, DryRun: query.DryRun, Cutoff: query.Cutoff, Now: query.Now,
		After: query.After, Limit: query.Limit,
	})
	return prebuildTemplates(rows), err
}

func (r TemplateReclamationRequest) due(template PrebuildTemplate) bool {
	if len(r.EligibleAPIURLs) == 0 || !slices.Contains(r.EligibleAPIURLs, template.APIURL) {
		return false
	}
	switch template.State {
	case PrebuildTemplatePendingDelete:
		return template.UnreferencedAt != nil && !template.UnreferencedAt.After(r.Cutoff) &&
			(template.NextAttemptAt == nil || !template.NextAttemptAt.After(r.Now))
	case PrebuildTemplateDeleting:
		return template.NextAttemptAt != nil && !template.NextAttemptAt.After(r.Now)
	default:
		return false
	}
}

func (d *DB) BeginTemplateReclamation(ctx context.Context, request TemplateReclamationRequest) (TemplateReclamation, error) {
	var result TemplateReclamation
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		result, err = beginTemplateReclamation(ctx, executor, request)
		return err
	})
	return result, err
}

func beginTemplateReclamation(ctx context.Context, executor yourbatis.Executor, request TemplateReclamationRequest) (TemplateReclamation, error) {
	templates := NewEnvironmentPrebuildTemplateMapper(executor)
	environments := NewEnvironmentMapper(executor)
	current, found, err := templates.FindByUUID(ctx, request.WorkspaceUUID, request.TemplateUUID)
	if err != nil || !found {
		return TemplateReclamation{Outcome: TemplateReclamationMissing}, err
	}
	referencing, err := environments.LockByUUIDOrResolvedTemplate(ctx, request.WorkspaceUUID, current.EnvironmentUUID, current.TemplateID)
	if err != nil {
		return TemplateReclamation{}, err
	}
	locked, found, err := templates.LockByUUID(ctx, request.WorkspaceUUID, request.TemplateUUID)
	if err != nil || !found {
		return TemplateReclamation{Outcome: TemplateReclamationMissing}, err
	}
	template := locked.template()
	result := TemplateReclamation{Template: template}
	if !request.due(template) {
		result.Outcome = TemplateReclamationNotDue
		return result, nil
	}
	if !request.Deletable(template.TemplateID) {
		result.Outcome = TemplateReclamationProtected
		_, err = templates.MarkFailed(ctx, template.WorkspaceUUID, template.UUID, "protected or invalid template id", request.Now)
		return result, err
	}
	result.Outcome, err = guardTemplateReclamation(ctx, executor, request, template, referencing)
	if err == nil && result.Outcome == TemplateReclamationClaimed {
		result.Template.State, result.Template.APIURL = PrebuildTemplateDeleting, request.APIURL
		result.Template.AttemptCount++
		result.Template.NextAttemptAt = &request.LeaseUntil
	}
	return result, err
}

func guardTemplateReclamation(ctx context.Context, executor yourbatis.Executor, request TemplateReclamationRequest, template PrebuildTemplate, referencing []environmentMapperRow) (TemplateReclamationOutcome, error) {
	templates := NewEnvironmentPrebuildTemplateMapper(executor)
	environments := NewEnvironmentMapper(executor)
	if outcome, referenced, err := activeTemplateReference(ctx, environments, template, referencing); err != nil || referenced {
		if err == nil {
			_, err = templates.RestoreActive(ctx, template.WorkspaceUUID, template.UUID, request.Now)
		}
		return outcome, err
	}
	if archivedTemplateReference(template, referencing) {
		if _, err := environments.ClearArchivedTemplateRef(ctx, template.WorkspaceUUID, template.TemplateID); err != nil {
			return "", err
		}
		_, err := templates.DeferPending(ctx, template.WorkspaceUUID, template.UUID, request.FenceUntil, request.Now)
		return TemplateReclamationArchivedUnbound, err
	}
	blocking, err := templates.ExistsBlockingSandbox(ctx, template.TemplateID, request.CreatingAfter)
	if err != nil {
		return "", err
	}
	if blocking {
		_, err = templates.DeferPending(ctx, template.WorkspaceUUID, template.UUID, request.FenceUntil, request.Now)
		return TemplateReclamationBlockingSandbox, err
	}
	rows, err := templates.ClaimDeleting(ctx, environmentPrebuildTemplateClaimParams{
		WorkspaceUUID: template.WorkspaceUUID, TemplateUUID: template.UUID, EligibleAPIURLs: request.EligibleAPIURLs,
		APIURL: request.APIURL, Cutoff: request.Cutoff, Now: request.Now, LeaseUntil: request.LeaseUntil,
	})
	if err != nil || rows != 1 {
		return TemplateReclamationNotDue, err
	}
	return TemplateReclamationClaimed, nil
}

func activeTemplateReference(ctx context.Context, environments EnvironmentMapper, template PrebuildTemplate, referencing []environmentMapperRow) (TemplateReclamationOutcome, bool, error) {
	for _, row := range referencing {
		if row.ResolvedTemplate == template.TemplateID && row.ArchivedAt == nil && row.DeletedAt == nil {
			return TemplateReclamationStillReferenced, true, nil
		}
	}
	referenced, err := environments.ExistsActiveByResolvedTemplate(ctx, template.TemplateID)
	return TemplateReclamationCrossWorkspaceReference, referenced, err
}

func archivedTemplateReference(template PrebuildTemplate, referencing []environmentMapperRow) bool {
	for _, row := range referencing {
		if row.ResolvedTemplate == template.TemplateID && row.ArchivedAt != nil && row.DeletedAt == nil {
			return true
		}
	}
	return false
}

func (d *DB) FinishTemplateReclamation(ctx context.Context, claimed PrebuildTemplate, result TemplateReclamationResult) (bool, error) {
	var deletedAt *time.Time
	if result.State == PrebuildTemplateDeleted {
		deletedAt = &result.Now
	}
	rows, err := NewEnvironmentPrebuildTemplateMapper(d.mapperDB).FinishDeleting(ctx, environmentPrebuildTemplateOutcomeParams{
		WorkspaceUUID: claimed.WorkspaceUUID, TemplateUUID: claimed.UUID, AttemptCount: claimed.AttemptCount,
		State: result.State, NextAttemptAt: result.NextAttemptAt, DeletedAt: deletedAt,
		HTTPStatus: result.HTTPStatus, LastError: result.LastError, Now: result.Now,
	})
	return rows == 1, err
}
