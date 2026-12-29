//go:build integration

package db

import (
	"os"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestSearchConsoleWorkspaceResourcesIncludesListedBuiltinSkillsPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = os.Getenv("TEST_MIGRATION_DATABASE_URL")
	}
	if databaseURL == "" {
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("load database config: %v", err)
		}
		databaseURL = cfg.Database.URL
	}
	ctx, sqlDB, _ := newIsolatedMigrationTestDatabase(t, databaseURL)
	database := &DB{mapperDB: yourbatis.NewDB(sqlDB, yourbatis.DialectPostgres)}

	for _, ddl := range []string{
		`CREATE TABLE agents (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, name text, created_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE sessions (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, title text, updated_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE deployments (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, name text, created_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE environments (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, name text, created_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE memory_stores (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, name text, created_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE vaults (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, display_name text, created_at timestamptz NOT NULL DEFAULT NOW(), archived_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE mcp_servers (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, name text, created_at timestamptz NOT NULL DEFAULT NOW(), deleted_at timestamptz)`,
		`CREATE TABLE files (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, filename text, created_at timestamptz NOT NULL DEFAULT NOW(), deleted_at timestamptz)`,
		`CREATE TABLE session_resources (uuid uuid PRIMARY KEY, workspace_uuid uuid NOT NULL, session_uuid uuid NOT NULL, file_uuid uuid, source_file_uuid uuid, file_ownership text, resource_type text, path text, expires_at timestamptz, deleted_at timestamptz)`,
		`CREATE TABLE skills (uuid uuid PRIMARY KEY, external_id text NOT NULL, workspace_uuid uuid NOT NULL, display_title text, latest_version text, created_at timestamptz NOT NULL DEFAULT NOW(), deleted_at timestamptz)`,
		`CREATE TABLE builtin_skills (uuid uuid PRIMARY KEY, external_id text NOT NULL, display_title text, latest_version text, listed boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT NOW(), deleted_at timestamptz)`,
	} {
		execMapperFixtureSQL(t, ctx, database.mapperDB, ddl)
	}

	ws := "20000000-0000-4000-8000-000000000001"
	otherWS := "20000000-0000-4000-8000-000000000002"
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO builtin_skills (uuid, external_id, display_title, latest_version, listed, deleted_at) VALUES
		('30000000-0000-4000-8000-000000000001', 'pdf', 'PDF Helper', 'v1', true, NULL),
		('30000000-0000-4000-8000-000000000002', 'pdf-unlisted', 'PDF Unlisted', 'v1', false, NULL),
		('30000000-0000-4000-8000-000000000003', 'pdf-unpublished', 'PDF Unpublished', NULL, true, NULL),
		('30000000-0000-4000-8000-000000000004', 'pdf-deleted', 'PDF Deleted', 'v1', true, NOW())`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO skills (uuid, external_id, workspace_uuid, display_title, latest_version, deleted_at) VALUES
		('40000000-0000-4000-8000-000000000001', 'skill_custom_1', $1, 'PDF Custom', 'v1', NULL),
		('40000000-0000-4000-8000-000000000002', 'skill_other_ws', $2, 'PDF Other Workspace', 'v1', NULL)`, ws, otherWS)

	results, err := database.SearchConsoleWorkspaceResources(ctx, ConsoleSearchParams{
		WorkspaceUUID: ws,
		Query:         "pdf",
		Types:         []string{ConsoleSearchTypeSkills},
		PerTypeLimit:  2,
	})
	if err != nil {
		t.Fatalf("SearchConsoleWorkspaceResources: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2: %+v", len(results), results)
	}
	if results[0].ID != "pdf" || results[1].ID != "skill_custom_1" {
		t.Fatalf("unexpected skills order/content: %+v", results)
	}
}
