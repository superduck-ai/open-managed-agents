//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHarnessExecutionColumnsMigrationRoundTripPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 227); err != nil {
		t.Fatal(err)
	}
	pgSession := uuid.NewString()
	pgTurn := uuid.NewString()
	pgTask := uuid.NewString()
	pgTool := uuid.NewString()
	pgResume := uuid.NewString()
	redisSession := uuid.NewString()
	redisTurn := uuid.NewString()
	redisParentTurn := uuid.NewString()
	redisDelegation := uuid.NewString()
	redisThread := uuid.NewString()
	startedAt := time.Date(2026, time.December, 22, 3, 4, 5, 0, time.UTC)
	leaseUntil := startedAt.Add(time.Minute)

	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, execution_input_uuid, worker_epoch,
			lease_token_hash, lease_expires_at, execution
		) VALUES ($1, $1, $2, 7, 'pg-tok', $3, $4::jsonb)`,
		pgSession, pgTurn, leaseUntil,
		`{"state":"running","worker_epoch":7,"attempts":2,"turn_number":4,"step_number":3,`+
			`"task_uuid":"`+pgTask+`","tool_uuid":"`+pgTool+`","task_kind":"tool",`+
			`"resume_input_uuid":"`+pgResume+`","resume_input_kind":"tool_result","wake_pending":true,`+
			`"model_started_at":"2026-12-22T03:04:05Z","lease_until":"2026-12-22T03:05:05Z",`+
			`"trace_id":"tid1","turn_span_id":"sid1","parent_span_id":"pid1","trace_state":"v=1","trace_sampled":true,"turn_started_at":111,"segment_started_at":222,`+
			`"compact_after_tools":true,"pre_compaction_tokens":95000,"compactions":2,"compact_continue":true,"compaction_report":"rep",`+
			`"hit_max_tokens":true,"turn_continuations":1,"continue_messages":[{"id":"c1","text":"hi"}],`+
			`"llm_retry":{"retry_id":"r1","retry":2}}`,
	)
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, execution_input_uuid, worker_epoch,
			lease_token_hash, lease_worker_id, lease_claimed_at, execution
		) VALUES ($1, $2, $3, 3, 'redis-tok', 'worker-r1', $4, $5::jsonb)`,
		redisSession, redisThread, redisTurn, startedAt,
		`{"state":"running","worker_epoch":3,"attempts":1,"turn_number":1,"step_number":1,`+
			`"task_kind":"","parent_turn_uuid":"`+redisParentTurn+`","delegation_tool_uuid":"`+redisDelegation+`"}`,
	)

	if _, err := migrations.UpTo(ctx, 228); err != nil {
		t.Fatalf("migrate up to 228: %v", err)
	}
	assertHarnessExecutionSchemaAndValues(t, database, pgSession, redisSession, redisThread, pgTask, pgTool, pgResume, redisParentTurn, redisDelegation)

	if _, err := migrations.DownTo(ctx, 227); err != nil {
		t.Fatalf("migrate down to 227: %v", err)
	}
	var roundTrippedState, roundTrippedReport, roundTrippedRetry string
	var roundTrippedEpoch int64
	if err := database.QueryRowContext(ctx, `
		SELECT execution->>'state', CAST(execution->>'worker_epoch' AS bigint), execution->>'compaction_report', execution->'llm_retry'->>'retry_id'
		FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $1`, pgSession).
		Scan(&roundTrippedState, &roundTrippedEpoch, &roundTrippedReport, &roundTrippedRetry); err != nil {
		t.Fatalf("query down-migrated row: %v", err)
	}
	if roundTrippedState != "running" || roundTrippedEpoch != 7 || roundTrippedReport != "rep" || roundTrippedRetry != "r1" {
		t.Fatalf("down-migrated values mismatch: state=%q epoch=%d report=%q retry=%q", roundTrippedState, roundTrippedEpoch, roundTrippedReport, roundTrippedRetry)
	}

	if _, err := migrations.UpTo(ctx, 228); err != nil {
		t.Fatalf("re-migrate up to 228: %v", err)
	}
	assertHarnessExecutionSchemaAndValues(t, database, pgSession, redisSession, redisThread, pgTask, pgTool, pgResume, redisParentTurn, redisDelegation)
}

