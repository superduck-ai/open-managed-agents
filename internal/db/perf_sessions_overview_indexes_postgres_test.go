//go:build integration

package db

import (
	"encoding/json"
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
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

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

			bound := buildWorkspaceOverviewMapperLoadOverview(yourbatis.DialectPostgres, query)
			var plan string
			if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+bound.SQL, bound.Values()...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, `"Index Name": "session_events_workspace_session_failures_v2_idx"`) {
				t.Fatalf("WorkspaceOverviewMapper.LoadOverview did not use session_events_workspace_session_failures_v2_idx: %s", plan)
			}

			overview, err := dbHandle.LoadWorkspaceOverview(ctx, query)
			if err != nil || len(overview.Buckets) != 1 || overview.Buckets[0].SessionCount != 50 || overview.Buckets[0].FailedSessionCount != 2 {
				t.Fatalf("LoadWorkspaceOverview() = (%+v, %v), want 1 bucket with 50 sessions and 2 failures", overview, err)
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

func TestPerfMigration193OverviewAndActiveSessionIndexesPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is required")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, 192); err != nil {
		t.Fatal(err)
	}

	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	const (
		orgUUID   = "93000000-0000-0000-0000-000000000001"
		wsUUID    = "93000000-0000-0000-0000-000000000002"
		envUUID   = "93000000-0000-0000-0000-000000000003"
		agentUUID = "93000000-0000-0000-0000-000000000004"
		keyUUID   = "93000000-0000-0000-0000-000000000005"
	)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	execMapperFixtureSQL(t, ctx, store, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Perf 193 Org')`, orgUUID)
	execMapperFixtureSQL(t, ctx, store, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name, is_default) VALUES ($1, 'wrkspc_193', $2, 'default', true)`, wsUUID, orgUUID)
	execMapperFixtureSQL(t, ctx, store, `INSERT INTO agents (uuid, external_id, workspace_uuid, name, model, current_version) VALUES ($1, 'agent_193', $2, 'Overview Agent', '{"id":"claude-sonnet-4-6"}'::jsonb, 1)`, agentUUID, wsUUID)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO organizations (uuid, name)
		SELECT md5('p193-other-org-' || n)::uuid, 'Other Org ' || n
		FROM generate_series(1, 5) n`)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO workspaces (uuid, external_id, organization_uuid, name, is_default)
		SELECT md5('p193-other-ws-' || n)::uuid, 'wrkspc_other_' || n, md5('p193-other-org-' || n)::uuid, 'default', true
		FROM generate_series(1, 5) n`)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at, updated_at, archived_at)
		SELECT md5('p193-s-' || n)::uuid, 'sesn_193_' || n, $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_193', $5::uuid, 'agent_193', 1,
		       jsonb_build_object('name', 'Overview Agent', 'system', repeat('prompt ', 200)),
		       $6::timestamptz - (n || ' seconds')::interval,
		       $6::timestamptz - (n || ' seconds')::interval,
		       CASE WHEN n <= 200 THEN $6::timestamptz - (n || ' seconds')::interval ELSE NULL END
		FROM generate_series(1, 500) n
		UNION ALL
		SELECT md5('p193-mb-' || n)::uuid, 'sesn_193_mb_' || n, $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_193',
		       md5('p193-mb-a-' || ((n % 5) + 1))::uuid, 'agent_193_mb_' || ((n % 5) + 1), 1,
		       jsonb_build_object('name', 'Multi Bucket Agent ' || ((n % 5) + 1)),
		       $6::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval) - (n || ' seconds')::interval,
		       $6::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval) - (n || ' seconds')::interval,
		       $6::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval)
		FROM generate_series(1, 40) n
		UNION ALL
		SELECT md5('p193-other-s-' || n)::uuid, 'sesn_other_' || n,
		       md5('p193-other-org-' || ((n % 5) + 1))::uuid, md5('p193-other-ws-' || ((n % 5) + 1))::uuid,
		       $3::uuid, $4::uuid, 'env_other', md5('p193-other-a-' || ((n % 5) + 1))::uuid, 'agent_other_' || ((n % 5) + 1), 1,
		       jsonb_build_object('name', 'Other Tenant Agent'),
		       $6::timestamptz - ((n % 3) || ' days')::interval - (n || ' seconds')::interval,
		       $6::timestamptz - ((n % 3) || ' days')::interval - (n || ' seconds')::interval,
		       NULL
		FROM generate_series(1, 200) n`,
		orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_193_ok_' || n, $1::uuid, $2::uuid, md5('p193-s-' || ((n % 500) + 1))::uuid, 'sesn_193_' || ((n % 500) + 1), 'agent.message', '{"type":"agent.message"}'::jsonb, $3::timestamptz, $3::timestamptz
		FROM generate_series(1, 3000) n
		UNION ALL
		SELECT 'sevt_193_fail_1', $1::uuid, $2::uuid, md5('p193-s-1')::uuid, 'sesn_193_1', 'session.status_idle', '{"stop_reason":{"type":"retries_exhausted"}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL
		SELECT 'sevt_193_fail_2', $1::uuid, $2::uuid, md5('p193-s-2')::uuid, 'sesn_193_2', 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL
		SELECT 'sevt_193_mb_fail_' || n, $1::uuid, $2::uuid, md5('p193-mb-' || n)::uuid, 'sesn_193_mb_' || n, 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb,
		       $3::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval), $3::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval)
		FROM generate_series(1, 8) n`,
		orgUUID, wsUUID, now)

	indexes := []string{
		"sessions_workspace_overview_v1_idx",
		"session_events_workspace_failures_window_v1_idx",
		"sessions_workspace_active_updated_v1_idx",
		"sessions_workspace_active_created_v1_idx",
	}

	if _, err := database.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY sessions_workspace_overview_v1_idx ON sessions (workspace_uuid)`); err == nil {
		t.Fatal("expected duplicate workspace_uuid unique index build to fail and leave an invalid index")
	}

	query := WorkspaceOverviewQuery{
		OrganizationUUID: orgUUID,
		WorkspaceUUID:    wsUUID,
		Start:            now.Add(-2 * time.Hour),
		End:              now.Add(time.Hour),
		Timezone:         "UTC",
	}
	dbHandle := &DB{mapperDB: store}

	for _, stage := range []string{"recover invalid index on initial upgrade", "re-upgrade after rollback"} {
		t.Run(stage, func(t *testing.T) {
			if _, err := provider.UpTo(ctx, 193); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				var valid bool
				if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, name).Scan(&valid); err != nil || !valid {
					t.Fatalf("index %s invalid: valid=%t err=%v", name, valid, err)
				}
			}
			execMapperFixtureSQL(t, ctx, store, `VACUUM ANALYZE sessions, session_events, agents`)

			overviewBound := buildWorkspaceOverviewMapperLoadOverview(yourbatis.DialectPostgres, query)
			var overviewPlan string
			if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+overviewBound.SQL, overviewBound.Values()...).Scan(&overviewPlan); err != nil {
				t.Fatal(err)
			}
			for _, wantIdx := range []string{"sessions_workspace_overview_v1_idx", "session_events_workspace_failures_window_v1_idx", "sessions_uuid_key"} {
				if !strings.Contains(overviewPlan, `"Index Name": "`+wantIdx+`"`) {
					t.Fatalf("LoadOverview did not use %s: %s", wantIdx, overviewPlan)
				}
			}

			conn, err := database.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`); err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `PREPARE overview_generic_check (uuid, uuid, timestamptz, timestamptz, text, uuid, uuid, timestamptz, timestamptz, text, uuid, uuid, timestamptz, timestamptz, uuid, uuid, uuid, uuid, uuid) AS `+overviewBound.SQL); err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			genericQuery := WorkspaceOverviewQuery{
				OrganizationUUID: orgUUID,
				WorkspaceUUID:    wsUUID,
				Start:            now.Add(-5 * 24 * time.Hour),
				End:              now.Add(time.Hour),
				Timezone:         "UTC",
			}
			var genericPlan string
			genericExec := `EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE overview_generic_check('` +
				genericQuery.OrganizationUUID + `','` + genericQuery.WorkspaceUUID + `','` + genericQuery.Start.Format(time.RFC3339) + `','` + genericQuery.End.Format(time.RFC3339) + `','` +
				genericQuery.Timezone + `','` + genericQuery.OrganizationUUID + `','` + genericQuery.WorkspaceUUID + `','` + genericQuery.Start.Format(time.RFC3339) + `','` + genericQuery.End.Format(time.RFC3339) + `','` +
				genericQuery.Timezone + `','` + genericQuery.OrganizationUUID + `','` + genericQuery.WorkspaceUUID + `','` + genericQuery.Start.Format(time.RFC3339) + `','` + genericQuery.End.Format(time.RFC3339) + `','` +
				genericQuery.WorkspaceUUID + `','` + genericQuery.WorkspaceUUID + `','` + genericQuery.OrganizationUUID + `','` + genericQuery.WorkspaceUUID + `','` + genericQuery.OrganizationUUID + `')`
			if err := conn.QueryRowContext(ctx, genericExec).Scan(&genericPlan); err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			_, _ = conn.ExecContext(ctx, `DEALLOCATE overview_generic_check`)
			_, _ = conn.ExecContext(ctx, `RESET plan_cache_mode`)
			_ = conn.Close()
			for _, wantIdx := range []string{"sessions_workspace_overview_v1_idx", "session_events_workspace_failures_window_v1_idx", "sessions_uuid_key"} {
				if !strings.Contains(genericPlan, `"Index Name": "`+wantIdx+`"`) {
					t.Fatalf("LoadOverview generic plan did not use %s: %s", wantIdx, genericPlan)
				}
			}
			if loops, found := findPlanCTEScanActualLoops(t, genericPlan, "daily_failures"); !found || loops != 1 {
				t.Fatalf("LoadOverview generic plan daily_failures CTE Scan Actual Loops = (%d, found=%t), want (1, true): %s", loops, found, genericPlan)
			}

			updatedBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
				WorkspaceUUID: wsUUID,
				Limit:         15,
				Order:         "desc",
				SortBy:        SessionSortByUpdatedAt,
			}))
			var updatedPlan string
			if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+updatedBound.SQL, updatedBound.Values()...).Scan(&updatedPlan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(updatedPlan, `"Index Name": "sessions_workspace_active_updated_v1_idx"`) {
				t.Fatalf("ListPage(updated_at) did not use sessions_workspace_active_updated_v1_idx: %s", updatedPlan)
			}

			createdBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
				WorkspaceUUID: wsUUID,
				Limit:         20,
				Order:         "desc",
				SortBy:        SessionSortByCreatedAt,
			}))
			var createdPlan string
			if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+createdBound.SQL, createdBound.Values()...).Scan(&createdPlan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(createdPlan, `"Index Name": "sessions_workspace_active_created_v1_idx"`) {
				t.Fatalf("ListPage(created_at) did not use sessions_workspace_active_created_v1_idx: %s", createdPlan)
			}

			overview, err := dbHandle.LoadWorkspaceOverview(ctx, query)
			if err != nil || overview.AgentCount != 1 || len(overview.Buckets) != 1 || overview.Buckets[0].SessionCount != 500 || overview.Buckets[0].FailedSessionCount != 2 {
				t.Fatalf("LoadWorkspaceOverview() = (%+v, %v)", overview, err)
			}

			execMapperFixtureSQL(t, ctx, store, `
				INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status, created_at, updated_at)
				VALUES (md5('p193-t-201')::uuid, 'sthr_193_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', '{}'::jsonb, 'idle', $3, $3)
				ON CONFLICT (uuid) DO NOTHING`, orgUUID, wsUUID, now)
			execMapperFixtureSQL(t, ctx, store, `
				INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
				VALUES
					('sevt_193_run_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', md5('p193-t-201')::uuid, 'sthr_193_201', 'session.thread_status_running', '{"session_thread_id":"sthr_193_201"}'::jsonb, $3::timestamptz - interval '30 seconds', $3::timestamptz - interval '30 seconds'),
					('sevt_193_idle_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', md5('p193-t-201')::uuid, 'sthr_193_201', 'session.thread_status_idle', '{"session_thread_id":"sthr_193_201"}'::jsonb, $3::timestamptz - interval '12 seconds', $3::timestamptz - interval '12 seconds')
				ON CONFLICT (workspace_uuid, external_id) DO NOTHING`, orgUUID, wsUUID, now)
			execMapperFixtureSQL(t, ctx, store, `
				INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
				VALUES (md5('p193-r-201')::uuid, 'sesrsc_193_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', 'github_repository', 'https://github.com/example/repo', '/workspace/repo', $3, $3)
				ON CONFLICT (uuid) DO NOTHING`, orgUUID, wsUUID, now)

			sessionsPage, hasMore, err := dbHandle.ListSessionsPage(ctx, ListSessionsPageParams{
				WorkspaceUUID: wsUUID,
				Limit:         2,
				Order:         "desc",
				SortBy:        SessionSortByUpdatedAt,
			})
			if err != nil || !hasMore || len(sessionsPage) != 2 {
				t.Fatalf("ListSessionsPage() = (len=%d, hasMore=%t, err=%v)", len(sessionsPage), hasMore, err)
			}
			if sessionsPage[0].ExternalID != "sesn_193_201" || !sessionsPage[0].HasPublicResources || sessionsPage[1].HasPublicResources {
				t.Fatalf("unexpected resource flags: %+v", sessionsPage)
			}
			single, found, err := dbHandle.GetSession(ctx, wsUUID, "sesn_193_201")
			if err != nil || !found {
				t.Fatalf("GetSession() = (%t, %v)", found, err)
			}
			if string(sessionsPage[0].Stats) != string(single.Stats) || string(sessionsPage[0].Usage) != string(single.Usage) {
				t.Fatalf("ListPage activity diverged from GetSession: list=(%s, %s) get=(%s, %s)", sessionsPage[0].Stats, sessionsPage[0].Usage, single.Stats, single.Usage)
			}

			execMapperFixtureSQL(t, ctx, store, `
				DELETE FROM session_resources WHERE workspace_uuid = $1 AND external_id IN ('sesrsc_193_201', 'sesrsc_193_202')`, wsUUID)
			execMapperFixtureSQL(t, ctx, store, `
				INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
				VALUES (md5('p193-r-202')::uuid, 'sesrsc_193_202', $1, $2, md5('p193-s-202')::uuid, 'sesn_193_202', 'github_repository', 'https://github.com/example/repo', '/workspace/repo', $3, $3)`, orgUUID, wsUUID, now)

			interleavedPage, _, err := dbHandle.ListSessionsPage(ctx, ListSessionsPageParams{
				WorkspaceUUID: wsUUID,
				Limit:         2,
				Order:         "desc",
				SortBy:        SessionSortByUpdatedAt,
			})
			if err != nil || len(interleavedPage) != 2 || interleavedPage[0].HasPublicResources || !interleavedPage[1].HasPublicResources {
				t.Fatalf("interleaved initial page = (%+v, %v), want [false, true]", interleavedPage, err)
			}

			execMapperFixtureSQL(t, ctx, store, `
				INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
				VALUES (md5('p193-r-201-new')::uuid, 'sesrsc_193_201_new', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', 'github_repository', 'https://github.com/example/repo-a', '/workspace/repo-a', $3, $3)`, orgUUID, wsUUID, now)
			execMapperFixtureSQL(t, ctx, store, `
				UPDATE session_resources SET deleted_at = $2 WHERE workspace_uuid = $1 AND external_id = 'sesrsc_193_202'`, wsUUID, now)

			fullPageUUIDs := []string{interleavedPage[0].UUID, interleavedPage[1].UUID}
			interleavedResources, err := dbHandle.ListSessionResourcesBySessionUUIDs(ctx, wsUUID, fullPageUUIDs)
			if err != nil {
				t.Fatalf("ListSessionResourcesBySessionUUIDs(fullPageUUIDs) error = %v", err)
			}
			if len(interleavedResources[interleavedPage[0].UUID]) != 1 || len(interleavedResources[interleavedPage[1].UUID]) != 0 {
				t.Fatalf("interleaved batch resources = (%d, %d), want (1, 0)", len(interleavedResources[interleavedPage[0].UUID]), len(interleavedResources[interleavedPage[1].UUID]))
			}
			execMapperFixtureSQL(t, ctx, store, `
				DELETE FROM session_resources WHERE workspace_uuid = $1 AND external_id IN ('sesrsc_193_201_new', 'sesrsc_193_202')`, wsUUID)

			if results, err := provider.UpTo(ctx, 193); err != nil || len(results) != 0 {
				t.Fatalf("re-applying migration 193 should be a no-op: results=%d err=%v", len(results), err)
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

type explainPlanEnvelope struct {
	Plan explainPlanNode `json:"Plan"`
}

type explainPlanNode struct {
	NodeType    string            `json:"Node Type"`
	CTEName     string            `json:"CTE Name"`
	ActualLoops int               `json:"Actual Loops"`
	Plans       []explainPlanNode `json:"Plans"`
}

func findPlanCTEScanActualLoops(t *testing.T, planJSON string, cteName string) (int, bool) {
	t.Helper()
	var docs []explainPlanEnvelope
	if err := json.Unmarshal([]byte(planJSON), &docs); err != nil {
		t.Fatalf("unmarshal EXPLAIN JSON: %v", err)
	}
	var walk func(node explainPlanNode) (int, bool)
	walk = func(node explainPlanNode) (int, bool) {
		if node.NodeType == "CTE Scan" && node.CTEName == cteName {
			return node.ActualLoops, true
		}
		for _, child := range node.Plans {
			if loops, ok := walk(child); ok {
				return loops, true
			}
		}
		return 0, false
	}
	for _, doc := range docs {
		if loops, ok := walk(doc.Plan); ok {
			return loops, true
		}
	}
	return 0, false
}
