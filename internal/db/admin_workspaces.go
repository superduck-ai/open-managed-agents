package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type AdminWorkspace struct {
	IsDefault        bool            `db:"is_default"`
	UUID             string          `db:"uuid"`
	ExternalID       string          `db:"external_id"`
	OrganizationUUID string          `db:"organization_uuid"`
	Name             string          `db:"name"`
	CreatedAt        time.Time       `db:"created_at"`
	UpdatedAt        time.Time       `db:"updated_at"`
	ArchivedAt       *time.Time      `db:"archived_at"`
	CompartmentID    string          `db:"compartment_id"`
	DisplayColor     string          `db:"display_color"`
	DataResidency    json.RawMessage `db:"data_residency"`
	ExternalKeyID    *string         `db:"external_key_id"`
	Tags             json.RawMessage `db:"tags"`
}

type ListAdminWorkspacesParams struct {
	OrganizationUUID string
	IncludeArchived  bool
	AfterID          string
	BeforeID         string
	Limit            int
}

func (d *DB) CreateAdminWorkspace(ctx context.Context, workspace AdminWorkspace) (AdminWorkspace, error) {
	mapper := NewAdminWorkspaceMapper(d.mapperDB)
	created, err := mapper.Insert(ctx, workspaceInsertParams(workspace))
	if isUniqueViolation(err) {
		return AdminWorkspace{}, ErrDuplicate
	}
	return created, err
}

func workspaceInsertParams(workspace AdminWorkspace) insertAdminWorkspaceParams {
	return insertAdminWorkspaceParams{
		UUID:             workspace.UUID,
		ExternalID:       workspace.ExternalID,
		OrganizationUUID: workspace.OrganizationUUID,
		Name:             workspace.Name,
		IsDefault:        workspace.IsDefault,
		CreatedAt:        workspace.CreatedAt,
		CompartmentID:    workspace.CompartmentID,
		DisplayColor:     workspace.DisplayColor,
		DataResidency:    workspace.DataResidency,
		ExternalKeyID:    workspace.ExternalKeyID,
		Tags:             workspace.Tags,
	}
}

func (d *DB) GetAdminWorkspace(ctx context.Context, organizationUUID, externalID string) (AdminWorkspace, error) {
	workspace, err := findAdminWorkspaceByIdentifier(ctx, d.mapperDB, organizationUUID, externalID)
	return workspace, mapNoRows(err)
}

func (d *DB) GetAdminWorkspaceByUUID(ctx context.Context, organizationUUID, workspaceUUID string) (AdminWorkspace, error) {
	workspace, err := NewAdminWorkspaceMapper(d.mapperDB).FindByUUID(ctx, organizationUUID, workspaceUUID)
	return workspace, mapNoRows(err)
}

func findAdminWorkspaceByIdentifier(ctx context.Context, executor yourbatis.Executor, organizationUUID, identifier string) (AdminWorkspace, error) {
	mapper := NewAdminWorkspaceMapper(executor)
	if identifier == "default" {
		primary, primaryErr := mapper.FindDefault(ctx, organizationUUID)
		return mergeUniqueLookup(
			primary,
			primaryErr,
			func() (AdminWorkspace, error) {
				return mapper.FindByExternalID(ctx, organizationUUID, identifier)
			},
			func(a, b AdminWorkspace) bool { return a.UUID == b.UUID },
		)
	}
	if workspaceUUID := tryParseDBUUIDIdentifierString(identifier); workspaceUUID != "" {
		primary, primaryErr := mapper.FindByUUID(ctx, organizationUUID, workspaceUUID)
		return mergeUniqueLookup(
			primary,
			primaryErr,
			func() (AdminWorkspace, error) {
				return mapper.FindByExternalID(ctx, organizationUUID, identifier)
			},
			func(a, b AdminWorkspace) bool { return a.UUID == b.UUID },
		)
	}
	return mapper.FindByExternalID(ctx, organizationUUID, identifier)
}

func mergeUniqueLookup[T any](
	primary T,
	primaryErr error,
	lookupSecondary func() (T, error),
	same func(T, T) bool,
) (T, error) {
	var zero T
	if primaryErr != nil && !errors.Is(primaryErr, sql.ErrNoRows) {
		return zero, primaryErr
	}
	secondary, secondaryErr := lookupSecondary()
	if secondaryErr != nil && !errors.Is(secondaryErr, sql.ErrNoRows) {
		return zero, secondaryErr
	}
	switch {
	case primaryErr == nil && secondaryErr == nil:
		if same(primary, secondary) {
			return primary, nil
		}
		return zero, yourbatis.ErrTooManyRows
	case primaryErr == nil:
		return primary, nil
	case secondaryErr == nil:
		return secondary, nil
	default:
		return zero, sql.ErrNoRows
	}
}

func (d *DB) ListAdminWorkspacesPage(ctx context.Context, params ListAdminWorkspacesParams) ([]AdminWorkspace, bool, error) {
	mapper := NewAdminWorkspaceMapper(d.mapperDB)
	var anchor *pagePosition
	cursorID := firstNonEmpty(params.AfterID, params.BeforeID)
	if cursorID != "" {
		value, found, err := mapper.FindPageAnchorByExternalID(ctx, params.OrganizationUUID, cursorID)
		if err != nil {
			return nil, false, err
		}
		if !found {
			return nil, false, nil
		}
		anchor = &value
	}
	before := params.AfterID == "" && params.BeforeID != ""
	workspaces, err := mapper.ListPage(
		ctx,
		params.OrganizationUUID,
		params.IncludeArchived,
		anchor,
		before,
		params.Limit+1,
	)
	if err != nil {
		return nil, false, err
	}
	return trimAdminPage(workspaces, params.Limit), len(workspaces) > params.Limit, nil
}

func (d *DB) UpdateAdminWorkspace(ctx context.Context, organizationUUID, externalID string, next AdminWorkspace) (AdminWorkspace, error) {
	mapper := NewAdminWorkspaceMapper(d.mapperDB)
	updated, err := mapper.UpdateByExternalID(ctx, updateAdminWorkspaceParams{
		OrganizationUUID: organizationUUID,
		ExternalID:       externalID,
		Name:             next.Name,
		DataResidency:    next.DataResidency,
		ExternalKeyID:    next.ExternalKeyID,
		Tags:             next.Tags,
		UpdatedAt:        next.UpdatedAt,
	})
	if isUniqueViolation(err) {
		return AdminWorkspace{}, ErrDuplicate
	}
	return updated, mapNoRows(err)
}

func (d *DB) ArchiveAdminWorkspace(ctx context.Context, organizationUUID, externalID string) (AdminWorkspace, error) {
	mapper := NewAdminWorkspaceMapper(d.mapperDB)
	workspace, err := mapper.ArchiveByExternalID(ctx, organizationUUID, externalID)
	return workspace, mapNoRows(err)
}

func (d *DB) CountAdminExternalKeyWorkspaceRefs(ctx context.Context, organizationUUID, externalID string) (int, error) {
	mapper := NewAdminWorkspaceMapper(d.mapperDB)
	return mapper.CountByExternalKeyID(ctx, organizationUUID, externalID)
}
