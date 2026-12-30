//go:build integration

package db

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestPerfSessionsOverviewAndListIndexesMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is required")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, 191); err != nil {
		t.Fatal(err)
	}

	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	const (
		orgUUID   = "92000000-0000-0000-0000-000000000001"
		wsUUID    = "92000000-0000-0000-0000-000000000002"
		envUUID   = "92000000-0000-0000-0000-000000000003"
		agentUUID = "92000000-0000-0000-0000-000000000004"
		keyUUID   = "92000000-0000-0000-0000-000000000005"
	)
	now := time.Now().UTC().Truncate(time.Second)

	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at)
		SELECT md5('ov-s-' || n)::uuid, 'sesn_ov_' || n, $1, $2, $3, $4, 'env_ov', $5, 'agent_ov', 1, '{"name":"Overview Agent"}'::jsonb, $6
		FROM generate_series(1, 50) n`,
		orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)

	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_ok_' || n, $1, $2, md5('ov-s-' || ((n % 50) + 1))::uuid, 'sesn_ov_' || ((n % 50) + 1), 'agent.message', '{"type":"agent.message"}'::jsonb, $3, $3
		FROM generate_series(1, 4000) n
		UNION ALL
		SELECT 'sevt_fail_idle', $1::uuid, $2::uuid, md5('ov-s-1')::uuid, 'sesn_ov_1', 'session.status_idle', '{"stop_reason":{"type":"retries_exhausted"}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL
		SELECT 'sevt_fail_err', $1::uuid, $2::uuid, md5('ov-s-2')::uuid, 'sesn_ov_2', 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb, $3::timestamptz, $3::timestamptz`,
		orgUUID, wsUUID, now)

	if _, err := database.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY session_events_workspace_session_failures_v2_idx ON session_events (workspace_uuid)`); err == nil {
		t.Fatal("expected duplicate workspace_uuid unique index build to fail and leave an invalid index")
	}
	var validBefore bool
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'session_events_workspace_session_failures_v2_idx'::regclass`).Scan(&validBefore); err != nil || validBefore {
		t.Fatalf("expected invalid index before migration 192: valid=%t err=%v", validBefore, err)
	}

	indexes := []string{
		"session_events_workspace_session_failures_v2_idx",
		"session_events_session_public_order_v1_idx",
		"deployments_workspace_agent_external_created_v1_idx",
		"environments_workspace_archived_created_v1_idx",
	}

	query := WorkspaceOverviewQuery{
		OrganizationUUID: orgUUID,
		WorkspaceUUID:    wsUUID,
		Start:            now.Add(-time.Hour),
		End:              now.Add(time.Hour),
		Timezone:         "UTC",
	}
	dbHandle := &DB{mapperDB: store}

	for _, stage := range []string{"recover invalid index on initial upgrade", "re-upgrade after rollback"} {
		t.Run(stage, func(t *testing.T) {
			if _, err := provider.UpTo(ctx, 192); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				var valid bool
				if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, name).Scan(&valid); err != nil || !valid {
					t.Fatalf("index %s invalid: valid=%t err=%v", name, valid, err)
				}
			}
			execMapperFixtureSQL(t, ctx, store, `ANALYZE sessions, session_events, deployments, environments`)

			bound := buildWorkspaceOverviewMapperAggregate(yourbatis.DialectPostgres, query)
			var plan string
			if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+bound.SQL, bound.Values()...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, `"Index Name": "session_events_workspace_session_failures_v2_idx"`) {
				t.Fatalf("WorkspaceOverviewMapper.Aggregate did not use session_events_workspace_session_failures_v2_idx: %s", plan)
			}

			rows, err := dbHandle.AggregateWorkspaceOverview(ctx, query)
			if err != nil || len(rows) != 1 || rows[0].SessionCount != 50 || rows[0].FailedSessionCount != 2 {
				t.Fatalf("AggregateWorkspaceOverview() = (%+v, %v), want 1 bucket with 50 sessions and 2 failures", rows, err)
			}
			if results, err := provider.UpTo(ctx, 192); err != nil || len(results) != 0 {
				t.Fatalf("re-applying migration 192 should be a no-op: results=%d err=%v", len(results), err)
			}
			if _, err := provider.Down(ctx); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				var removed bool
				if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, name).Scan(&removed); err != nil || !removed {
					t.Fatalf("rollback did not remove index %s: removed=%t err=%v", name, removed, err)
				}
			}
		})
	}
}
