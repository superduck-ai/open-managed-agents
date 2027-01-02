//go:build integration

package db

import (
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSandboxLifecycleIndexesMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("需要隔离 PostgreSQL，跳过不代表验收通过")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, 187); err != nil {
		t.Fatal(err)
	}

	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	const (
		orgUUID   = "91000000-0000-0000-0000-000000000001"
		wsUUID    = "91000000-0000-0000-0000-000000000002"
		envUUID   = "91000000-0000-0000-0000-000000000003"
		agentUUID = "91000000-0000-0000-0000-000000000004"
		keyUUID   = "91000000-0000-0000-0000-000000000005"
		idleID    = "f2000000-0000-0000-0000-000000000001"
		blockedID = "f2000000-0000-0000-0000-000000000002"
		cursorID  = "f0000000-0000-0000-0000-000000000000"
	)

	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot)
		SELECT md5('s-' || n)::uuid, 'sesn_' || n, $1, $2, $3, $4, 'env_1', $5, 'agent_1', 1, '{}'::jsonb FROM generate_series(1, 2000) n
		UNION ALL VALUES ($6::uuid, 'sesn_idle', $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_1', $5::uuid, 'agent_1', 1, '{}'::jsonb), ($7::uuid, 'sesn_blocked', $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_1', $5::uuid, 'agent_1', 1, '{}'::jsonb)`,
		orgUUID, wsUUID, keyUUID, envUUID, agentUUID, idleID, blockedID)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id, status, worker_status, idle_since, deleted_at)
		SELECT md5('c-' || n)::uuid, 'cs_' || n, $1, $2, md5('s-' || n)::uuid, 'sesn_' || n, $3, 'env_1',
			CASE WHEN n % 5 = 0 THEN 'active' ELSE 'terminated' END, CASE WHEN n % 5 = 0 THEN 'running' ELSE 'idle' END,
			CASE WHEN n % 5 = 0 THEN NULL ELSE NOW() - INTERVAL '48 hours' END, CASE WHEN n % 5 <> 0 AND n % 2 = 1 THEN NOW() - INTERVAL '1 hour' ELSE NULL END
		FROM generate_series(1, 2000) n
		UNION ALL VALUES ($4::uuid, 'cs_idle', $1::uuid, $2::uuid, $4::uuid, 'sesn_idle', $3::uuid, 'env_1', 'active', 'idle', NOW() - INTERVAL '48 hours', NULL::timestamptz), ($5::uuid, 'cs_blocked', $1::uuid, $2::uuid, $5::uuid, 'sesn_blocked', $3::uuid, 'env_1', 'active', 'idle', NOW() - INTERVAL '48 hours', NULL::timestamptz)`,
		orgUUID, wsUUID, envUUID, idleID, blockedID)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state)
		SELECT md5('w-' || n)::uuid, 'work_' || n, $1, $2, $3, 'env_1', md5('s-' || n)::uuid, CASE WHEN n % 5 = 0 THEN 'active' ELSE 'stopped' END FROM generate_series(1, 2000) n
		UNION ALL VALUES ($4::uuid, 'work_idle', $1::uuid, $2::uuid, $3::uuid, 'env_1', $4::uuid, 'active'), ($5::uuid, 'work_blocked', $1::uuid, $2::uuid, $3::uuid, 'env_1', $5::uuid, 'active')`,
		orgUUID, wsUUID, envUUID, idleID, blockedID)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO environment_sandboxes (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, template, provider_sandbox_id, state)
		SELECT md5('b-' || n)::uuid, 'sbx_' || n, $1, $2, $3, 'env_1', md5('w-' || n)::uuid, 'managed-agent-sandbox', 'prov_' || n, CASE WHEN n % 5 = 0 THEN 'running' ELSE 'stopped' END FROM generate_series(1, 2000) n
		UNION ALL VALUES ($4::uuid, 'sbx_idle', $1::uuid, $2::uuid, $3::uuid, 'env_1', $4::uuid, 'managed-agent-sandbox', 'prov_idle', 'running'), ($5::uuid, 'sbx_blocked', $1::uuid, $2::uuid, $3::uuid, 'env_1', $5::uuid, 'managed-agent-sandbox', 'prov_blocked', 'running')`,
		orgUUID, wsUUID, envUUID, idleID, blockedID)
	execMapperFixtureSQL(t, ctx, store, `
		INSERT INTO sandbox_tool_calls (organization_uuid, workspace_uuid, code_session_uuid, external_id, thread_id, worker_epoch, tool_name, state, deadline_at)
		SELECT $1, $2, $3, 'tc_' || n, 't1', 1, 'bash', 'succeeded', NOW() FROM generate_series(1, 2000) n
		UNION ALL VALUES ($1::uuid, $2::uuid, $4::uuid, 'tc_active', 't1', 1, 'bash', 'running', NOW() + INTERVAL '1 hour')`,
		orgUUID, wsUUID, idleID, blockedID)

	indexes := []string{
		"code_sessions_session_created_idx",
		"environment_sandboxes_reclaim_scan_idx",
		"sandbox_tool_calls_active_code_session_idx",
	}
	execMapperFixtureSQL(t, ctx, store, `CREATE INDEX code_sessions_session_created_idx ON code_sessions (uuid)`)

	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	creatingCutoff := time.Now().UTC().Add(-5 * time.Minute)
	for _, stage := range []string{"首次升级并替换残留索引", "回滚后重新升级"} {
		t.Run(stage, func(t *testing.T) {
			if _, err := provider.UpTo(ctx, 188); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				var valid bool
				if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, name).Scan(&valid); err != nil || !valid {
					t.Fatalf("索引 %s 无效：valid=%t %v", name, valid, err)
				}
			}
			if results, err := provider.UpTo(ctx, 188); err != nil || len(results) != 0 {
				t.Fatalf("重复升级应无变更：%d %v", len(results), err)
			}
			if _, err := provider.Down(ctx); err != nil {
				t.Fatal(err)
			}
			for _, name := range indexes {
				var removed bool
				if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, name).Scan(&removed); err != nil || !removed {
					t.Fatalf("回滚未移除索引 %s：removed=%t %v", name, removed, err)
				}
			}
		})
	}
	t.Run("当前 schema 候选查询计划", func(t *testing.T) {
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		currentIndexes := []string{
			"code_sessions_session_created_idx",
			"environment_sandboxes_reclaim_scan_v2_idx",
			"sandbox_tool_calls_active_code_session_idx",
		}
		for _, name := range currentIndexes {
			var valid bool
			if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, name).Scan(&valid); err != nil || !valid {
				t.Fatalf("索引 %s 无效：valid=%t %v", name, valid, err)
			}
		}
		execMapperFixtureSQL(t, ctx, store, `ANALYZE sessions, code_sessions, environment_work, environment_sandboxes, sandbox_tool_calls`)
		bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, cutoff, creatingCutoff, cursorID, 100, true)
		var plan string
		if err := database.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+bound.SQL, bound.Values()...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		for _, name := range currentIndexes {
			if !strings.Contains(plan, `"Index Name": "`+name+`"`) {
				t.Fatalf("ListCandidates 未使用索引 %s：%s", name, plan)
			}
		}
		rows, err := NewSandboxLifecycleMapper(store).ListCandidates(ctx, cutoff, creatingCutoff, cursorID, 100, true)
		if err != nil || len(rows) != 1 || rows[0].SandboxUUID != idleID {
			t.Fatalf("ListCandidates 结果不符合预期：%+v %v", rows, err)
		}
	})
	t.Run("200 回滚到 196 后重新升级", func(t *testing.T) {
		const pausedID = "f2000000-0000-0000-0000-000000000099"
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO environment_sandboxes (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, template, provider_sandbox_id, state, phase_state)
			VALUES ($1::uuid, 'sbx_paused_rb', $2::uuid, $3::uuid, $4::uuid, 'env_1', $5::uuid, 'tpl-rollback', 'prov_paused_rb', 'paused', 'paused')`,
			pausedID, orgUUID, wsUUID, envUUID, idleID)
		if _, err := provider.DownTo(ctx, 196); err != nil {
			t.Fatal(err)
		}
		var downgradedState string
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, pausedID).Scan(&downgradedState); err != nil || downgradedState != "running" {
			t.Fatalf("回滚到 196 后 paused 沙箱状态 = %q %v, want running", downgradedState, err)
		}
		for _, name := range []string{
			"environment_sandboxes_live_state_v1_idx",
			"environment_sandboxes_reclaim_scan_idx",
			"environment_sandboxes_template_live_v1_idx",
			"sandbox_tool_calls_active_code_session_idx",
		} {
			var valid bool
			if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, name).Scan(&valid); err != nil || !valid {
				t.Fatalf("回滚到 196 后旧索引 %s 无效：valid=%t %v", name, valid, err)
			}
		}
		for _, name := range []string{
			"environment_sandboxes_live_state_v2_idx",
			"environment_sandboxes_reclaim_scan_v2_idx",
			"environment_sandboxes_template_live_v2_idx",
		} {
			var removed bool
			if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, name).Scan(&removed); err != nil || !removed {
				t.Fatalf("回滚到 196 未移除索引 %s：removed=%t %v", name, removed, err)
			}
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"environment_sandboxes_live_state_v2_idx",
			"environment_sandboxes_reclaim_scan_v2_idx",
			"environment_sandboxes_template_live_v2_idx",
		} {
			var valid bool
			var def string
			if err := database.QueryRowContext(ctx, `SELECT i.indisvalid, pg_get_indexdef(i.indexrelid) FROM pg_index i WHERE i.indexrelid = $1::regclass`, name).Scan(&valid, &def); err != nil || !valid || !strings.Contains(def, "'paused'") {
				t.Fatalf("重新升级后索引 %s 不符合预期：valid=%t def=%q err=%v", name, valid, def, err)
			}
		}
		var sharedValid bool
		if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'sandbox_tool_calls_active_code_session_idx'::regclass`).Scan(&sharedValid); err != nil || !sharedValid {
			t.Fatalf("共享活跃调用索引无效：valid=%t %v", sharedValid, err)
		}
		var duplicateAbsent bool
		if err := database.QueryRowContext(ctx, `SELECT to_regclass('sandbox_tool_calls_active_session_v1_idx') IS NULL`).Scan(&duplicateAbsent); err != nil || !duplicateAbsent {
			t.Fatalf("不应存在重复活跃调用索引：absent=%t %v", duplicateAbsent, err)
		}
	})
	t.Run("过期端口保护允许暂停并拆分归因", func(t *testing.T) {
		mapper := NewEnvironmentSandboxMapper(store)
		codeSessionID := idleID
		params := environmentSandboxIdleTransitionParams{
			CodeSessionUUID:  &codeSessionID,
			OrganizationUUID: orgUUID,
			WorkspaceUUID:    wsUUID,
			SandboxUUID:      idleID,
			AllowedStates:    []string{"running"},
			NextState:        "paused",
			NextPhase:        SandboxPhasePaused,
		}

		execMapperFixtureSQL(t, ctx, store, `
			UPDATE environment_sandboxes
			SET state = 'running', phase_state = 'port_serving', phase_started_at = NOW() - INTERVAL '1 second',
			    port_protected_until = NOW() + INTERVAL '10 seconds', lease_expires_at = NOW() + INTERVAL '30 seconds',
			    pause_pending_until = NULL
			WHERE uuid = $1::uuid`, idleID)
		if _, err := mapper.TransitionIdleSandboxAtomic(ctx, params); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("active port_protected_until must block pause: err=%v", err)
		}

		execMapperFixtureSQL(t, ctx, store, `
			UPDATE environment_sandboxes
			SET port_protected_until = NULL, lease_expires_at = NOW() + INTERVAL '30 seconds'
			WHERE uuid = $1::uuid`, idleID)
		if _, err := mapper.TransitionIdleSandboxAtomic(ctx, params); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("legacy null port_protected_until with live lease must block pause: err=%v", err)
		}

		execMapperFixtureSQL(t, ctx, store, `
			UPDATE environment_sandboxes
			SET phase_started_at = NOW() - INTERVAL '2 seconds',
			    port_protected_until = NOW() - INTERVAL '1 second',
			    lease_expires_at = NOW() + INTERVAL '28 seconds'
			WHERE uuid = $1::uuid`, idleID)
		snapshot, err := mapper.TransitionIdleSandboxAtomic(ctx, params)
		if err != nil {
			t.Fatalf("expired port_protected_until with live general lease must allow pause: err=%v", err)
		}
		delta := snapshot.delta()
		if delta.PortServingMS <= 0 || delta.IdleRunningMS <= 0 || delta.PausedMS != 0 {
			t.Fatalf("expired port pause delta = %+v, want positive port_serving and idle_running with paused=0", delta)
		}

		execMapperFixtureSQL(t, ctx, store, `
			UPDATE environment_sandboxes
			SET state = 'running', phase_state = 'idle_running', phase_started_at = NOW() - INTERVAL '1 second',
			    port_protected_until = NULL, lease_expires_at = NOW() + INTERVAL '30 seconds', pause_pending_until = NULL
			WHERE uuid = $1::uuid`, idleID)
		execMapperFixtureSQL(t, ctx, store, `
			INSERT INTO sandbox_tool_calls (organization_uuid, workspace_uuid, code_session_uuid, external_id, thread_id, worker_epoch, tool_name, state, deadline_at, finalize_until)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'tc_finalizing_guard', 't1', 1, 'bash', 'finalizing', NOW() + INTERVAL '1 hour', NOW() + INTERVAL '5 minutes')`,
			orgUUID, wsUUID, idleID)
		if _, err := mapper.TransitionIdleSandboxAtomic(ctx, params); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("finalizing tool call must block idle pause: err=%v", err)
		}
		finalizingRows, err := NewSandboxLifecycleMapper(store).ListCandidates(ctx, cutoff, creatingCutoff, cursorID, 100, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range finalizingRows {
			if row.SandboxUUID == idleID {
				t.Fatalf("finalizing tool call must block idle reclaim candidate: %+v", row)
			}
		}
	})
}
