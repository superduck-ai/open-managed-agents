//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/superduck-ai/yourbatis"
)

func TestPerfSessionsOverviewAndListIndexesMigrationPostgres(t *testing.T) {
	ctx, database, provider, store := setupPerfMigrationTest(t, 191)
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
		FROM generate_series(1, 50) n`, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_ok_' || n, $1, $2, md5('ov-s-' || ((n % 50) + 1))::uuid, 'sesn_ov_' || ((n % 50) + 1), 'agent.message', '{"type":"agent.message"}'::jsonb, $3, $3
		FROM generate_series(1, 4000) n
		UNION ALL SELECT 'sevt_fail_idle', $1::uuid, $2::uuid, md5('ov-s-1')::uuid, 'sesn_ov_1', 'session.status_idle', '{"stop_reason":{"type":"retries_exhausted"}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL SELECT 'sevt_fail_err', $1::uuid, $2::uuid, md5('ov-s-2')::uuid, 'sesn_ov_2', 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb, $3::timestamptz, $3::timestamptz`,
		orgUUID, wsUUID, now)

	seedInvalidIndex(t, ctx, database, `CREATE UNIQUE INDEX CONCURRENTLY session_events_workspace_session_failures_v2_idx ON session_events (workspace_uuid)`, "session_events_workspace_session_failures_v2_idx")

	indexes := []string{
		"session_events_workspace_session_failures_v2_idx",
		"session_events_session_public_order_v1_idx",
		"deployments_workspace_agent_external_created_v1_idx",
		"environments_workspace_archived_created_v1_idx",
	}
	query := WorkspaceOverviewQuery{OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Start: now.Add(-time.Hour), End: now.Add(time.Hour), Timezone: "UTC"}
	dbHandle := &DB{mapperDB: store}

	runMigrationCycle(t, ctx, database, provider, 191, 192, indexes, func(t *testing.T) {
		execMapperFixtureSQL(t, ctx, store, `ANALYZE sessions, session_events, deployments, environments`)
		assertExplainUsesIndexes(t, ctx, database, buildWorkspaceOverviewMapperLoadOverview(yourbatis.DialectPostgres, query), "session_events_workspace_session_failures_v2_idx")
		overview, err := dbHandle.LoadWorkspaceOverview(ctx, query)
		if err != nil || len(overview.Buckets) != 1 || overview.Buckets[0].SessionCount != 50 || overview.Buckets[0].FailedSessionCount != 2 {
			t.Fatalf("LoadWorkspaceOverview() = (%+v, %v)", overview, err)
		}
	})
}

