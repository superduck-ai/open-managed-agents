package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper EnvironmentPrebuildTemplateMapper -sql ./environment_prebuild_template_mapper.xml -out ./environment_prebuild_template_mapper.sqlmap.gen.go -dialect postgres

type environmentPrebuildTemplateRow struct {
	UUID               string     `db:"uuid"`
	OrganizationUUID   string     `db:"organization_uuid"`
	WorkspaceUUID      string     `db:"workspace_uuid"`
	EnvironmentUUID    string     `db:"environment_uuid"`
	BuildJobID         *int64     `db:"build_job_id"`
	APIURL             string     `db:"api_url"`
	TemplateID         string     `db:"template_id"`
	State              string     `db:"state"`
	UnreferencedReason string     `db:"unreferenced_reason"`
	UnreferencedAt     *time.Time `db:"unreferenced_at"`
	NextAttemptAt      *time.Time `db:"next_attempt_at"`
	AttemptCount       int        `db:"attempt_count"`
	CreatedAt          time.Time  `db:"created_at"`
}

type environmentPrebuildTemplateBacklogRow struct {
	UntrackedCount        int64 `db:"untracked_count"`
	OrphanedActiveCount   int64 `db:"orphaned_active_count"`
	OrphanedBuildingCount int64 `db:"orphaned_building_count"`
}

type environmentPrebuildTemplateAgedRow struct {
	AgedCount    int64      `db:"aged_count"`
	OldestAgedAt *time.Time `db:"oldest_aged_at"`
}

type environmentPrebuildTemplateWriteParams struct {
	OrganizationUUID string
	WorkspaceUUID    string
	EnvironmentUUID  string
	BuildJobID       *int64
	APIURL           string
	TemplateID       string
	RemoteJobID      string
	Reason           string
	Now              time.Time
}

type environmentPrebuildTemplateMarkParams struct {
	WorkspaceUUID     string
	EnvironmentUUID   string
	ExcludeTemplateID string
	BuildJobID        *int64
	Reason            string
	Now               time.Time
}

type environmentPrebuildTemplateDueParams struct {
	EligibleAPIURLs []string
	DryRun          bool
	Cutoff          time.Time
	Now             time.Time
	After           string
	Limit           int
}

type environmentPrebuildTemplateClaimParams struct {
	WorkspaceUUID   string
	TemplateUUID    string
	EligibleAPIURLs []string
	APIURL          string
	Cutoff          time.Time
	Now             time.Time
	LeaseUntil      time.Time
}

type environmentPrebuildTemplateOutcomeParams struct {
	WorkspaceUUID string
	TemplateUUID  string
	AttemptCount  int
	State         string
	NextAttemptAt *time.Time
	DeletedAt     *time.Time
	HTTPStatus    *int
	LastError     string
	Now           time.Time
}

type EnvironmentPrebuildTemplateMapper interface {
	UpsertBuilding(ctx context.Context, params environmentPrebuildTemplateWriteParams) error
	UpsertActive(ctx context.Context, params environmentPrebuildTemplateWriteParams) error
	UpsertPendingDelete(ctx context.Context, params environmentPrebuildTemplateWriteParams) error
	MarkPendingDeleteForEnvironment(ctx context.Context, params environmentPrebuildTemplateMarkParams) (int64, error)
	AdoptUntracked(ctx context.Context, now time.Time) (int64, error)
	ReconcileOrphanedActive(ctx context.Context, limit int, now time.Time) (int64, error)
	ReconcileOrphanedBuilding(ctx context.Context, limit int, now time.Time) (int64, error)
	ListStaleBuilding(ctx context.Context, createdBefore time.Time, limit int) ([]environmentPrebuildTemplateRow, error)
	MarkBuildingOrphaned(ctx context.Context, workspaceUUID, templateUUID string, now time.Time) (int64, error)
	ListDue(ctx context.Context, params environmentPrebuildTemplateDueParams) ([]environmentPrebuildTemplateRow, error)
	CountBacklog(ctx context.Context) (environmentPrebuildTemplateBacklogRow, error)
	CountAgedPending(ctx context.Context, eligibleAPIURLs []string, agedBefore time.Time) (environmentPrebuildTemplateAgedRow, error)
	FindByUUID(ctx context.Context, workspaceUUID, templateUUID string) (environmentPrebuildTemplateRow, bool, error)
	LockByUUID(ctx context.Context, workspaceUUID, templateUUID string) (environmentPrebuildTemplateRow, bool, error)
	ExistsBlockingSandbox(ctx context.Context, templateID string, creatingAfter time.Time) (bool, error)
	RestoreActive(ctx context.Context, workspaceUUID, templateUUID string, now time.Time) (int64, error)
	DeferPending(ctx context.Context, workspaceUUID, templateUUID string, nextAttemptAt, now time.Time) (int64, error)
	MarkFailed(ctx context.Context, workspaceUUID, templateUUID, lastError string, now time.Time) (int64, error)
	ClaimDeleting(ctx context.Context, params environmentPrebuildTemplateClaimParams) (int64, error)
	FinishDeleting(ctx context.Context, params environmentPrebuildTemplateOutcomeParams) (int64, error)
}
