//go:build integration

package db

import (
	"os"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestSessionEventsOverviewAndOrderIndexesMigrationPostgreSQL(t *testing.T) {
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
	ctx, sqlDB, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	database := &DB{mapperDB: yourbatis.NewDB(sqlDB, yourbatis.DialectPostgres)}

	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE session_events (
		id bigserial PRIMARY KEY,
		uuid uuid NOT NULL,
		external_id text NOT NULL,
		organization_uuid uuid NOT NULL,
		workspace_uuid uuid NOT NULL,
		session_uuid uuid NOT NULL,
		session_external_id text NOT NULL,
		event_type text NOT NULL,
		payload jsonb NOT NULL DEFAULT '{}'::jsonb,
		processed_at timestamptz,
		created_at timestamptz NOT NULL,
		deleted_at timestamptz
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO session_events (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, created_at)
		VALUES ('10000000-0000-4000-8000-000000000001', 'sevt_1', '10000000-0000-4000-8000-000000000010', '20000000-0000-4000-8000-000000000001', '30000000-0000-4000-8000-000000000001', 'sesn_1', 'session.error', NOW()),
		       ('10000000-0000-4000-8000-000000000002', 'sevt_2', '10000000-0000-4000-8000-000000000010', '20000000-0000-4000-8000-000000000001', '30000000-0000-4000-8000-000000000001', 'sesn_1', 'session.status_idle', NOW())`)

	if _, err := sqlDB.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY session_events_workspace_session_failure_types_v1_idx ON session_events (workspace_uuid)`); err == nil {
		t.Fatal("expected duplicate workspace_uuid unique concurrent index build to fail")
	}
	if _, err := provider.ApplyVersion(ctx, 192, true); err != nil {
		t.Fatalf("apply migration 192: %v", err)
	}
	for _, tc := range []struct {
		indexName string
		fragments []string
	}{
		{
			indexName: "session_events_workspace_session_failure_types_v1_idx",
			fragments: []string{"(workspace_uuid, session_uuid, event_type, created_at)", "deleted_at IS NULL", "session.status_idle", "session.error"},
		},
		{
			indexName: "session_events_workspace_session_effective_order_v1_idx",
			fragments: []string{"workspace_uuid", "session_external_id", "COALESCE(processed_at, created_at)", "deleted_at IS NULL"},
		},
	} {
		var definition string
		var valid bool
		if err := sqlDB.QueryRowContext(ctx, `SELECT pg_get_indexdef(indexrelid), indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, tc.indexName).Scan(&definition, &valid); err != nil {
			t.Fatalf("inspect %s: %v", tc.indexName, err)
		}
		if !valid {
			t.Fatalf("index %s is not valid: %s", tc.indexName, definition)
		}
		for _, fragment := range tc.fragments {
			if !strings.Contains(definition, fragment) {
				t.Fatalf("index %s definition %q missing %q", tc.indexName, definition, fragment)
			}
		}
	}
}
