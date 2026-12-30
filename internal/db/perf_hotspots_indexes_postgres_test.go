//go:build integration

package db

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestPerfHotspotsIndexesMigrationPostgreSQL(t *testing.T) {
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

	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE agents (
		uuid uuid PRIMARY KEY,
		workspace_uuid uuid NOT NULL,
		name text NOT NULL
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE sessions (
		uuid uuid PRIMARY KEY,
		organization_uuid uuid NOT NULL,
		workspace_uuid uuid NOT NULL,
		agent_uuid uuid NOT NULL,
		agent_external_id text NOT NULL,
		agent_snapshot jsonb NOT NULL DEFAULT '{}'::jsonb,
		created_at timestamptz NOT NULL,
		deleted_at timestamptz
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE session_events (
		id bigserial PRIMARY KEY,
		uuid uuid NOT NULL,
		organization_uuid uuid NOT NULL,
		workspace_uuid uuid NOT NULL,
		session_uuid uuid NOT NULL,
		event_type text NOT NULL,
		payload jsonb NOT NULL DEFAULT '{}'::jsonb,
		created_at timestamptz NOT NULL,
		deleted_at timestamptz
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE deployments (
		uuid uuid PRIMARY KEY,
		workspace_uuid uuid NOT NULL,
		agent_external_id text NOT NULL,
		created_at timestamptz NOT NULL,
		deleted_at timestamptz
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE environments (
		uuid uuid PRIMARY KEY,
		workspace_uuid uuid NOT NULL,
		created_at timestamptz NOT NULL,
		archived_at timestamptz,
		deleted_at timestamptz
	)`)

	const (
		orgUUID = "10000000-0000-4000-8000-000000000010"
		wsUUID  = "20000000-0000-4000-8000-000000000001"
		agUUID  = "40000000-0000-4000-8000-000000000001"
		sesUUID = "30000000-0000-4000-8000-000000000001"
	)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO agents (uuid, workspace_uuid, name) VALUES ($1, $2, 'alpha')`, agUUID, wsUUID)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO sessions (uuid, organization_uuid, workspace_uuid, agent_uuid, agent_external_id, created_at)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, 'agent_alpha', NOW() - (g || ' minutes')::interval
		FROM generate_series(1, 200) g`, orgUUID, wsUUID, agUUID)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO sessions (uuid, organization_uuid, workspace_uuid, agent_uuid, agent_external_id, created_at)
		VALUES ($1, $2, $3, $4, 'agent_alpha', NOW() - interval '1 minute')`, sesUUID, orgUUID, wsUUID, agUUID)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO session_events (uuid, organization_uuid, workspace_uuid, session_uuid, event_type, payload, created_at)
		SELECT gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, 'session.status_idle', '{"stop_reason":{"type":"end_turn"}}'::jsonb, NOW() - (g || ' seconds')::interval
		FROM generate_series(1, 500) g`, orgUUID, wsUUID, sesUUID)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO session_events (uuid, organization_uuid, workspace_uuid, session_uuid, event_type, payload, created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, 'session.status_idle', '{"stop_reason":{"type":"retries_exhausted"}}'::jsonb, NOW()),
		       (gen_random_uuid(), $1, $2, $3, 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb, NOW())`, orgUUID, wsUUID, sesUUID)

	if _, err := sqlDB.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY session_events_workspace_session_failures_v2_idx ON session_events (workspace_uuid)`); err == nil {
		t.Fatal("expected duplicate workspace_uuid unique concurrent index build to fail")
	}
	if _, err := provider.ApplyVersion(ctx, 193, true); err != nil {
		t.Fatalf("apply migration 193: %v", err)
	}
	for _, tc := range []struct {
		indexName string
		fragments []string
	}{
		{
			indexName: "session_events_workspace_session_failures_v2_idx",
			fragments: []string{"(workspace_uuid, session_uuid, created_at)", "deleted_at IS NULL", "retries_exhausted", "session.error"},
		},
		{
			indexName: "deployments_workspace_agent_external_created_v1_idx",
			fragments: []string{"(workspace_uuid, agent_external_id, created_at DESC, uuid DESC)", "deleted_at IS NULL"},
		},
		{
			indexName: "environments_workspace_archived_created_v1_idx",
			fragments: []string{"(workspace_uuid, created_at DESC, uuid DESC)", "deleted_at IS NULL", "archived_at IS NOT NULL"},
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

	execMapperFixtureSQL(t, ctx, database.mapperDB, `ANALYZE sessions, session_events, agents`)
	query := WorkspaceOverviewQuery{
		OrganizationUUID: orgUUID,
		WorkspaceUUID:    wsUUID,
		Start:            time.Now().UTC().Add(-24 * time.Hour),
		End:              time.Now().UTC().Add(time.Hour),
		Timezone:         "UTC",
	}
	bound := buildWorkspaceOverviewMapperAggregate(yourbatis.DialectPostgres, query)
	plan := explainQueryPlan(t, ctx, sqlDB, bound.SQL, bound.Values()...)
	if !strings.Contains(plan, "session_events_workspace_session_failures_v2_idx") {
		t.Fatalf("expected AggregateWorkspaceOverview EXPLAIN to use session_events_workspace_session_failures_v2_idx, got:\n%s", plan)
	}

	if _, err := provider.ApplyVersion(ctx, 193, false); err != nil {
		t.Fatalf("rollback migration 193: %v", err)
	}
}

func explainQueryPlan(t *testing.T, ctx context.Context, sqlDB *sql.DB, query string, args ...any) string {
	t.Helper()
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin explain tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("disable seqscan: %v", err)
	}
	rows, err := tx.QueryContext(ctx, "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatalf("explain query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain row: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows err: %v", err)
	}
	return strings.Join(lines, "\n")
}