func TestPerfMigration193OverviewAndActiveSessionIndexesPostgres(t *testing.T) {
	ctx, database, provider, store := setupPerfMigrationTest(t, 192)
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
	execMapperFixtureSQL(t, ctx, store, `INSERT INTO organizations (uuid, name) SELECT md5('p193-other-org-' || n)::uuid, 'Other Org ' || n FROM generate_series(1, 5) n`)
	execMapperFixtureSQL(t, ctx, store, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name, is_default) SELECT md5('p193-other-ws-' || n)::uuid, 'wrkspc_other_' || n, md5('p193-other-org-' || n)::uuid, 'default', true FROM generate_series(1, 5) n`)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at, updated_at, archived_at)
		SELECT md5('p193-s-' || n)::uuid, 'sesn_193_' || n, $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_193', $5::uuid, 'agent_193', 1,
		       jsonb_build_object('name', 'Overview Agent', 'system', repeat('prompt ', 200)),
		       $6::timestamptz - (n || ' seconds')::interval, $6::timestamptz - (n || ' seconds')::interval,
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
		       $6::timestamptz - ((n % 3) || ' days')::interval - (n || ' seconds')::interval, NULL
		FROM generate_series(1, 200) n`, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_193_ok_' || n, $1::uuid, $2::uuid, md5('p193-s-' || ((n % 500) + 1))::uuid, 'sesn_193_' || ((n % 500) + 1), 'agent.message', '{"type":"agent.message"}'::jsonb, $3::timestamptz, $3::timestamptz
		FROM generate_series(1, 3000) n
		UNION ALL SELECT 'sevt_193_fail_1', $1::uuid, $2::uuid, md5('p193-s-1')::uuid, 'sesn_193_1', 'session.status_idle', '{"stop_reason":{"type":"retries_exhausted"}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL SELECT 'sevt_193_fail_2', $1::uuid, $2::uuid, md5('p193-s-2')::uuid, 'sesn_193_2', 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb, $3::timestamptz, $3::timestamptz
		UNION ALL SELECT 'sevt_193_mb_fail_' || n, $1::uuid, $2::uuid, md5('p193-mb-' || n)::uuid, 'sesn_193_mb_' || n, 'session.error', '{"error":{"retry_status":{"type":"terminal"}}}'::jsonb,
		       $3::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval), $3::timestamptz - (((((n % 4) + 1) * 24) || ' hours')::interval)
		FROM generate_series(1, 8) n`, orgUUID, wsUUID, now)

	seedInvalidIndex(t, ctx, database, `CREATE UNIQUE INDEX CONCURRENTLY sessions_workspace_overview_v1_idx ON sessions (workspace_uuid)`, "sessions_workspace_overview_v1_idx")

	indexes := []string{
		"sessions_workspace_overview_v1_idx",
		"session_events_workspace_failures_window_v1_idx",
		"sessions_workspace_active_updated_v1_idx",
		"sessions_workspace_active_created_v1_idx",
	}
	query := WorkspaceOverviewQuery{OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Start: now.Add(-2 * time.Hour), End: now.Add(time.Hour), Timezone: "UTC"}
	dbHandle := &DB{mapperDB: store}

	runMigrationCycle(t, ctx, database, provider, 192, 196, indexes, func(t *testing.T) {
		execMapperFixtureSQL(t, ctx, store, `VACUUM ANALYZE sessions, session_events, agents`)
		overviewBound := buildWorkspaceOverviewMapperLoadOverview(yourbatis.DialectPostgres, query)
		wantOverviewIndexes := []string{"sessions_workspace_overview_v1_idx", "session_events_workspace_failures_window_v1_idx", "sessions_uuid_key"}
		assertExplainUsesIndexes(t, ctx, database, overviewBound, wantOverviewIndexes...)
		assertOverviewGenericPlan(t, ctx, database, overviewBound.SQL, WorkspaceOverviewQuery{
			OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Start: now.Add(-5 * 24 * time.Hour), End: now.Add(time.Hour), Timezone: "UTC",
		}, wantOverviewIndexes...)
		assertExplainUsesIndexes(t, ctx, database, buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
			WorkspaceUUID: wsUUID, Limit: 15, Order: "desc", SortBy: SessionSortByUpdatedAt,
		})), "sessions_workspace_active_updated_v1_idx")
		assertExplainUsesIndexes(t, ctx, database, buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
			WorkspaceUUID: wsUUID, Limit: 20, Order: "desc", SortBy: SessionSortByCreatedAt,
		})), "sessions_workspace_active_created_v1_idx")

		overview, err := dbHandle.LoadWorkspaceOverview(ctx, query)
		if err != nil || overview.AgentCount != 1 || len(overview.Buckets) != 1 || overview.Buckets[0].SessionCount != 500 || overview.Buckets[0].FailedSessionCount != 2 {
			t.Fatalf("LoadWorkspaceOverview() = (%+v, %v)", overview, err)
		}

		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status, created_at, updated_at)
			VALUES (md5('p193-t-201')::uuid, 'sthr_193_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', '{}'::jsonb, 'idle', $3, $3) ON CONFLICT (uuid) DO NOTHING`, orgUUID, wsUUID, now)
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
			VALUES ('sevt_193_run_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', md5('p193-t-201')::uuid, 'sthr_193_201', 'session.thread_status_running', '{"session_thread_id":"sthr_193_201"}'::jsonb, $3::timestamptz - interval '30 seconds', $3::timestamptz - interval '30 seconds'),
			       ('sevt_193_idle_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', md5('p193-t-201')::uuid, 'sthr_193_201', 'session.thread_status_idle', '{"session_thread_id":"sthr_193_201"}'::jsonb, $3::timestamptz - interval '12 seconds', $3::timestamptz - interval '12 seconds')
			ON CONFLICT (workspace_uuid, external_id) DO NOTHING`, orgUUID, wsUUID, now)
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
			VALUES (md5('p193-r-201')::uuid, 'sesrsc_193_201', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', 'github_repository', 'https://github.com/example/repo', '/workspace/repo', $3, $3) ON CONFLICT (uuid) DO NOTHING`, orgUUID, wsUUID, now)

		pageParams := ListSessionsPageParams{WorkspaceUUID: wsUUID, Limit: 2, Order: "desc", SortBy: SessionSortByUpdatedAt}
		sessionsPage, hasMore, err := dbHandle.ListSessionsPage(ctx, pageParams)
		if err != nil || !hasMore || len(sessionsPage) != 2 || sessionsPage[0].ExternalID != "sesn_193_201" || !sessionsPage[0].HasPublicResources || sessionsPage[1].HasPublicResources {
			t.Fatalf("ListSessionsPage() = (%+v, hasMore=%t, err=%v)", sessionsPage, hasMore, err)
		}
		single, found, err := dbHandle.GetSession(ctx, wsUUID, "sesn_193_201")
		if err != nil || !found || string(sessionsPage[0].Stats) != string(single.Stats) || string(sessionsPage[0].Usage) != string(single.Usage) {
			t.Fatalf("ListPage activity diverged from GetSession: list=(%s,%s) get=(%s,%s) found=%t err=%v", sessionsPage[0].Stats, sessionsPage[0].Usage, single.Stats, single.Usage, found, err)
		}

		execMapperFixtureSQL(t, ctx, store, `DELETE FROM session_resources WHERE workspace_uuid = $1 AND external_id IN ('sesrsc_193_201', 'sesrsc_193_202')`, wsUUID)
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
			VALUES (md5('p193-r-202')::uuid, 'sesrsc_193_202', $1, $2, md5('p193-s-202')::uuid, 'sesn_193_202', 'github_repository', 'https://github.com/example/repo', '/workspace/repo', $3, $3)`, orgUUID, wsUUID, now)
		interleavedPage, _, err := dbHandle.ListSessionsPage(ctx, pageParams)
		if err != nil || len(interleavedPage) != 2 || interleavedPage[0].HasPublicResources || !interleavedPage[1].HasPublicResources {
			t.Fatalf("interleaved initial page = (%+v, %v), want [false, true]", interleavedPage, err)
		}
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, github_repository_url, mount_path, created_at, updated_at)
			VALUES (md5('p193-r-201-new')::uuid, 'sesrsc_193_201_new', $1, $2, md5('p193-s-201')::uuid, 'sesn_193_201', 'github_repository', 'https://github.com/example/repo-a', '/workspace/repo-a', $3, $3)`, orgUUID, wsUUID, now)
		execMapperFixtureSQL(t, ctx, store, `UPDATE session_resources SET deleted_at = $2 WHERE workspace_uuid = $1 AND external_id = 'sesrsc_193_202'`, wsUUID, now)
		interleavedResources, err := dbHandle.ListSessionResourcesBySessionUUIDs(ctx, wsUUID, []string{interleavedPage[0].UUID, interleavedPage[1].UUID})
		if err != nil || len(interleavedResources[interleavedPage[0].UUID]) != 1 || len(interleavedResources[interleavedPage[1].UUID]) != 0 {
			t.Fatalf("interleaved batch resources = (%+v, %v), want (1, 0)", interleavedResources, err)
		}
		execMapperFixtureSQL(t, ctx, store, `DELETE FROM session_resources WHERE workspace_uuid = $1 AND external_id IN ('sesrsc_193_201_new', 'sesrsc_193_202')`, wsUUID)
	})
}

