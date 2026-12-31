package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper PlatformAuthUserMapper -sql ./platform_auth_user_mapper.xml -out ./platform_auth_user_mapper.sqlmap.gen.go -dialect postgres

type platformAuthUserContextRow struct {
	UserExternalID string `db:"user_external_id"`
	OrgUUID        string `db:"org_uuid"`
}

type platformSessionIdentityRow struct {
	VerifiedEmail        string `db:"verified_email"`
	HomeOrganizationUUID string `db:"home_organization_uuid"`
	OrganizationUUID     string `db:"organization_uuid"`
	WorkspaceUUID        string `db:"workspace_uuid"`
	WorkspaceExternalID  string `db:"workspace_external_id"`
	UserUUID             string `db:"user_uuid"`
	UserExternalID       string `db:"user_external_id"`
}

type platformRequestAuthQueryParams struct {
	OrganizationUUID string
	AccountUUID      *string
	Email            string
	WorkspaceRef     string
	WorkspaceUUID    *string
}

type platformRequestAuthRow struct {
	IsPlatformAdmin           bool       `db:"is_platform_admin"`
	OrganizationUUID          *string    `db:"organization_uuid"`
	UserUUID                  *string    `db:"user_uuid"`
	UserExternalID            *string    `db:"user_external_id"`
	UserRole                  *string    `db:"user_role"`
	WorkspaceMatchCount       int        `db:"workspace_match_count"`
	WorkspaceUUID             *string    `db:"workspace_uuid"`
	WorkspaceExternalID       *string    `db:"workspace_external_id"`
	WorkspaceOrganizationUUID *string    `db:"workspace_organization_uuid"`
	WorkspaceIsDefault        *bool      `db:"workspace_is_default"`
	WorkspaceArchivedAt       *time.Time `db:"workspace_archived_at"`
	ExplicitWorkspaceRole     *string    `db:"explicit_workspace_role"`
}

type insertPlatformAuthUserParams struct {
	UUID             string
	ExternalID       string
	OrganizationUUID string
	Email            string
	Name             string
	Role             string
}

type PlatformAuthUserMapper interface {
	FindActiveByEmail(ctx context.Context, organizationUUID, email string) (AdminUser, error)
	FindContextByEmail(ctx context.Context, email string) (platformAuthUserContextRow, error)
	UpdateEmptyName(ctx context.Context, userExternalID, defaultName string) error
	Insert(ctx context.Context, params insertPlatformAuthUserParams) (string, error)
	ResolveSessionIdentity(ctx context.Context, organizationUUID, userID string, userUUID *string) (platformSessionIdentityRow, error)
	ResolveRequestAuth(ctx context.Context, params platformRequestAuthQueryParams) (platformRequestAuthRow, error)
}