func assertHarnessExecutionSchemaAndValues(t *testing.T, database *sql.DB, pgSession, redisSession, redisThread, pgTask, pgTool, pgResume, redisParentTurn, redisDelegation string) {
	t.Helper()
	ctx := t.Context()
	var state, taskUUID, toolUUID, taskKind, resumeUUID, resumeKind string
	var epoch, turnNumber, stepNumber, attempts int64
	var wakePending bool
	var traceRaw, compactRaw, contRaw, retryRaw []byte
	var modelStarted sql.NullTime
	if err := database.QueryRowContext(ctx, `
		SELECT execution_state, worker_epoch, turn_number, step_number, attempts,
		       task_uuid, tool_uuid, task_kind, resume_input_uuid, resume_input_kind,
		       wake_pending, model_started_at, trace_context, compaction_state, continuation_state, llm_retry
		FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $1`, pgSession).
		Scan(&state, &epoch, &turnNumber, &stepNumber, &attempts, &taskUUID, &toolUUID, &taskKind, &resumeUUID, &resumeKind, &wakePending, &modelStarted, &traceRaw, &compactRaw, &contRaw, &retryRaw); err != nil {
		t.Fatalf("query pg row after 227: %v", err)
	}
	if state != "running" || epoch != 7 || turnNumber != 4 || stepNumber != 3 || attempts != 2 ||
		taskUUID != pgTask || toolUUID != pgTool || taskKind != "tool" ||
		resumeUUID != pgResume || resumeKind != "tool_result" || !wakePending || !modelStarted.Valid {
		t.Fatalf("unexpected pg scalar values: state=%q epoch=%d turn=%d step=%d attempts=%d task=%q tool=%q kind=%q resume=%q/%q wake=%v modelStarted=%v",
			state, epoch, turnNumber, stepNumber, attempts, taskUUID, toolUUID, taskKind, resumeUUID, resumeKind, wakePending, modelStarted)
	}
	var traceMap map[string]any
	if err := json.Unmarshal(traceRaw, &traceMap); err != nil || traceMap["trace_id"] != "tid1" {
		t.Fatalf("trace_context = %s, err=%v", traceRaw, err)
	}
	var compactMap map[string]any
	if err := json.Unmarshal(compactRaw, &compactMap); err != nil || compactMap["compaction_report"] != "rep" || compactMap["compact_after_tools"] != true {
		t.Fatalf("compaction_state = %s, err=%v", compactRaw, err)
	}
	var contMap map[string]any
	if err := json.Unmarshal(contRaw, &contMap); err != nil || contMap["hit_max_tokens"] != true {
		t.Fatalf("continuation_state = %s, err=%v", contRaw, err)
	}
	var retryMap map[string]any
	if err := json.Unmarshal(retryRaw, &retryMap); err != nil || retryMap["retry_id"] != "r1" {
		t.Fatalf("llm_retry = %s, err=%v", retryRaw, err)
	}

	var redisLeaseNull bool
	var gotParent, gotDelegation string
	if err := database.QueryRowContext(ctx, `
		SELECT lease_expires_at IS NULL, parent_turn_uuid, delegation_tool_uuid
		FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $2`, redisSession, redisThread).
		Scan(&redisLeaseNull, &gotParent, &gotDelegation); err != nil {
		t.Fatalf("query redis row after 227: %v", err)
	}
	if !redisLeaseNull || gotParent != redisParentTurn || gotDelegation != redisDelegation {
		t.Fatalf("redis row mismatch: leaseNull=%v parent=%q delegation=%q", redisLeaseNull, gotParent, gotDelegation)
	}

	var relopts string
	if err := database.QueryRowContext(ctx, `SELECT COALESCE(array_to_string(reloptions, ','), '') FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname = 'harness_thread_state'`).Scan(&relopts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(relopts, "fillfactor=70") || !strings.Contains(relopts, "autovacuum_vacuum_scale_factor=0.02") {
		t.Fatalf("unexpected reloptions: %q", relopts)
	}

	rows, err := database.QueryContext(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'harness_thread_state'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"execution -", "execution->", "trace_context", "compaction_state", "continuation_state", "llm_retry"} {
			if strings.Contains(def, forbidden) {
				t.Fatalf("index %s references jsonb column (%s): %s", name, forbidden, def)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessThreadStateSplit00229RoundTripPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 228); err != nil {
		t.Fatal(err)
	}
	pgSession := uuid.NewString()
	pgTurn := uuid.NewString()
	pgResume := uuid.NewString()
	redisSession := uuid.NewString()
	redisThread := uuid.NewString()
	redisTurn := uuid.NewString()
	redisParent := uuid.NewString()
	redisDelegation := uuid.NewString()
	wakeSession := uuid.NewString()
	wakeTurn := uuid.NewString()
	wakeResume := uuid.NewString()
	contextSession := uuid.NewString()
	startedAt := time.Date(2026, time.December, 22, 5, 6, 7, 0, time.UTC)
	leaseUntil := startedAt.Add(time.Minute)
	dispatchAt := startedAt.Add(15 * time.Second)

	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, version, metadata, pending_user_choices, token_anchor,
			execution_input_uuid, execution_state, worker_epoch, attempts, turn_number, step_number, task_kind,
			resume_input_uuid, resume_input_kind, wake_pending,
			lease_token_hash, lease_expires_at, lease_worker_id, lease_claimed_at,
			next_dispatch_at, fallback_at
		) VALUES (
			$1, $1, 9, '{"m":"pg"}'::json, '[{"id":"c1"}]'::json, '{"envelope_digest":"d1"}'::jsonb,
			$2, 'running', 4, 2, 3, 2, '',
			$3, 'turn_recovery', true,
			'pg-split-tok', $4, 'worker-pg', $5,
			$6, $6
		)`, pgSession, pgTurn, pgResume, leaseUntil, startedAt, dispatchAt)
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, execution_input_uuid, execution_state, worker_epoch, attempts, turn_number, step_number, task_kind,
			parent_turn_uuid, delegation_tool_uuid, lease_token_hash, lease_worker_id, lease_claimed_at
		) VALUES (
			$1, $2, $3, 'running', 2, 1, 1, 1, '',
			$4, $5, 'redis-split-tok', 'worker-redis', $6
		)`, redisSession, redisThread, redisTurn, redisParent, redisDelegation, startedAt)
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, execution_input_uuid, execution_state, worker_epoch, attempts, turn_number, step_number, task_kind,
			resume_input_uuid, resume_input_kind, wake_pending, fallback_at
		) VALUES (
			$1, $1, $2, 'pending', 1, 1, 1, 1, '',
			$3, 'choice_response', true, $4
		)`, wakeSession, wakeTurn, wakeResume, dispatchAt)
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_thread_state (
			session_uuid, thread_uuid, version, metadata, pending_user_choices, token_anchor
		) VALUES (
			$1, $1, 5, '{"m":"ctx"}'::json, '[{"id":"c2"}]'::json, '{"envelope_digest":"d2"}'::jsonb
		)`, contextSession)

	if _, err := migrations.UpTo(ctx, 229); err != nil {
		t.Fatalf("migrate up to 229: %v", err)
	}
	assertHarnessSplit00229(t, database, pgSession, pgTurn, pgResume, redisSession, redisThread, wakeSession, wakeTurn, wakeResume, contextSession)

	if _, err := migrations.DownTo(ctx, 228); err != nil {
		t.Fatalf("migrate down to 228: %v", err)
	}
	var ctxVersion int64
	var ctxMeta string
	if err := database.QueryRowContext(ctx, `SELECT version, metadata->>'m' FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $1`, contextSession).Scan(&ctxVersion, &ctxMeta); err != nil {
		t.Fatalf("context row missing after down to 228: %v", err)
	}
	if ctxVersion != 5 || ctxMeta != "ctx" {
		t.Fatalf("down context mismatch: version=%d meta=%q", ctxVersion, ctxMeta)
	}
	var pgToken string
	var wakeFlag bool
	if err := database.QueryRowContext(ctx, `SELECT lease_token_hash, wake_pending FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $1`, pgSession).Scan(&pgToken, &wakeFlag); err != nil {
		t.Fatalf("pg row missing after down to 228: %v", err)
	}
	if pgToken != "pg-split-tok" || !wakeFlag {
		t.Fatalf("down pg mismatch: token=%q wake=%v", pgToken, wakeFlag)
	}
	var redisToken string
	var redisExpiryNull bool
	if err := database.QueryRowContext(ctx, `SELECT lease_token_hash, lease_expires_at IS NULL FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $2`, redisSession, redisThread).Scan(&redisToken, &redisExpiryNull); err != nil {
		t.Fatalf("redis row missing after down to 228: %v", err)
	}
	if redisToken != "redis-split-tok" || !redisExpiryNull {
		t.Fatalf("down redis mismatch: token=%q expiryNull=%v", redisToken, redisExpiryNull)
	}
	var indexCount int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'harness_thread_state'`).Scan(&indexCount); err != nil || indexCount != 6 {
		t.Fatalf("expected 6 indexes on harness_thread_state after down to 228, got %d err=%v", indexCount, err)
	}
	var splitTables int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name IN ('harness_thread_context', 'harness_thread_leases', 'harness_thread_wakes')`).Scan(&splitTables); err != nil || splitTables != 0 {
		t.Fatalf("expected split tables dropped after down to 228, got %d err=%v", splitTables, err)
	}

	if _, err := migrations.UpTo(ctx, 229); err != nil {
		t.Fatalf("re-migrate up to 229: %v", err)
	}
	assertHarnessSplit00229(t, database, pgSession, pgTurn, pgResume, redisSession, redisThread, wakeSession, wakeTurn, wakeResume, contextSession)
}

