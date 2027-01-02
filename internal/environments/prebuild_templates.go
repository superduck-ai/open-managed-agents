package environments

import (
	"context"
	"time"

	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/yourbatis"
)

func prebuildSuperseded(env db.Environment, found bool, jobID int64) bool {
	return !found || env.DeletedAt != nil || env.ArchivedAt != nil || env.BuildJobID == nil || *env.BuildJobID != jobID
}

func checkpointLedgerTransition(env db.Environment, found bool, task prebuildTask) (string, string) {
	switch {
	case !found || env.DeletedAt != nil:
		return db.PrebuildTemplatePendingDelete, "environment_deleted"
	case env.ArchivedAt != nil:
		return db.PrebuildTemplatePendingDelete, "environment_archived"
	case env.BuildJobID == nil || *env.BuildJobID != task.job.ID:
		return db.PrebuildTemplatePendingDelete, "build_superseded"
	case task.output.CancelRequested:
		return db.PrebuildTemplatePendingDelete, "build_cancelled"
	case task.output.TemplateID != "":
		return db.PrebuildTemplateActive, ""
	case task.failed:
		return db.PrebuildTemplatePendingDelete, "build_failed"
	case task.output.OutcomeUncertain:
		return db.PrebuildTemplatePendingDelete, "build_uncertain"
	default:
		return db.PrebuildTemplateBuilding, ""
	}
}

func (svc *Prebuilds) recordCheckpointTemplate(ctx context.Context, tx *yourbatis.Tx, env db.Environment, found bool, task prebuildTask) error {
	if task.retiredTemplateRef != "" {
		if err := svc.recordRetiredTemplate(ctx, tx, env, found, task.job, task.retiredTemplateRef); err != nil {
			return err
		}
	}
	templateID, remoteJobID := svc.templates.TemplateID(task.output.TemplateJobRef)
	if templateID == "" {
		return nil
	}
	if !found {
		svc.logger.ErrorContext(ctx, "environment prebuild template owner missing",
			"job_id", task.job.ID, "template_id", templateID,
			"environment_id", task.job.Args.EnvironmentUUID, "workspace_id", task.job.Args.WorkspaceUUID)
		return nil
	}
	now := time.Now().UTC()
	jobID := task.job.ID
	record := db.PrebuildTemplateRecord{
		OrganizationUUID: env.OrganizationUUID, WorkspaceUUID: env.WorkspaceUUID, EnvironmentUUID: env.UUID,
		BuildJobID: &jobID, APIURL: svc.apiURL, TemplateID: templateID, RemoteJobID: remoteJobID,
	}
	state, reason := checkpointLedgerTransition(env, found, task)
	switch state {
	case db.PrebuildTemplateActive:
		if err := svc.db.UpsertActivePrebuildTemplateTx(ctx, tx, record, now); err != nil {
			return err
		}
		return svc.releaseResolvedTemplate(ctx, tx, env, templateID, "superseded", now)
	case db.PrebuildTemplatePendingDelete:
		return svc.db.UpsertPendingDeletePrebuildTemplateTx(ctx, tx, record, reason, now)
	default:
		return svc.db.UpsertBuildingPrebuildTemplateTx(ctx, tx, record, now)
	}
}

func (svc *Prebuilds) recordRetiredTemplate(
	ctx context.Context,
	tx *yourbatis.Tx,
	env db.Environment,
	found bool,
	job *river.Job[prebuildJobArgs],
	ref buildJobRef,
) error {
	templateID, remoteJobID := svc.templates.TemplateID(ref)
	if templateID == "" || !found {
		return nil
	}
	now := time.Now().UTC()
	jobID := job.ID
	record := db.PrebuildTemplateRecord{
		OrganizationUUID: env.OrganizationUUID, WorkspaceUUID: env.WorkspaceUUID, EnvironmentUUID: env.UUID,
		BuildJobID: &jobID, APIURL: svc.apiURL, TemplateID: templateID, RemoteJobID: remoteJobID,
	}
	return svc.db.UpsertPendingDeletePrebuildTemplateTx(ctx, tx, record, "distribution_retry", now)
}

func (svc *Prebuilds) releaseResolvedTemplate(ctx context.Context, tx *yourbatis.Tx, previous db.Environment, keepTemplateID, reason string, now time.Time) error {
	if err := svc.db.MarkEnvironmentPrebuildTemplatesPendingDeleteTx(ctx, tx, previous.WorkspaceUUID, previous.UUID, keepTemplateID, nil, reason, now); err != nil {
		return err
	}
	if previous.ResolvedBuildJobID == nil || previous.ResolvedTemplate == "" || previous.ResolvedTemplate == keepTemplateID {
		return nil
	}
	return svc.db.UpsertPendingDeletePrebuildTemplateTx(ctx, tx, db.PrebuildTemplateRecord{
		OrganizationUUID: previous.OrganizationUUID, WorkspaceUUID: previous.WorkspaceUUID, EnvironmentUUID: previous.UUID,
		BuildJobID: previous.ResolvedBuildJobID, TemplateID: previous.ResolvedTemplate,
	}, reason, now)
}

func (svc *Prebuilds) releaseSupersededBuild(ctx context.Context, tx *yourbatis.Tx, current db.Environment, previousBuildJobID *int64, now time.Time) error {
	if previousBuildJobID == nil || (current.BuildJobID != nil && *current.BuildJobID == *previousBuildJobID) {
		return nil
	}
	return svc.db.MarkEnvironmentPrebuildTemplatesPendingDeleteTx(ctx, tx, current.WorkspaceUUID, current.UUID, "", previousBuildJobID, "build_superseded", now)
}

func (svc *Prebuilds) releaseReplacedTemplates(ctx context.Context, tx *yourbatis.Tx, current, next db.Environment) error {
	if svc == nil || svc.db == nil {
		return nil
	}
	now := time.Now().UTC()
	if err := svc.releaseSupersededBuild(ctx, tx, next, current.BuildJobID, now); err != nil {
		return err
	}
	previous := withLegacyResolution(current)
	if previous.ResolvedBuildJobID == nil || previous.ResolvedTemplate == "" ||
		(next.ResolvedBuildJobID != nil && next.ResolvedTemplate == previous.ResolvedTemplate) {
		return nil
	}
	return svc.releaseResolvedTemplate(ctx, tx, previous, next.ResolvedTemplate, "spec_unbound", now)
}
