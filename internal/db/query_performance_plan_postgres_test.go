//go:build integration

package db

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type queryPlanNode struct {
	NodeType     string          `json:"Node Type"`
	RelationName string          `json:"Relation Name"`
	IndexName    string          `json:"Index Name"`
	ActualRows   float64         `json:"Actual Rows"`
	ActualLoops  float64         `json:"Actual Loops"`
	RowsRemoved  float64         `json:"Rows Removed by Filter"`
	Plans        []queryPlanNode `json:"Plans"`
}

func collectQueryPlanSummary(root queryPlanNode) (seqScans []string, indexes []string, hasSort bool, removed float64) {
	var walk func(queryPlanNode)
	walk = func(n queryPlanNode) {
		loops := max(n.ActualLoops, 1)
		removed += n.RowsRemoved * loops
		switch n.NodeType {
		case "Seq Scan":
			if n.RelationName != "" {
				seqScans = append(seqScans, n.RelationName)
			}
		case "Index Scan", "Index Only Scan", "Bitmap Index Scan":
			if n.IndexName != "" {
				indexes = append(indexes, n.IndexName)
			}
		case "Sort":
			hasSort = true
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(root)
	return seqScans, indexes, hasSort, removed
}

func explainAnalyzeJSONPlan(t *testing.T, query string, args []any, exec func(string, ...any) ([]byte, error)) queryPlanNode {
	t.Helper()
	raw, err := exec("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN ANALYZE failed: %v\nSQL: %s", err, query)
	}
	var envelopes []struct {
		Plan queryPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &envelopes); err != nil || len(envelopes) == 0 {
		t.Fatalf("decode EXPLAIN JSON: %v", err)
	}
	return envelopes[0].Plan
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestBatch1QueryPerformancePlansPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}

	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	for _, idxName := range []string{
		"sandbox_tool_calls_active_due_idx",
		"harness_turns_session_thread_idx",
		"code_session_internal_events_range_idx",
		"code_session_internal_events_compaction_session_idx",
	} {
		var valid bool
		if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, idxName).Scan(&valid); err != nil || !valid {
			t.Fatalf("expected valid index %s: valid=%t err=%v", idxName, valid, err)
		}
	}
	for _, dropped := range []string{
		"harness_tool_calls_batch_idx",
		"message_batch_requests_batch_index_v2_idx",
	} {
		var absent bool
		if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, dropped).Scan(&absent); err != nil || !absent {
			t.Fatalf("expected redundant index %s to be dropped: absent=%t err=%v", dropped, absent, err)
		}
	}

	queryExplain := func(sqlText string, args ...any) ([]byte, error) {
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var raw []byte
		err = tx.QueryRowContext(ctx, sqlText, args...).Scan(&raw)
		return raw, err
	}

	const (
		orgUUID  = "a1000000-0000-4000-8000-000000000001"
		wsUUID   = "a2000000-0000-4000-8000-000000000001"
		envUUID  = "a3000000-0000-4000-8000-000000000001"
		sessUUID = "a4000000-0000-4000-8000-000000000001"
		codeUUID = "a5000000-0000-4000-8000-000000000001"
		thrdUUID = "a6000000-0000-4000-8000-000000000001"
	)

	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Plan Test Org')`, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'wrk_plan', $2, 'Plan WS')`, wsUUID, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, 'env_plan', $2, $3, 'Env', '{"type":"cloud"}'::jsonb)`, envUUID, orgUUID, wsUUID)
	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status) VALUES ($1, 'sesn_plan', $2, $3, $4, 'env_plan', gen_random_uuid(), 'agent_plan', 1, '{}'::jsonb, 'idle')`, sessUUID, orgUUID, wsUUID, envUUID)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq) VALUES ($1, 'thrd_plan', 'sesn_plan', $2, $3, $4, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0)`, thrdUUID, orgUUID, wsUUID, sessUUID)
	execClaimTest(t, ctx, database, `INSERT INTO code_sessions (uuid, external_id, session_external_id, environment_external_id, work_dir, permission_mode, model, organization_uuid, workspace_uuid, session_uuid, environment_uuid, status, metadata, connection_status, current_worker_epoch, worker_binding, worker_status, worker_external_metadata, last_internal_sequence_num, worker_turn_started, worker_claim_attempts) VALUES ($1, 'cse_plan', 'sesn_plan', 'env_plan', '/workspace', 'default', 'claude', $2, $3, $4, $5, 'active', '{}'::jsonb, 'disconnected', 1, '{}'::jsonb, 'idle', '{}'::jsonb, 0, false, 0)`, codeUUID, orgUUID, wsUUID, sessUUID, envUUID)

	t.Run("FileMapper.ListFilesPage uses row-value cursor index range and preserves tied timestamps", func(t *testing.T) {
		baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		execClaimTest(t, ctx, database, `
			INSERT INTO files (
				uuid, external_id, workspace_uuid, filename, mime_type, size_bytes, sha256,
				s3_bucket, s3_key, downloadable, scope_type, metadata, authorization_metadata, tags, created_at
			)
			SELECT
				('b0000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
				'file_plan_' || n,
				$1::uuid,
				'f_' || n || '.txt',
				'text/plain',
				16,
				lpad(to_hex(n), 64, '0'),
				'files',
				'files/plan/' || n,
				true,
				'workspace',
				'{}'::jsonb,
				'{}'::jsonb,
				ARRAY[]::text[],
				$2::timestamptz + ((n / 5) || ' seconds')::interval
			FROM generate_series(1, 10000) n
		`, wsUUID, baseTime)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE files`)

		cursorTime := baseTime.Add(1000 * time.Second)
		cursorUUID := "b0000000-0000-4000-8000-000000005002"
		params := fileMapperListParams{
			WorkspaceUUID:   wsUUID,
			HasCursor:       true,
			CursorCreatedAt: cursorTime,
			CursorUUID:      cursorUUID,
			Limit:           20,
		}
		bound := buildFileMapperListFilesPage(yourbatis.DialectPostgres, params)
		plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
		seqScans, indexes, _, removed := collectQueryPlanSummary(plan)
		if !containsString(indexes, "files_workspace_created_v3_idx") {
			t.Fatalf("expected files_workspace_created_v3_idx, got indexes=%v seqScans=%v", indexes, seqScans)
		}
		if removed > 100 {
			t.Fatalf("expected row-value cursor to avoid heavy filtering, got removed=%.0f", removed)
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		mapper := NewFileMapper(store)
		afterRows, err := mapper.ListFilesPage(ctx, params)
		if err != nil || len(afterRows) != 20 {
			t.Fatalf("after page rows=%d err=%v", len(afterRows), err)
		}
		last := afterRows[len(afterRows)-1]
		beforeParams := params
		beforeParams.Before = true
		beforeParams.CursorCreatedAt = last.CreatedAt
		beforeParams.CursorUUID = last.UUID
		beforeRows, err := mapper.ListFilesPage(ctx, beforeParams)
		if err != nil || len(beforeRows) != 20 {
			t.Fatalf("before page rows=%d err=%v", len(beforeRows), err)
		}
		if beforeRows[0].UUID != afterRows[len(afterRows)-2].UUID {
			t.Fatalf("before/after pagination mismatch on tied timestamps: got %s want %s", beforeRows[0].UUID, afterRows[len(afterRows)-2].UUID)
		}
	})

	t.Run("SandboxToolCallMapper.ClaimDue scans only active partial index and respects state boundaries", func(t *testing.T) {
		var dbNow time.Time
		if err := database.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `
			INSERT INTO sandbox_tool_calls (
				uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid,
				thread_id, worker_epoch, attempt, tool_name, state, deadline_at, lease_expires_at,
				finalize_timeout_ms, created_at, updated_at
			)
			SELECT
				gen_random_uuid(),
				'stc_hist_' || n,
				$1::uuid,
				$2::uuid,
				$3::uuid,
				'thrd_plan',
				1,
				1,
				'bash',
				'succeeded',
				$4::timestamptz - (n || ' seconds')::interval,
				$4::timestamptz - (n || ' seconds')::interval,
				5000,
				$4::timestamptz,
				$4::timestamptz
			FROM generate_series(1, 20000) n
		`, orgUUID, wsUUID, codeUUID, dbNow)
		execClaimTest(t, ctx, database, `
			INSERT INTO sandbox_tool_calls (
				uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid,
				thread_id, worker_epoch, attempt, tool_name, state, deadline_at, lease_expires_at,
				oauth_wait_started_at, stop_grace_until, finalize_timeout_ms, created_at, updated_at
			) VALUES
				(gen_random_uuid(), 'stc_pending_due', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'pending', $4::timestamptz - interval '5 seconds', NULL, NULL, NULL, 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_dispatched_lease_due', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'dispatched', $4::timestamptz + interval '5 minutes', $4::timestamptz - interval '1 second', NULL, NULL, 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_running_grace_29s', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'running', $4::timestamptz + interval '5 minutes', $4::timestamptz - interval '29 seconds', NULL, NULL, 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_running_grace_30s', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'running', $4::timestamptz + interval '5 minutes', $4::timestamptz - interval '30 seconds', NULL, NULL, 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_running_oauth_wait', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'running', $4::timestamptz - interval '5 seconds', $4::timestamptz + interval '1 minute', $4::timestamptz - interval '1 minute', NULL, 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_cancel_stop_grace_due', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'cancel_requested', $4::timestamptz + interval '5 minutes', $4::timestamptz + interval '1 minute', NULL, $4::timestamptz - interval '1 second', 5000, $4::timestamptz, $4::timestamptz),
				(gen_random_uuid(), 'stc_cancel_lease_29s', $1::uuid, $2::uuid, $3::uuid, 'thrd_plan', 1, 1, 'bash', 'cancel_requested', $4::timestamptz + interval '5 minutes', $4::timestamptz - interval '29 seconds', NULL, $4::timestamptz + interval '1 minute', 5000, $4::timestamptz, $4::timestamptz)
		`, orgUUID, wsUUID, codeUUID, dbNow)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE sandbox_tool_calls`)

		for _, tc := range []struct {
			name string
			at   time.Time
		}{
			{name: "due rows", at: dbNow},
			{name: "empty poll", at: dbNow.Add(-1 * time.Hour)},
		} {
			bound := buildSandboxToolCallMapperClaimDue(yourbatis.DialectPostgres, tc.at, tc.at.Add(-sandboxToolCallLeaseGrace), 10)
			plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
			seqScans, indexes, _, removed := collectQueryPlanSummary(plan)
			if containsString(seqScans, "sandbox_tool_calls") {
				t.Fatalf("%s unexpectedly seq-scanned sandbox_tool_calls", tc.name)
			}
			if !containsString(indexes, "sandbox_tool_calls_active_due_idx") {
				t.Fatalf("%s expected sandbox_tool_calls_active_due_idx, got %v", tc.name, indexes)
			}
			if removed > 50 {
				t.Fatalf("%s scanned too many filtered rows: %.0f", tc.name, removed)
			}
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		claimed, err := NewSandboxToolCallMapper(store).ClaimDue(ctx, dbNow, dbNow.Add(-sandboxToolCallLeaseGrace), 20)
		if err != nil {
			t.Fatalf("ClaimDue() error = %v", err)
		}
		got := make(map[string]bool, len(claimed))
		for _, row := range claimed {
			got[row.ExternalID] = true
		}
		wantDue := []string{
			"stc_pending_due",
			"stc_dispatched_lease_due",
			"stc_running_grace_30s",
			"stc_cancel_stop_grace_due",
		}
		if len(got) != len(wantDue) {
			t.Fatalf("ClaimDue() returned %d rows (%v), want %v", len(got), got, wantDue)
		}
		for _, id := range wantDue {
			if !got[id] {
				t.Fatalf("ClaimDue() missing expected row %s, got %v", id, got)
			}
		}
	})

	t.Run("HarnessTurnMapper delete statements use session_thread index and respect scope", func(t *testing.T) {
		const (
			sessA    = "a7000000-0000-4000-8000-000000000001"
			sessB    = "a7000000-0000-4000-8000-000000000002"
			threadA1 = sessA
			threadA2 = "a8000000-0000-4000-8000-000000000002"
			threadB1 = sessB
		)
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_turns (turn_uuid, organization_uuid, session_uuid, thread_uuid, input_message, state, created_at)
			SELECT gen_random_uuid(), gen_random_uuid(), s_id, s_id, '{}'::jsonb, 'claimed', now()
			FROM (SELECT gen_random_uuid() AS s_id FROM generate_series(1, 10000)) rows
		`)
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_turns (turn_uuid, organization_uuid, session_uuid, thread_uuid, parent_turn_uuid, delegation_tool_uuid, input_message, state, created_at) VALUES
				(gen_random_uuid(), gen_random_uuid(), $1::uuid, $3::uuid, NULL, NULL, '{}'::jsonb, 'claimed', now()),
				(gen_random_uuid(), gen_random_uuid(), $1::uuid, $4::uuid, gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 'claimed', now()),
				(gen_random_uuid(), gen_random_uuid(), $1::uuid, $4::uuid, gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 'claimed', now()),
				(gen_random_uuid(), gen_random_uuid(), $2::uuid, $5::uuid, NULL, NULL, '{}'::jsonb, 'claimed', now())
		`, sessA, sessB, threadA1, threadA2, threadB1)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE harness_turns`)

		for _, bound := range []yourbatis.BoundSQL{
			buildHarnessTurnMapperDeleteByThread(yourbatis.DialectPostgres, sessA, threadA2),
			buildHarnessTurnMapperDeleteBySession(yourbatis.DialectPostgres, HarnessTurnRef{SessionUUID: sessA}),
		} {
			plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
			seqScans, indexes, _, removed := collectQueryPlanSummary(plan)
			if containsString(seqScans, "harness_turns") {
				t.Fatalf("delete unexpectedly seq-scanned harness_turns: %s", bound.SQL)
			}
			if !containsString(indexes, "harness_turns_session_thread_idx") {
				t.Fatalf("expected harness_turns_session_thread_idx, got %v", indexes)
			}
			if removed > 10 {
				t.Fatalf("expected zero/minimal filtered rows, got %.0f", removed)
			}
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		mapper := NewHarnessTurnMapper(store)
		if err := mapper.DeleteByThread(ctx, sessA, threadA2); err != nil {
			t.Fatalf("DeleteByThread() error = %v", err)
		}
		countTurns := func(sUUID, tUUID string) int {
			var c int
			if err := database.QueryRowContext(ctx, `SELECT count(*) FROM harness_turns WHERE session_uuid = $1 AND thread_uuid = $2`, sUUID, tUUID).Scan(&c); err != nil {
				t.Fatal(err)
			}
			return c
		}
		if got := countTurns(sessA, threadA2); got != 0 {
			t.Fatalf("DeleteByThread left %d rows for (sessA, threadA2)", got)
		}
		if got := countTurns(sessA, threadA1); got != 1 {
			t.Fatalf("DeleteByThread unexpectedly affected (sessA, threadA1): count=%d", got)
		}
		if got := countTurns(sessB, threadB1); got != 1 {
			t.Fatalf("DeleteByThread unexpectedly affected (sessB, threadB1): count=%d", got)
		}

		if err := mapper.DeleteBySession(ctx, HarnessTurnRef{SessionUUID: sessA}); err != nil {
			t.Fatalf("DeleteBySession() error = %v", err)
		}
		if got := countTurns(sessA, threadA1); got != 0 {
			t.Fatalf("DeleteBySession left %d rows for (sessA, threadA1)", got)
		}
		if got := countTurns(sessB, threadB1); got != 1 {
			t.Fatalf("DeleteBySession unexpectedly affected (sessB, threadB1): count=%d", got)
		}
	})

	t.Run("HarnessTurnMapper CountQueuedForSession uses queue partial index", func(t *testing.T) {
		const targetSess = "a9000000-0000-4000-8000-000000000001"
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_turns (turn_uuid, organization_uuid, session_uuid, thread_uuid, input_message, state, created_at)
			SELECT gen_random_uuid(), gen_random_uuid(), s_id, s_id, '{}'::jsonb, 'queued', now()
			FROM (
				SELECT CASE WHEN gs <= $2::int THEN $1::uuid ELSE gen_random_uuid() END AS s_id
				FROM generate_series(1, 10000) gs
			) rows
		`, targetSess, sessioncontract.HarnessMaxQueuedTurnsPerSession)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE harness_turns`)

		bound := buildHarnessTurnMapperCountQueuedForSession(yourbatis.DialectPostgres, targetSess, sessioncontract.HarnessMaxQueuedTurnsPerSession)
		plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
		seqScans, indexes, _, removed := collectQueryPlanSummary(plan)
		if containsString(seqScans, "harness_turns") {
			t.Fatalf("CountQueuedForSession unexpectedly seq-scanned harness_turns: %s", bound.SQL)
		}
		if !containsString(indexes, "harness_turns_queue_idx") {
			t.Fatalf("expected harness_turns_queue_idx, got %v", indexes)
		}
		if removed > 10 {
			t.Fatalf("expected zero/minimal filtered rows, got %.0f", removed)
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		got, err := NewHarnessTurnMapper(store).CountQueuedForSession(ctx, targetSess, sessioncontract.HarnessMaxQueuedTurnsPerSession)
		if err != nil {
			t.Fatalf("CountQueuedForSession() error = %v", err)
		}
		if got != sessioncontract.HarnessMaxQueuedTurnsPerSession {
			t.Fatalf("CountQueuedForSession() = %d, want %d", got, sessioncontract.HarnessMaxQueuedTurnsPerSession)
		}
	})

	t.Run("CodeSessionInternalEventMapper.ReadArchiveRange uses range index and reads soft-deleted rows", func(t *testing.T) {
		execClaimTest(t, ctx, database, `
			INSERT INTO code_session_internal_events (
				uuid, external_id, organization_uuid, workspace_uuid,
				code_session_uuid, code_session_external_id,
				sequence_num, event_type, payload_uuid, payload, payload_hash, idempotency_key,
				is_compaction, created_at, updated_at, deleted_at
			)
			SELECT
				gen_random_uuid(),
				'csie_plan_' || n,
				$1::uuid,
				$2::uuid,
				CASE WHEN n <= 500 THEN $3::uuid ELSE gen_random_uuid() END,
				CASE WHEN n <= 500 THEN 'cse_plan' ELSE 'cse_other_' || n END,
				n,
				'message',
				gen_random_uuid()::text,
				'{}'::jsonb,
				lpad(to_hex(n), 64, '0'),
				'',
				false,
				now(),
				now(),
				CASE WHEN n <= 200 THEN now() - interval '20 days' ELSE NULL END
			FROM generate_series(1, 20000) n
		`, orgUUID, wsUUID, codeUUID)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE code_session_internal_events`)

		query := TranscriptArchiveQuery{
			Scope: TranscriptScope{
				OrganizationUUID: orgUUID,
				WorkspaceUUID:    wsUUID,
				CodeSessionUUID:  codeUUID,
			},
			AfterSequence: 0,
			ToSequence:    200,
			Limit:         100,
		}
		bound := buildCodeSessionInternalEventMapperReadArchiveRange(yourbatis.DialectPostgres, query)
		plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
		seqScans, indexes, hasSort, removed := collectQueryPlanSummary(plan)
		if containsString(seqScans, "code_session_internal_events") {
			t.Fatalf("ReadArchiveRange unexpectedly seq-scanned code_session_internal_events")
		}
		if !containsString(indexes, "code_session_internal_events_range_idx") {
			t.Fatalf("expected code_session_internal_events_range_idx, got %v", indexes)
		}
		if hasSort {
			t.Fatalf("expected ReadArchiveRange to avoid explicit Sort, indexes=%v", indexes)
		}
		if removed > 10 {
			t.Fatalf("expected minimal filtered rows, got %.0f", removed)
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		rows, err := NewCodeSessionInternalEventMapper(store).ReadArchiveRange(ctx, query)
		if err != nil || len(rows) != 100 {
			t.Fatalf("ReadArchiveRange rows=%d err=%v", len(rows), err)
		}
		if rows[0].DeletedAt == nil || !strings.HasPrefix(rows[0].ExternalID, "csie_plan_") {
			t.Fatalf("expected ReadArchiveRange to preserve soft-deleted rows: %+v", rows[0])
		}
	})

	t.Run("CodeSessionInternalEventMapper.ListArchiveCandidates uses compaction and archive indexes", func(t *testing.T) {
		const (
			csCompactionOnly = "c1000000-0000-4000-8000-000000000001"
			csArchiveOnly    = "c1000000-0000-4000-8000-000000000002"
			csNoise          = "c1000000-0000-4000-8000-000000000003"
		)
		execClaimTest(t, ctx, database, `
			INSERT INTO code_sessions (
				uuid, external_id, session_external_id, environment_external_id, work_dir, permission_mode, model,
				organization_uuid, workspace_uuid, session_uuid, environment_uuid,
				status, metadata, connection_status, current_worker_epoch, worker_binding, worker_status,
				worker_external_metadata, last_internal_sequence_num, worker_turn_started, worker_claim_attempts
			) VALUES
				($1::uuid, 'cse_comp_only', 'sesn_plan', 'env_plan', '/workspace', 'default', 'claude', $4::uuid, $5::uuid, $6::uuid, $7::uuid, 'active', '{}'::jsonb, 'disconnected', 1, '{}'::jsonb, 'idle', '{}'::jsonb, 0, false, 0),
				($2::uuid, 'cse_arch_only', 'sesn_plan', 'env_plan', '/workspace', 'default', 'claude', $4::uuid, $5::uuid, $6::uuid, $7::uuid, 'active', '{}'::jsonb, 'disconnected', 1, '{}'::jsonb, 'idle', '{}'::jsonb, 0, false, 0),
				($3::uuid, 'cse_noise', 'sesn_plan', 'env_plan', '/workspace', 'default', 'claude', $4::uuid, $5::uuid, $6::uuid, $7::uuid, 'active', '{}'::jsonb, 'disconnected', 1, '{}'::jsonb, 'idle', '{}'::jsonb, 0, false, 0)
		`, csCompactionOnly, csArchiveOnly, csNoise, orgUUID, wsUUID, sessUUID, envUUID)
		execClaimTest(t, ctx, database, `
			INSERT INTO code_session_internal_events (
				uuid, external_id, organization_uuid, workspace_uuid,
				code_session_uuid, code_session_external_id,
				sequence_num, event_type, payload_uuid, payload, payload_hash, idempotency_key,
				is_compaction, created_at, updated_at
			) VALUES
				(gen_random_uuid(), 'csie_c1', $1::uuid, $2::uuid, $3::uuid, 'cse_comp_only', 1, 'message', gen_random_uuid()::text, '{}'::jsonb, lpad('1', 64, '0'), '', false, now() - interval '48 hours', now() - interval '48 hours'),
				(gen_random_uuid(), 'csie_c2', $1::uuid, $2::uuid, $3::uuid, 'cse_comp_only', 2, 'compaction', gen_random_uuid()::text, '{}'::jsonb, lpad('2', 64, '0'), '', true, now() - interval '1 hour', now() - interval '1 hour'),
				(gen_random_uuid(), 'csie_n1', $1::uuid, $2::uuid, $4::uuid, 'cse_noise', 1, 'message', gen_random_uuid()::text, '{}'::jsonb, lpad('3', 64, '0'), '', false, now() - interval '48 hours', now() - interval '48 hours')
		`, orgUUID, wsUUID, csCompactionOnly, csNoise)
		execClaimTest(t, ctx, database, `
			INSERT INTO transcript_archives (
				uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid, code_session_external_id,
				from_sequence_num, to_sequence_num, event_count, codec, bucket, object_key,
				size_bytes, raw_bytes, sha256, state
			) VALUES (
				gen_random_uuid(), 'tarc_plan_1', $1::uuid, $2::uuid, $3::uuid, 'cse_arch_only',
				1, 10, 10, 'jsonl+zstd', 'archives', 'archives/plan/1', 100, 200, lpad('a', 64, '0'), 'attached'
			)
		`, orgUUID, wsUUID, csArchiveOnly)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE code_session_internal_events`)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE transcript_archives`)

		query := TranscriptArchiveQuery{
			Cutoff: time.Now().UTC().Add(-24 * time.Hour),
			Limit:  20,
		}
		bound := buildCodeSessionInternalEventMapperListArchiveCandidates(yourbatis.DialectPostgres, query)
		plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), queryExplain)
		seqScans, indexes, _, _ := collectQueryPlanSummary(plan)
		if containsString(seqScans, "code_session_internal_events") {
			t.Fatalf("ListArchiveCandidates unexpectedly seq-scanned code_session_internal_events: indexes=%v", indexes)
		}
		if !containsString(indexes, "code_session_internal_events_compaction_session_idx") {
			t.Fatalf("expected code_session_internal_events_compaction_session_idx, got %v", indexes)
		}

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		rows, err := NewCodeSessionInternalEventMapper(store).ListArchiveCandidates(ctx, query)
		if err != nil {
			t.Fatalf("ListArchiveCandidates() error = %v", err)
		}
		got := make(map[string]bool, len(rows))
		for _, r := range rows {
			got[r.CodeSessionUUID] = true
		}
		if !got[csCompactionOnly] || !got[csArchiveOnly] || got[csNoise] {
			t.Fatalf("ListArchiveCandidates() mismatch: got=%v want={%s, %s} without %s", got, csCompactionOnly, csArchiveOnly, csNoise)
		}
	})

	t.Run("SessionMapper.ListPage batched activity matches oma_session_activity_projection", func(t *testing.T) {
		baseTime := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		const (
			sessAct1 = "d1000000-0000-4000-8000-000000000001"
			sessAct2 = "d1000000-0000-4000-8000-000000000002"
			thrdAct1 = "d2000000-0000-4000-8000-000000000001"
		)
		execClaimTest(t, ctx, database, `
			INSERT INTO sessions (
				uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
				agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at
			) VALUES
				($1::uuid, 'sesn_act_1', $3::uuid, $4::uuid, $5::uuid, 'env_plan', gen_random_uuid(), 'agent_plan', 1, '{}'::jsonb, 'idle', '{"input_tokens":10,"active_seconds":99}'::jsonb, '{"other":1}'::jsonb, $6::timestamptz, $6::timestamptz + interval '10 minutes'),
				($2::uuid, 'sesn_act_2', $3::uuid, $4::uuid, $5::uuid, 'env_plan', gen_random_uuid(), 'agent_plan', 1, '{}'::jsonb, 'idle', '{"input_tokens":5}'::jsonb, '{}'::jsonb, $6::timestamptz + interval '1 second', $6::timestamptz + interval '10 minutes')
		`, sessAct1, sessAct2, orgUUID, wsUUID, envUUID, baseTime)
		execClaimTest(t, ctx, database, `
			INSERT INTO session_threads (
				uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid,
				agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, created_at, updated_at
			) VALUES (
				$1::uuid, 'thrd_act_1', 'sesn_act_1', $2::uuid, $3::uuid, $4::uuid,
				'{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0, $5::timestamptz, $5::timestamptz + interval '10 minutes'
			)
		`, thrdAct1, orgUUID, wsUUID, sessAct1, baseTime)
		execClaimTest(t, ctx, database, `
			INSERT INTO session_events (
				uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
				thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at
			) VALUES
				(gen_random_uuid(), 'evt_act_run_1', $1::uuid, $2::uuid, $3::uuid, 'sesn_act_1', $4::uuid, 'thrd_act_1', 'session.thread_status_running', '{"session_thread_id":"thrd_act_1"}'::jsonb, 1, $5::timestamptz + interval '10 seconds', $5::timestamptz + interval '10 seconds'),
				(gen_random_uuid(), 'evt_act_idle_1', $1::uuid, $2::uuid, $3::uuid, 'sesn_act_1', $4::uuid, 'thrd_act_1', 'session.thread_status_idle', '{"session_thread_id":"thrd_act_1"}'::jsonb, 2, $5::timestamptz + interval '55 seconds', $5::timestamptz + interval '55 seconds'),
				(gen_random_uuid(), 'evt_act_run_2', $1::uuid, $2::uuid, $3::uuid, 'sesn_act_1', $4::uuid, 'thrd_act_1', 'session.thread_status_running', '{"session_thread_id":"thrd_act_1"}'::jsonb, 3, $5::timestamptz + interval '100 seconds', $5::timestamptz + interval '100 seconds'),
				(gen_random_uuid(), 'evt_act_idle_2', $1::uuid, $2::uuid, $3::uuid, 'sesn_act_1', $4::uuid, 'thrd_act_1', 'session.thread_status_idle', '{"session_thread_id":"thrd_act_1"}'::jsonb, 4, $5::timestamptz + interval '130 seconds', $5::timestamptz + interval '130 seconds')
		`, orgUUID, wsUUID, sessAct1, thrdAct1, baseTime)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE sessions`)
		execClaimTest(t, ctx, database, `VACUUM ANALYZE session_events`)

		store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
		rows, err := NewSessionMapper(store).ListPage(ctx, sessionPageMapperParams{
			WorkspaceUUID: wsUUID,
			Descending:    true,
			FetchLimit:    20,
		})
		if err != nil {
			t.Fatalf("ListPage() error = %v", err)
		}
		found := 0
		for _, r := range rows {
			if r.UUID != sessAct1 && r.UUID != sessAct2 {
				continue
			}
			found++
			var wantActivity sessionActivityProjection
			if err := database.QueryRowContext(ctx, `
				SELECT oma_session_activity_projection(workspace_uuid, uuid, NULL, NOW(), usage, stats)
				FROM sessions WHERE uuid = $1
			`, r.UUID).Scan(&wantActivity); err != nil {
				t.Fatalf("query oma_session_activity_projection(%s): %v", r.UUID, err)
			}
			if string(r.Activity.Usage) != string(wantActivity.Usage) || string(r.Activity.Stats) != string(wantActivity.Stats) {
				t.Fatalf("session %s activity mismatch:\ngot:  usage=%s stats=%s\nwant: usage=%s stats=%s",
					r.UUID, string(r.Activity.Usage), string(r.Activity.Stats), string(wantActivity.Usage), string(wantActivity.Stats))
			}
		}
		if found != 2 {
			t.Fatalf("expected both activity test sessions in ListPage, found %d", found)
		}
	})
}
