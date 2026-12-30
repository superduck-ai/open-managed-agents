package db

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestPlatformAdminWorkspaceScopeMapper(t *testing.T) {
	columns := []string{"organization_uuid", "workspace_uuid", "external_id", "is_default"}
	t.Run("missing workspace", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: columns})
		if _, err := NewPlatformAdminOrganizationMapper(executor).FindWorkspaceOrganization(t.Context(), "wrkspc_missing"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("missing workspace error = %v", err)
		}
	})
	t.Run("execution failure", func(t *testing.T) {
		failure := errors.New("scope query failed")
		executor := newMapperTestExecutor(t, mapperTestResponse{queryErr: failure})
		if _, err := NewPlatformAdminOrganizationMapper(executor).FindWorkspaceOrganization(t.Context(), "wrkspc_test"); !errors.Is(err, failure) {
			t.Fatalf("execution error = %v", err)
		}
	})
	t.Run("invalid row", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: columns, rows: [][]driver.Value{{nil, nil, nil, nil}}})
		if _, err := NewPlatformAdminOrganizationMapper(executor).FindWorkspaceOrganization(t.Context(), "wrkspc_test"); err == nil || errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("scan error = %v", err)
		}
	})
	t.Run("minimal scope projection", func(t *testing.T) {
		externalID := "wrkspc_'scope"
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: columns, rows: [][]driver.Value{{"organization-uuid", "workspace-uuid", externalID, false}}})
		row, err := NewPlatformAdminOrganizationMapper(executor).FindWorkspaceOrganization(t.Context(), externalID)
		if err != nil || row.OrganizationUUID != "organization-uuid" || row.WorkspaceUUID != "workspace-uuid" || row.ExternalID != externalID || row.IsDefault {
			t.Fatalf("scope = %+v, error = %v", row, err)
		}
		assertMapperTestExecution(t, executor, "PlatformAdminOrganizationMapper.FindWorkspaceOrganization", yourbatis.StatementSelect, []any{externalID},
			"SELECT w.organization_uuid, w.uuid AS workspace_uuid, w.external_id, w.is_default FROM workspaces w",
			"JOIN organizations o ON o.uuid = w.organization_uuid",
			"w.external_id = $1", "w.external_id <> 'default'", "w.archived_at IS NULL")
		if executor.bound.Args[0].Sensitive {
			t.Fatal("workspace external ID unexpectedly marked sensitive")
		}
	})
}
