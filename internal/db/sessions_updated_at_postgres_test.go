//go:build integration

package db

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestSessionSetUsageAndUpdatedAtSortingPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("load database config: %v", err)
		}
		databaseURL = cfg.Database.URL
	}
	ctx, sqlDB, _ := newIsolatedMigrationTestDatabase(t, databaseURL)
	database := &DB{mapperDB: yourbatis.NewDB(sqlDB, yourbatis.DialectPostgres)}

	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE TABLE sessions (
		uuid uuid PRIMARY KEY,
		external_id text NOT NULL,
		organization_uuid uuid NOT NULL,
		workspace_uuid uuid NOT NULL,
		created_by_api_key_uuid uuid,
		environment_uuid uuid NOT NULL,
		environment_external_id text NOT NULL,
		agent_uuid uuid NOT NULL,
		agent_external_id text NOT NULL,
		agent_version integer NOT NULL,
		agent_snapshot jsonb NOT NULL DEFAULT '{}'::jsonb,
		deployment_uuid uuid,
		deployment_external_id text,
		title text,
		metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
		vault_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
		status text NOT NULL DEFAULT 'idle',
		budget jsonb,
		budget_reached_at timestamptz,
		budget_removed_at timestamptz,
		usage jsonb NOT NULL DEFAULT '{}'::jsonb,
		stats jsonb NOT NULL DEFAULT '{}'::jsonb,
		outcome_evaluations jsonb NOT NULL DEFAULT '[]'::jsonb,
		created_at timestamptz NOT NULL,
		updated_at timestamptz NOT NULL,
		archived_at timestamptz,
		deleted_at timestamptz
	)`)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `CREATE FUNCTION oma_session_activity_projection(uuid, uuid, text, timestamptz, jsonb, jsonb) RETURNS jsonb LANGUAGE sql STABLE AS $$ SELECT NULL::jsonb $$`)
	if _, err := sqlDB.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_updated_v1_idx`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `CREATE INDEX CONCURRENTLY sessions_workspace_updated_v1_idx ON sessions (workspace_uuid, updated_at DESC, uuid DESC) WHERE deleted_at IS NULL`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	orgUUID := "10000000-0000-4000-8000-000000000001"
	wsUUID := "20000000-0000-4000-8000-000000000001"
	otherWS := "20000000-0000-4000-8000-000000000002"
	envUUID := "30000000-0000-4000-8000-000000000001"
	agentUUID := "40000000-0000-4000-8000-000000000001"

	base := time.Date(2026, time.August, 1, 10, 0, 0, 0, time.UTC)
	sameUpdated := base.Add(2 * time.Hour)
	olderUpdated := base.Add(1 * time.Hour)

	insertRow := func(id, extID, workspace string, createdAt, updatedAt time.Time, usage string) {
		execMapperFixtureSQL(
			t, ctx, database.mapperDB,
			`INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, usage, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, 'env_1', $6, 'agent_1', 1, $7::jsonb, $8, $9)`,
			id, extID, orgUUID, workspace, envUUID, agentUUID, usage, createdAt, updatedAt,
		)
	}

	insertRow("50000000-0000-4000-8000-000000000001", "sesn_a", wsUUID, base.Add(10*time.Minute), sameUpdated, `{"input_tokens":10,"output_tokens":5}`)
	insertRow("50000000-0000-4000-8000-000000000002", "sesn_b", wsUUID, base.Add(5*time.Minute), sameUpdated, `{"input_tokens":1}`)
	insertRow("50000000-0000-4000-8000-000000000003", "sesn_c", wsUUID, base.Add(30*time.Minute), olderUpdated, `{"input_tokens":1}`)
	insertRow("50000000-0000-4000-8000-000000000004", "sesn_other", otherWS, base.Add(40*time.Minute), sameUpdated.Add(time.Hour), `{"input_tokens":1}`)

	if err := database.SetSessionUsage(ctx, wsUUID, "sesn_a", json.RawMessage(`{"output_tokens":5,"input_tokens":10}`)); err != nil {
		t.Fatalf("SetSessionUsage identical error = %v", err)
	}
	reloaded, found, err := database.GetSessionCore(ctx, wsUUID, "sesn_a")
	if err != nil || !found {
		t.Fatalf("GetSessionCore = (%v, %v)", found, err)
	}
	if !reloaded.UpdatedAt.Equal(sameUpdated) {
		t.Fatalf("identical usage bumped updated_at: got %v, want %v", reloaded.UpdatedAt, sameUpdated)
	}

	var gotIDs []string
	var cursor *SessionPageCursor
	for {
		page, hasMore, err := database.ListSessionsPage(ctx, ListSessionsPageParams{
			WorkspaceUUID: wsUUID,
			Limit:         1,
			Cursor:        cursor,
			Order:         "desc",
			SortBy:        SessionSortByUpdatedAt,
		})
		if err != nil {
			t.Fatalf("ListSessionsPage error = %v", err)
		}
		for _, item := range page {
			gotIDs = append(gotIDs, item.ExternalID)
		}
		if !hasMore {
			break
		}
		last := page[len(page)-1]
		cursor = &SessionPageCursor{UpdatedAt: last.UpdatedAt, UUID: last.UUID}
	}
	wantIDs := []string{"sesn_b", "sesn_a", "sesn_c"}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("ids = %v, want %v", gotIDs, wantIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("ids = %v, want %v", gotIDs, wantIDs)
		}
	}

	if err := database.SetSessionUsage(ctx, wsUUID, "sesn_a", json.RawMessage(`{"input_tokens":20,"output_tokens":5}`)); err != nil {
		t.Fatalf("SetSessionUsage changed error = %v", err)
	}
	changed, found, err := database.GetSessionCore(ctx, wsUUID, "sesn_a")
	if err != nil || !found {
		t.Fatalf("GetSessionCore after change = (%v, %v)", found, err)
	}
	if !changed.UpdatedAt.After(sameUpdated) {
		t.Fatalf("changed usage did not advance updated_at: got %v, before %v", changed.UpdatedAt, sameUpdated)
	}
}