func setupPerfMigrationTest(t *testing.T, baseVersion int64) (context.Context, *sql.DB, *goose.Provider, *yourbatis.DB) {
	t.Helper()
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is required")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, baseVersion); err != nil {
		t.Fatal(err)
	}
	return ctx, database, provider, yourbatis.NewDB(database, yourbatis.DialectPostgres)
}

func seedInvalidIndex(t *testing.T, ctx context.Context, database *sql.DB, createSQL, indexName string) {
	t.Helper()
	if _, err := database.ExecContext(ctx, createSQL); err == nil {
		t.Fatalf("expected invalid index build for %s to fail", indexName)
	}
	var valid bool
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, indexName).Scan(&valid); err != nil || valid {
		t.Fatalf("expected invalid index %s: valid=%t err=%v", indexName, valid, err)
	}
}

func runMigrationCycle(t *testing.T, ctx context.Context, database *sql.DB, provider *goose.Provider, downToVersion, upToVersion int64, indexes []string, verify func(*testing.T)) {
	t.Helper()
	for _, stage := range []string{"recover invalid index on initial upgrade", "re-upgrade after rollback"} {
		t.Run(stage, func(t *testing.T) {
			if _, err := provider.UpTo(ctx, upToVersion); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				assertIndexValidity(t, ctx, database, name, true)
			}
			verify(t)
			if results, err := provider.UpTo(ctx, upToVersion); err != nil || len(results) != 0 {
				t.Fatalf("re-applying migrations through %d should be no-op: results=%d err=%v", upToVersion, len(results), err)
			}
			if _, err := provider.DownTo(ctx, downToVersion); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				assertIndexAbsent(t, ctx, database, name)
			}
		})
	}
}