func assertHarnessSplit00229(t *testing.T, database *sql.DB, pgSession, pgTurn, pgResume, redisSession, redisThread, wakeSession, wakeTurn, wakeResume, contextSession string) {
	t.Helper()
	ctx := t.Context()
	for table, wantIndexes := range map[string]int{
		"harness_thread_state":   1,
		"harness_thread_context": 1,
		"harness_thread_leases":  4,
		"harness_thread_wakes":   3,
	} {
		var count int
		if err := database.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1`, table).Scan(&count); err != nil {
			t.Fatalf("count indexes on %s: %v", table, err)
		}
		if count != wantIndexes {
			t.Fatalf("table %s index count = %d, want %d", table, count, wantIndexes)
		}
	}
	var ctxOnlyInState int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM harness_thread_state WHERE session_uuid = $1`, contextSession).Scan(&ctxOnlyInState); err != nil || ctxOnlyInState != 0 {
		t.Fatalf("context-only row remained in harness_thread_state: %d err=%v", ctxOnlyInState, err)
	}
	var version int64
	var meta, digest string
	if err := database.QueryRowContext(ctx, `SELECT version, metadata->>'m', token_anchor->>'envelope_digest' FROM harness_thread_context WHERE session_uuid = $1 AND thread_uuid = $1`, contextSession).Scan(&version, &meta, &digest); err != nil || version != 5 || meta != "ctx" || digest != "d2" {
		t.Fatalf("context-only row mismatch: version=%d meta=%q digest=%q err=%v", version, meta, digest, err)
	}
	var tokenHash, workerID, gotTurn string
	if err := database.QueryRowContext(ctx, `SELECT turn_uuid, token_hash, worker_id FROM harness_thread_leases WHERE session_uuid = $1 AND thread_uuid = $1`, pgSession).Scan(&gotTurn, &tokenHash, &workerID); err != nil || gotTurn != pgTurn || tokenHash != "pg-split-tok" || workerID != "worker-pg" {
		t.Fatalf("pg lease mismatch: turn=%q token=%q worker=%q err=%v", gotTurn, tokenHash, workerID, err)
	}
	var redisNull bool
	if err := database.QueryRowContext(ctx, `SELECT token_hash, expires_at IS NULL FROM harness_thread_leases WHERE session_uuid = $1 AND thread_uuid = $2`, redisSession, redisThread).Scan(&tokenHash, &redisNull); err != nil || tokenHash != "redis-split-tok" || !redisNull {
		t.Fatalf("redis lease mismatch: token=%q expiresNull=%v err=%v", tokenHash, redisNull, err)
	}
	var inputUUID, inputKind string
	if err := database.QueryRowContext(ctx, `SELECT turn_uuid, input_uuid, input_kind FROM harness_thread_wakes WHERE session_uuid = $1 AND thread_uuid = $1`, pgSession).Scan(&gotTurn, &inputUUID, &inputKind); err != nil || gotTurn != pgTurn || inputUUID != pgResume || inputKind != "turn_recovery" {
		t.Fatalf("pg wake mismatch: turn=%q input=%q kind=%q err=%v", gotTurn, inputUUID, inputKind, err)
	}
	if err := database.QueryRowContext(ctx, `SELECT turn_uuid, input_uuid, input_kind FROM harness_thread_wakes WHERE session_uuid = $1 AND thread_uuid = $1`, wakeSession).Scan(&gotTurn, &inputUUID, &inputKind); err != nil || gotTurn != wakeTurn || inputUUID != wakeResume || inputKind != "choice_response" {
		t.Fatalf("wake row mismatch: turn=%q input=%q kind=%q err=%v", gotTurn, inputUUID, inputKind, err)
	}
}

func TestHarnessThreadStateHOTUpdatesPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	database.SetMaxOpenConns(1)
	owner, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{RedisLease: true, WorkerID: "worker-hot"}, "hot-tok", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	readHot := func() (int64, int64) {
		t.Helper()
		if _, err := database.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ExecContext(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatal(err)
		}
		var updated, hot int64
		if err := database.QueryRowContext(ctx, `
			SELECT COALESCE(pg_stat_get_tuples_updated(c.oid), 0),
			       COALESCE(pg_stat_get_tuples_hot_updated(c.oid), 0)
			FROM pg_class c
			WHERE c.relnamespace = current_schema()::regnamespace
			  AND c.relname = 'harness_thread_state'`).Scan(&updated, &hot); err != nil {
			t.Fatal(err)
		}
		return updated, hot
	}
	beforeUpd, beforeHot := readHot()
	mapper := NewCloudHarnessMapper(store.mapperDB)
	if _, err := mapper.UpdateTurnTraceSegment(ctx, ref, "span-hot-1", 12345); err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.StartModel(ctx, owner.Lease); err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.SaveLLMRetry(ctx, harnessLLMRetryParams{Lease: owner.Lease, RetryJSON: `{"retry_id":"rid-hot","retry":1}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.MarkCompactAfterTools(ctx, harnessCompactionMarkParams{Lease: owner.Lease, PreCompactionTokens: 42000}); err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.ReleaseTurn(ctx, owner.Lease, false); err != nil {
		t.Fatal(err)
	}
	var wakeInputUUID string
	if err := database.QueryRowContext(ctx, `SELECT input_uuid FROM harness_thread_wakes WHERE session_uuid = $1 AND thread_uuid = $2`, ref.SessionUUID, ref.EffectiveThreadUUID()).Scan(&wakeInputUUID); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{RedisLease: true, WorkerID: "worker-hot-2", InputUUID: wakeInputUUID}, "hot-tok-2", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.StartModel(ctx, reclaimed.Lease); err != nil {
		t.Fatal(err)
	}
	if _, err := mapper.Finish(ctx, harnessFinishParams{Lease: reclaimed.Lease, State: "completed"}); err != nil {
		t.Fatal(err)
	}
	afterUpd, afterHot := readHot()
	updDelta := afterUpd - beforeUpd
	hotDelta := afterHot - beforeHot
	t.Logf("updates before=%d after=%d (delta=%d); HOT before=%d after=%d (delta=%d)", beforeUpd, afterUpd, updDelta, beforeHot, afterHot, hotDelta)
	if updDelta == 0 || hotDelta != updDelta {
		t.Fatalf("expected 100%% HOT updates across full lifecycle, upd_delta=%d hot_delta=%d", updDelta, hotDelta)
	}
}
