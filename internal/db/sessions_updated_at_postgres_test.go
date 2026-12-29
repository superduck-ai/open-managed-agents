//go:build integration

package db

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestSessionSetUsageAndUpdatedAtSortingPostgreSQL(t *testing.T) {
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

	writer, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin writer tx: %v", err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE sessions SET updated_at = updated_at WHERE false`); err != nil {
		t.Fatalf("hold writer transaction on sessions: %v", err)
	}
	blocked, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := provider.ApplyVersion(blocked, 190, true); err == nil || blocked.Err() == nil {
		t.Fatalf("expected migration 190 concurrent index build to time out while writer holds transaction: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatalf("rollback writer tx: %v", err)
	}
	var valid bool
	if err := sqlDB.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'sessions_workspace_updated_v1_idx'::regclass`).Scan(&valid); err != nil || valid {
		t.Fatalf("interrupted build must leave an invalid index: valid=%t err=%v", valid, err)
	}
	if _, err := provider.ApplyVersion(ctx, 190, true); err != nil {
		t.Fatalf("apply migration 190 after interrupted build: %v", err)
	}
	var definition string
	if err := sqlDB.QueryRowContext(ctx, `SELECT pg_get_indexdef(indexrelid), indisvalid FROM pg_index WHERE indexrelid = 'sessions_workspace_updated_v1_idx'::regclass`).Scan(&definition, &valid); err != nil {
		t.Fatalf("inspect migration 190 index: %v", err)
	}
	if !valid || !strings.Contains(definition, "(workspace_uuid, updated_at DESC, uuid DESC)") || !strings.Contains(definition, "WHERE (deleted_at IS NULL)") {
		t.Fatalf("unexpected migration 190 index: valid=%t def=%q", valid, definition)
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

	wantIDs := []string{"sesn_b", "sesn_a", "sesn_c"}
	var cursor *SessionPageCursor
	for i, wantID := range wantIDs {
		page, hasMore, err := database.ListSessionsPage(ctx, ListSessionsPageParams{
			WorkspaceUUID: wsUUID,
			Limit:         1,
			Cursor:        cursor,
			Order:         "desc",
			SortBy:        SessionSortByUpdatedAt,
		})
		if err != nil {
			t.Fatalf("page %d ListSessionsPage error = %v", i, err)
		}
		if len(page) != 1 {
			t.Fatalf("page %d len = %d, want 1", i, len(page))
		}
		if page[0].ExternalID != wantID {
			t.Fatalf("page %d id = %q, want %q", i, page[0].ExternalID, wantID)
		}
		wantHasMore := i < len(wantIDs)-1
		if hasMore != wantHasMore {
			t.Fatalf("page %d hasMore = %t, want %t", i, hasMore, wantHasMore)
		}
		cursor = &SessionPageCursor{UpdatedAt: page[0].UpdatedAt, UUID: page[0].UUID}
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
	var usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	if err := json.Unmarshal(changed.Usage, &usage); err != nil {
		t.Fatalf("decode changed usage %s: %v", string(changed.Usage), err)
	}
	if usage.InputTokens != 20 || usage.OutputTokens != 5 {
		t.Fatalf("decoded usage = %+v, want input_tokens=20 output_tokens=5", usage)
	}
}
