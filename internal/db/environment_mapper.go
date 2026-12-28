package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper EnvironmentMapper -sql ./environment_mapper.xml -out ./environment_mapper.sqlmap.gen.go -dialect postgres

type environmentMapperRow struct {
	UUID                string     `db:"uuid"`
	ExternalID          string     `db:"external_id"`
	OrganizationUUID    string     `db:"organization_uuid"`
	WorkspaceUUID       string     `db:"workspace_uuid"`
	CreatedByAPIKeyUUID *string    `db:"created_by_api_key_uuid"`
	Name                string     `db:"name"`
	Description         string     `db:"description"`
	Config              []byte     `db:"config"`
	Metadata            []byte     `db:"metadata"`
	Scope               *string    `db:"scope"`
	Provider            string     `db:"provider"`
	ResolvedTemplate    string     `db:"resolved_template"`
	ResolvedBuildJobID  *int64     `db:"resolved_build_job_id"`
	ResolvedPackages    []byte     `db:"resolved_packages"`
	BuildJobID          *int64     `db:"build_job_id"`
	CreatedAt           time.Time  `db:"created_at"`
	UpdatedAt           time.Time  `db:"updated_at"`
	ArchivedAt          *time.Time `db:"archived_at"`
	DeletedAt           *time.Time `db:"deleted_at"`
}

type environmentWriteParams struct {
	UUID                string
	ExternalID          string
	OrganizationUUID    string
	WorkspaceUUID       string
	CreatedByAPIKeyUUID *string
	Name                string
	Description         string
	Config              []byte
	Metadata            []byte
	Scope               *string
	Provider            string
	ResolvedTemplate    string
	ResolvedBuildJobID  *int64
	ResolvedPackages    []byte
	BuildJobID          *int64
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type environmentPageMapperParams struct {
	WorkspaceUUID   string
	FetchLimit      int
	Cursor          *EnvironmentPageCursor
	IncludeArchived bool
	ArchivedOnly    bool
	Search          string
}

type EnvironmentMapper interface {
	LockByUUID(ctx context.Context, workspaceUUID, environmentUUID string) (environmentMapperRow, bool, error)
	LockByUUIDIncludingDeleted(ctx context.Context, workspaceUUID, environmentUUID string) (environmentMapperRow, bool, error)
	LockByUUIDOrResolvedTemplate(ctx context.Context, workspaceUUID, environmentUUID, templateID string) ([]environmentMapperRow, error)
	ClearArchivedTemplateRef(ctx context.Context, workspaceUUID, templateID string) (int64, error)
	ExistsActiveByResolvedTemplate(ctx context.Context, templateID string) (bool, error)
	ResolvePrebuild(ctx context.Context, workspaceUUID, environmentUUID string, jobID int64, template string, packages []byte) (int64, error)
	Insert(ctx context.Context, params environmentWriteParams) (environmentMapperRow, error)
	FindByExternalID(ctx context.Context, workspaceUUID, externalID string) (environmentMapperRow, error)
	FindByUUID(ctx context.Context, workspaceUUID, environmentUUID string) (environmentMapperRow, error)
	UpdateByExternalID(ctx context.Context, params environmentWriteParams) (environmentMapperRow, error)
	ArchiveByExternalID(ctx context.Context, workspaceUUID, externalID string) (environmentMapperRow, error)
	LockUUIDByExternalID(ctx context.Context, workspaceUUID, externalID string) (string, error)
	SoftDeleteByUUID(ctx context.Context, workspaceUUID, environmentUUID string) (int64, error)
	ListPage(ctx context.Context, params environmentPageMapperParams) ([]environmentMapperRow, error)
}
