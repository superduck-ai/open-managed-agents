package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper EnvironmentKeyMapper -sql ./environment_key_mapper.xml -out ./environment_key_mapper.sqlmap.gen.go -dialect postgres

type environmentKeyMapperRow struct {
	UUID                  string     `db:"uuid"`
	ExternalID            string     `db:"external_id"`
	OrganizationUUID      string     `db:"organization_uuid"`
	WorkspaceUUID         string     `db:"workspace_uuid"`
	WorkspaceExternalID   string     `db:"workspace_external_id"`
	EnvironmentUUID       string     `db:"environment_uuid"`
	EnvironmentExternalID string     `db:"environment_external_id"`
	Status                string     `db:"status"`
	CreatedAt             time.Time  `db:"created_at"`
	LastUsedAt            *time.Time `db:"last_used_at"`
}

type environmentKeyUpsertParams struct {
	ExternalID            string
	OrganizationUUID      string
	WorkspaceUUID         string
	EnvironmentUUID       string
	EnvironmentExternalID string
	KeyHash               string
}

type EnvironmentKeyMapper interface {
	Upsert(ctx context.Context, params environmentKeyUpsertParams) error
	FindAndTouchByHash(ctx context.Context, keyHash string) (environmentKeyMapperRow, error)
	ListByEnvironment(ctx context.Context, workspaceUUID, environmentExternalID string) ([]environmentKeyMapperRow, error)
	RevokeByExternalID(ctx context.Context, workspaceUUID, environmentExternalID, externalID string) (int64, error)
}