func TestPerfSplitMigrations193To196UpgradeStatesPostgres(t *testing.T) {
	migration192Indexes := []string{
		"session_events_workspace_session_failures_v2_idx",
		"session_events_session_public_order_v1_idx",
		"deployments_workspace_agent_external_created_v1_idx",
		"environments_workspace_archived_created_v1_idx",
	}
	splitIndexes := []string{
		"sessions_workspace_overview_v1_idx",
		"session_events_workspace_failures_window_v1_idx",
		"sessions_workspace_active_updated_v1_idx",
		"sessions_workspace_active_created_v1_idx",
	}

	t.Run("scenario_a_uat_residual_invalid_indexes", func(t *testing.T) {
		ctx, database, provider, store := setupPerfMigrationTest(t, 192)
		seedDuplicateWorkspaceSessionsForInvalidIndexes(t, ctx, store)

		if _, err := database.ExecContext(ctx, `
			CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_failures_window_v1_idx
				ON session_events (workspace_uuid, organization_uuid, created_at, session_uuid)
				WHERE deleted_at IS NULL
				  AND (
					  (event_type = 'session.status_idle' AND payload->'stop_reason'->>'type' = 'retries_exhausted')
					  OR (event_type = 'session.error' AND payload->'error'->'retry_status'->>'type' IN ('exhausted', 'terminal'))
				  )`); err != nil {
			t.Fatalf("seed valid failure window index: %v", err)
		}
		for _, idx := range []string{
			"sessions_workspace_overview_v1_idx",
			"sessions_workspace_active_updated_v1_idx",
			"sessions_workspace_active_created_v1_idx",
		} {
			seedInvalidIndex(t, ctx, database, `CREATE UNIQUE INDEX CONCURRENTLY `+idx+` ON sessions (workspace_uuid)`, idx)
		}

		assertGooseVersion(t, ctx, database, provider, 192)
		assertIndexValidity(t, ctx, database, "session_events_workspace_failures_window_v1_idx", true)
		assertIndexValidity(t, ctx, database, "sessions_workspace_overview_v1_idx", false)
		assertIndexValidity(t, ctx, database, "sessions_workspace_active_updated_v1_idx", false)
		assertIndexValidity(t, ctx, database, "sessions_workspace_active_created_v1_idx", false)

		if err := runGooseMigrations(ctx, database); err != nil {
			t.Fatalf("runGooseMigrations() from UAT residual state: %v", err)
		}

		assertGooseVersion(t, ctx, database, provider, 196)
		assertGooseVersionsApplied(t, ctx, database, 193, 194, 195, 196)
		assertSplit193To196IndexDefinitions(t, ctx, database)
	})

	t.Run("scenario_b_fat_combined_00193_already_applied", func(t *testing.T) {
		ctx, database, provider, _ := setupPerfMigrationTest(t, 192)
		legacy00193Statements := []string{
			`DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_overview_v1_idx`,
			`CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_overview_v1_idx
				ON sessions (workspace_uuid, organization_uuid, created_at)
				INCLUDE (uuid, agent_uuid, agent_external_id)
				WHERE deleted_at IS NULL`,
			`DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_failures_window_v1_idx`,
			`CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_failures_window_v1_idx
				ON session_events (workspace_uuid, organization_uuid, created_at, session_uuid)
				WHERE deleted_at IS NULL
				  AND (
					  (event_type = 'session.status_idle' AND payload->'stop_reason'->>'type' = 'retries_exhausted')
					  OR (event_type = 'session.error' AND payload->'error'->'retry_status'->>'type' IN ('exhausted', 'terminal'))
				  )`,
			`DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_updated_v1_idx`,
			`CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_active_updated_v1_idx
				ON sessions (workspace_uuid, updated_at DESC, uuid DESC)
				WHERE deleted_at IS NULL AND archived_at IS NULL`,
			`DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_created_v1_idx`,
			`CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_active_created_v1_idx
				ON sessions (workspace_uuid, created_at DESC, uuid DESC)
				WHERE deleted_at IS NULL AND archived_at IS NULL`,
		}
		for _, stmt := range legacy00193Statements {
			if _, err := database.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("apply legacy combined 00193 statement: %v", err)
			}
		}
		if _, err := database.ExecContext(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (193, true)`); err != nil {
			t.Fatalf("record legacy 00193 version: %v", err)
		}

		assertGooseVersion(t, ctx, database, provider, 193)
		assertSplit193To196IndexDefinitions(t, ctx, database)

		if err := runGooseMigrations(ctx, database); err != nil {
			t.Fatalf("runGooseMigrations() from FAT v193 state: %v", err)
		}

		assertGooseVersion(t, ctx, database, provider, 196)
		assertGooseVersionsApplied(t, ctx, database, 193, 194, 195, 196)
		assertSplit193To196IndexDefinitions(t, ctx, database)

		if err := runGooseMigrations(ctx, database); err != nil {
			t.Fatalf("idempotent re-run of runGooseMigrations(): %v", err)
		}
		assertGooseVersion(t, ctx, database, provider, 196)
	})

	t.Run("scenario_c_pro_fresh_upgrade_and_rollback_symmetry", func(t *testing.T) {
		ctx, database, provider, _ := setupPerfMigrationTest(t, 191)
		assertGooseVersion(t, ctx, database, provider, 191)
		for _, name := range append(append([]string{}, migration192Indexes...), splitIndexes...) {
			assertIndexAbsent(t, ctx, database, name)
		}

		if err := runGooseMigrations(ctx, database); err != nil {
			t.Fatalf("runGooseMigrations() from v191 fresh state: %v", err)
		}

		assertGooseVersion(t, ctx, database, provider, 196)
		assertGooseVersionsApplied(t, ctx, database, 192, 193, 194, 195, 196)
		for _, name := range migration192Indexes {
			assertIndexValidity(t, ctx, database, name, true)
		}
		assertSplit193To196IndexDefinitions(t, ctx, database)

		if _, err := provider.DownTo(ctx, 192); err != nil {
			t.Fatalf("provider.DownTo(192): %v", err)
		}
		assertGooseVersion(t, ctx, database, provider, 192)
		for _, name := range splitIndexes {
			assertIndexAbsent(t, ctx, database, name)
		}
		for _, name := range migration192Indexes {
			assertIndexValidity(t, ctx, database, name, true)
		}

		if err := runGooseMigrations(ctx, database); err != nil {
			t.Fatalf("re-upgrade runGooseMigrations() after rollback: %v", err)
		}
		assertGooseVersion(t, ctx, database, provider, 196)
		for _, name := range migration192Indexes {
			assertIndexValidity(t, ctx, database, name, true)
		}
		assertSplit193To196IndexDefinitions(t, ctx, database)
	})
}

func seedDuplicateWorkspaceSessionsForInvalidIndexes(t *testing.T, ctx context.Context, store *yourbatis.DB) {
	t.Helper()
	const (
		orgUUID   = "94000000-0000-0000-0000-000000000001"
		wsUUID    = "94000000-0000-0000-0000-000000000002"
		envUUID   = "94000000-0000-0000-0000-000000000003"
		agentUUID = "94000000-0000-0000-0000-000000000004"
		keyUUID   = "94000000-0000-0000-0000-000000000005"
	)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at, updated_at)
		SELECT md5('split-s-' || n)::uuid, 'sesn_split_' || n, $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_split', $5::uuid, 'agent_split', 1, '{}'::jsonb, $6::timestamptz, $6::timestamptz
		FROM generate_series(1, 2) n`, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
}

func assertIndexValidity(t *testing.T, ctx context.Context, database *sql.DB, indexName string, wantValid bool) {
	t.Helper()
	var valid bool
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, indexName).Scan(&valid); err != nil {
		t.Fatalf("inspect index %s validity: %v", indexName, err)
	}
	if valid != wantValid {
		t.Fatalf("index %s indisvalid = %t, want %t", indexName, valid, wantValid)
	}
}

func assertIndexAbsent(t *testing.T, ctx context.Context, database *sql.DB, indexName string) {
	t.Helper()
	var removed bool
	if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, indexName).Scan(&removed); err != nil || !removed {
		t.Fatalf("expected index %s to be absent: removed=%t err=%v", indexName, removed, err)
	}
}

func assertGooseVersion(t *testing.T, ctx context.Context, database *sql.DB, provider *goose.Provider, want int64) {
	t.Helper()
	gotProvider, err := provider.GetDBVersion(ctx)
	if err != nil {
		t.Fatalf("provider.GetDBVersion(): %v", err)
	}
	if gotProvider != want {
		t.Fatalf("provider.GetDBVersion() = %d, want %d", gotProvider, want)
	}
	var gotSQL int64
	if err := database.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&gotSQL); err != nil {
		t.Fatalf("query goose_db_version max applied: %v", err)
	}
	if gotSQL != want {
		t.Fatalf("goose_db_version max applied = %d, want %d", gotSQL, want)
	}
}

func assertGooseVersionsApplied(t *testing.T, ctx context.Context, database *sql.DB, versions ...int64) {
	t.Helper()
	for _, version := range versions {
		var applied bool
		if err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)`, version).Scan(&applied); err != nil || !applied {
			t.Fatalf("goose_db_version version %d applied = (%t, %v), want true", version, applied, err)
		}
	}
}

func assertSplit193To196IndexDefinitions(t *testing.T, ctx context.Context, database *sql.DB) {
	t.Helper()
	var schema string
	if err := database.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatalf("query current_schema(): %v", err)
	}
	expected := map[string]string{
		"sessions_workspace_overview_v1_idx":              "CREATE INDEX sessions_workspace_overview_v1_idx ON " + schema + ".sessions USING btree (workspace_uuid, organization_uuid, created_at) INCLUDE (uuid, agent_uuid, agent_external_id) WHERE (deleted_at IS NULL)",
		"session_events_workspace_failures_window_v1_idx": "CREATE INDEX session_events_workspace_failures_window_v1_idx ON " + schema + ".session_events USING btree (workspace_uuid, organization_uuid, created_at, session_uuid) WHERE ((deleted_at IS NULL) AND (((event_type = 'session.status_idle'::text) AND (((payload -> 'stop_reason'::text) ->> 'type'::text) = 'retries_exhausted'::text)) OR ((event_type = 'session.error'::text) AND ((((payload -> 'error'::text) -> 'retry_status'::text) ->> 'type'::text) = ANY (ARRAY['exhausted'::text, 'terminal'::text])))))",
		"sessions_workspace_active_updated_v1_idx":        "CREATE INDEX sessions_workspace_active_updated_v1_idx ON " + schema + ".sessions USING btree (workspace_uuid, updated_at DESC, uuid DESC) WHERE ((deleted_at IS NULL) AND (archived_at IS NULL))",
		"sessions_workspace_active_created_v1_idx":        "CREATE INDEX sessions_workspace_active_created_v1_idx ON " + schema + ".sessions USING btree (workspace_uuid, created_at DESC, uuid DESC) WHERE ((deleted_at IS NULL) AND (archived_at IS NULL))",
	}
	for name, wantDef := range expected {
		assertIndexValidity(t, ctx, database, name, true)
		var gotDef string
		if err := database.QueryRowContext(ctx, `SELECT pg_get_indexdef($1::regclass)`, name).Scan(&gotDef); err != nil {
			t.Fatalf("pg_get_indexdef(%s): %v", name, err)
		}
		if gotDef != wantDef {
			t.Fatalf("pg_get_indexdef(%s) =\n  %s\nwant:\n  %s", name, gotDef, wantDef)
		}
	}
}

func assertExplainUsesIndexes(t *testing.T, ctx context.Context, database *sql.DB, bound yourbatis.BoundSQL, wantIndexes ...string) {
	t.Helper()
	var plan string
	if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+bound.SQL, bound.Values()...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	for _, idx := range wantIndexes {
		if !strings.Contains(plan, `"Index Name": "`+idx+`"`) {
			t.Fatalf("plan did not use %s: %s", idx, plan)
		}
	}
}

func assertOverviewGenericPlan(t *testing.T, ctx context.Context, database *sql.DB, querySQL string, q WorkspaceOverviewQuery, wantIndexes ...string) {
	t.Helper()
	conn, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.ExecContext(ctx, `DEALLOCATE overview_generic_check`)
		_, _ = conn.ExecContext(ctx, `RESET plan_cache_mode`)
	}()
	if _, err := conn.ExecContext(ctx, `PREPARE overview_generic_check (uuid, uuid, timestamptz, timestamptz, text, uuid, uuid, timestamptz, timestamptz, text, uuid, uuid, timestamptz, timestamptz, uuid, uuid, uuid, uuid, uuid) AS `+querySQL); err != nil {
		t.Fatal(err)
	}
	start, end := q.Start.Format(time.RFC3339), q.End.Format(time.RFC3339)
	args := []string{
		q.OrganizationUUID, q.WorkspaceUUID, start, end, q.Timezone,
		q.OrganizationUUID, q.WorkspaceUUID, start, end, q.Timezone,
		q.OrganizationUUID, q.WorkspaceUUID, start, end,
		q.WorkspaceUUID, q.WorkspaceUUID, q.OrganizationUUID, q.WorkspaceUUID, q.OrganizationUUID,
	}
	var genericPlan string
	if err := conn.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE overview_generic_check('`+strings.Join(args, `','`)+`')`).Scan(&genericPlan); err != nil {
		t.Fatal(err)
	}
	for _, idx := range wantIndexes {
		if !strings.Contains(genericPlan, `"Index Name": "`+idx+`"`) {
			t.Fatalf("generic plan did not use %s: %s", idx, genericPlan)
		}
	}
	if loops, found := findPlanCTEScanActualLoops(t, genericPlan, "daily_failures"); !found || loops != 1 {
		t.Fatalf("daily_failures CTE Scan Actual Loops = (%d, found=%t), want (1, true): %s", loops, found, genericPlan)
	}
}

type explainPlanNode struct {
	NodeType    string            `json:"Node Type"`
	CTEName     string            `json:"CTE Name"`
	ActualLoops int               `json:"Actual Loops"`
	Plans       []explainPlanNode `json:"Plans"`
}

func findPlanCTEScanActualLoops(t *testing.T, planJSON, cteName string) (int, bool) {
	t.Helper()
	var docs []struct {
		Plan explainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(planJSON), &docs); err != nil {
		t.Fatalf("unmarshal EXPLAIN JSON: %v", err)
	}
	var walk func(explainPlanNode) (int, bool)
	walk = func(n explainPlanNode) (int, bool) {
		if n.NodeType == "CTE Scan" && n.CTEName == cteName {
			return n.ActualLoops, true
		}
		for _, child := range n.Plans {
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
