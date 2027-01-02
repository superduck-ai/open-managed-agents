//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

type countingExecutorLogger struct {
	count atomic.Int64
}

func (l *countingExecutorLogger) LogSQL(_ context.Context, _ yourbatis.Event) { l.count.Add(1) }
func (l *countingExecutorLogger) Reset() int64                                { return l.count.Swap(0) }

func openScale5000Postgres(t *testing.T) (*DB, *countingExecutorLogger) {
	t.Helper()
	dsn := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := openPool(ctx, dsn, serverDBPoolDefaults)
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	counter := &countingExecutorLogger{}
	mapperDB := yourbatis.NewDB(
		newStandardDB(pool),
		yourbatis.DialectPostgres,
		yourbatis.WithDatabaseID("postgres"),
		yourbatis.WithLogger(counter),
	)
	d := &DB{pool: pool, mapperDB: mapperDB, runtimeUSDPerHour: big.NewRat(1, 10)}
	t.Cleanup(d.Close)
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return d, counter
}

func execScaleSQL(t *testing.T, ctx context.Context, sqlDB *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := sqlDB.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func resetAndSeedScaleWorkspace(t *testing.T, ctx context.Context, sqlDB *sql.DB, orgUUID, wsUUID, envUUID, agentUUID, suffix string) {
	t.Helper()
	for _, table := range []string{"usage_records", "session_input_requests", "session_events", "session_threads", "code_sessions", "sessions", "agents", "environments"} {
		execScaleSQL(t, ctx, sqlDB, `DELETE FROM `+table+` WHERE workspace_uuid = $1`, wsUUID)
	}
	execScaleSQL(t, ctx, sqlDB, `DELETE FROM workspaces WHERE uuid = $1`, wsUUID)
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO organizations (uuid, name) VALUES ($1, $2) ON CONFLICT (uuid) DO NOTHING`, orgUUID, "Org "+suffix)
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name, is_default) VALUES ($1, $2, $3, 'default', true)`, wsUUID, "wrkspc_"+suffix, orgUUID)
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO agents (uuid, external_id, workspace_uuid, name, model, current_version) VALUES ($1, $2, $3, 'Agent', '{"id":"claude-sonnet-4-6"}'::jsonb, 1)`, agentUUID, "agent_"+suffix, wsUUID)
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, $2, $3, $4, 'Env', '{}'::jsonb)`, envUUID, "env_"+suffix, orgUUID, wsUUID)
}

func makeScaleTurnBatch(prefix, threadExt string, msgCount int, now time.Time, extras ...SessionEvent) []SessionEvent {
	batch := make([]SessionEvent, 0, msgCount+len(extras)+1)
	for i := range msgCount {
		evID := fmt.Sprintf("%s_%d_%s", prefix, i, uuid.NewV4().String()[:6])
		batch = append(batch, SessionEvent{
			UUID:        uuid.NewV4().String(),
			ExternalID:  evID,
			EventType:   "agent.message",
			Payload:     json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"agent.message","content":[{"type":"text","text":"ok"}]}`, evID)),
			CreatedAt:   now,
			ProcessedAt: now,
		})
	}
	batch = append(batch, extras...)
	idleID := prefix + "_idle_" + uuid.NewV4().String()[:6]
	return append(batch, SessionEvent{
		UUID:           uuid.NewV4().String(),
		ExternalID:     idleID,
		EventType:      "session.thread_status_idle",
		StatusThreadID: threadExt,
		Payload:        json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"session.thread_status_idle","session_thread_id":%q,"stop_reason":{"type":"end_turn"}}`, idleID, threadExt)),
		CreatedAt:      now.Add(time.Second),
		ProcessedAt:    now.Add(time.Second),
	})
}

func seedScale5000Fixture(t *testing.T, ctx context.Context, sqlDB *sql.DB) (string, string, string, string, []string, string, string) {
	t.Helper()
	const (
		orgUUID   = "a1350000-0000-0000-0000-000000000001"
		wsUUID    = "a1350000-0000-0000-0000-000000000002"
		envUUID   = "a1350000-0000-0000-0000-000000000003"
		agentUUID = "a1350000-0000-0000-0000-000000000004"
		keyUUID   = "a1350000-0000-0000-0000-000000000005"
	)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	resetAndSeedScaleWorkspace(t, ctx, sqlDB, orgUUID, wsUUID, envUUID, agentUUID, "sup135")

	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at)
		SELECT md5('sup135-s-' || n)::uuid, 'sesn_135_' || lpad(n::text, 5, '0'), $1::uuid, $2::uuid, $3::uuid, $4::uuid, 'env_sup135', $5::uuid, 'agent_sup135', 1,
		       '{"name":"Scale Agent","model":"claude-sonnet-4-6"}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb,
		       $6::timestamptz - (n || ' seconds')::interval, $6::timestamptz
		FROM generate_series(1, 5000) n`, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, created_at, updated_at)
		SELECT md5('sup135-t-' || n)::uuid, 'sthr_135_' || lpad(n::text, 5, '0'), $1::uuid, $2::uuid, md5('sup135-s-' || n)::uuid, 'sesn_135_' || lpad(n::text, 5, '0'),
		       '{"name":"Scale Agent"}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, true, true,
		       $3::timestamptz - (n || ' seconds')::interval, $3::timestamptz
		FROM generate_series(1, 5000) n`, orgUUID, wsUUID, now)
	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id, status, worker_status, metadata, worker_external_metadata, current_worker_epoch, created_at, updated_at)
		SELECT md5('sup135-cs-' || n)::uuid, 'cses_135_' || lpad(n::text, 5, '0'), $1::uuid, $2::uuid, md5('sup135-s-' || n)::uuid, 'sesn_135_' || lpad(n::text, 5, '0'),
		       $3::uuid, 'env_sup135',
		       'active', 'running', '{"config":{"worker_transport":"claim"}}'::jsonb, '{}'::jsonb, 1,
		       $4::timestamptz - (n || ' seconds')::interval, $4::timestamptz
		FROM generate_series(1, 5000) n`, orgUUID, wsUUID, envUUID, now)
	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_135_run_' || lpad(n::text, 5, '0'), $1::uuid, $2::uuid, md5('sup135-s-' || n)::uuid, 'sesn_135_' || lpad(n::text, 5, '0'),
		       md5('sup135-t-' || n)::uuid, 'sthr_135_' || lpad(n::text, 5, '0'), 'session.status_running',
		       jsonb_build_object('id', 'sevt_135_run_' || lpad(n::text, 5, '0'), 'type', 'session.status_running', 'processed_at', $3::timestamptz),
		       $3::timestamptz - interval '5 seconds', $3::timestamptz - interval '5 seconds'
		FROM generate_series(1, 5000) n
		UNION ALL
		SELECT 'sevt_135_trun_' || lpad(n::text, 5, '0'), $1::uuid, $2::uuid, md5('sup135-s-' || n)::uuid, 'sesn_135_' || lpad(n::text, 5, '0'),
		       md5('sup135-t-' || n)::uuid, 'sthr_135_' || lpad(n::text, 5, '0'), 'session.thread_status_running',
		       jsonb_build_object('id', 'sevt_135_trun_' || lpad(n::text, 5, '0'), 'type', 'session.thread_status_running', 'session_thread_id', 'sthr_135_' || lpad(n::text, 5, '0'), 'processed_at', $3::timestamptz),
		       $3::timestamptz - interval '5 seconds', $3::timestamptz - interval '5 seconds'
		FROM generate_series(1, 5000) n`, orgUUID, wsUUID, now)

	longSessionExt, longThreadExt := "sesn_135_00001", "sthr_135_00001"
	var longSessionUUID, longThreadUUID string
	if err := sqlDB.QueryRowContext(ctx, `SELECT uuid FROM sessions WHERE workspace_uuid = $1 AND external_id = $2`, wsUUID, longSessionExt).Scan(&longSessionUUID); err != nil {
		t.Fatalf("load long session uuid: %v", err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT uuid FROM session_threads WHERE workspace_uuid = $1 AND external_id = $2`, wsUUID, longThreadExt).Scan(&longThreadUUID); err != nil {
		t.Fatalf("load long thread uuid: %v", err)
	}

	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_long_msg_' || n, $1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6,
		       CASE WHEN n % 20 = 0 THEN 'user.message' ELSE 'agent.message' END,
		       jsonb_build_object('id', 'sevt_long_msg_' || n, 'type', CASE WHEN n % 20 = 0 THEN 'user.message' ELSE 'agent.message' END, 'content', jsonb_build_array(jsonb_build_object('type', 'text', 'text', repeat('payload text ', 30)))),
		       $7::timestamptz + (n || ' milliseconds')::interval, $7::timestamptz + (n || ' milliseconds')::interval
		FROM generate_series(1, 800) n`, orgUUID, wsUUID, longSessionUUID, longSessionExt, longThreadUUID, longThreadExt, now)
	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
		SELECT 'sevt_long_ms_' || n, $1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6, 'span.model_request_start',
		       jsonb_build_object('id', 'sevt_long_ms_' || n, 'type', 'span.model_request_start'),
		       $7::timestamptz + ((800 + n*2) || ' milliseconds')::interval, $7::timestamptz + ((800 + n*2) || ' milliseconds')::interval
		FROM generate_series(1, 150) n
		UNION ALL
		SELECT 'sevt_long_me_' || n, $1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6, 'span.model_request_end',
		       jsonb_build_object(
		           'id', 'sevt_long_me_' || n, 'type', 'span.model_request_end', 'model_request_start_id', 'sevt_long_ms_' || n, 'model', 'claude-sonnet-4-6',
		           'model_usage', jsonb_build_object('input_tokens', 2048, 'output_tokens', 256, 'cache_read_input_tokens', 512),
		           '_model_price', jsonb_build_object('input_tokens_per_million_usd', '3', 'output_tokens_per_million_usd', '15', 'cache_read_input_tokens_per_million_usd', '0.3'),
		           'billing', jsonb_build_object('list_cost', '0.0101376', 'currency', 'USD')
		       ),
		       $7::timestamptz + ((801 + n*2) || ' milliseconds')::interval, $7::timestamptz + ((801 + n*2) || ' milliseconds')::interval
		FROM generate_series(1, 150) n`, orgUUID, wsUUID, longSessionUUID, longSessionExt, longThreadUUID, longThreadExt, now)
	execScaleSQL(t, ctx, sqlDB, `
		INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, tool_use_id, payload, processed_at, created_at)
		SELECT 'sevt_long_ws_use_' || n, $1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6, 'agent.tool_use', 'sevt_long_ws_use_' || n,
		       jsonb_build_object('id', 'sevt_long_ws_use_' || n, 'type', 'agent.tool_use', 'name', 'web_search'),
		       $7::timestamptz + ((1200 + n*2) || ' milliseconds')::interval, $7::timestamptz + ((1200 + n*2) || ' milliseconds')::interval
		FROM generate_series(1, 10) n
		UNION ALL
		SELECT 'sevt_long_ws_res_' || n, $1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6, 'agent.tool_result', 'sevt_long_ws_use_' || n,
		       jsonb_build_object('id', 'sevt_long_ws_res_' || n, 'type', 'agent.tool_result', 'tool_use_id', 'sevt_long_ws_use_' || n, 'is_error', false, 'tool_price', jsonb_build_object('cny', '10', 'per', '1000', 'exchange', '7.2')),
		       $7::timestamptz + ((1201 + n*2) || ' milliseconds')::interval, $7::timestamptz + ((1201 + n*2) || ' milliseconds')::interval
		FROM generate_series(1, 10) n`, orgUUID, wsUUID, longSessionUUID, longSessionExt, longThreadUUID, longThreadExt, now)
	execScaleSQL(t, ctx, sqlDB, `ANALYZE sessions, session_threads, code_sessions, session_events`)

	sessionIDs := make([]string, 5000)
	for i := range 5000 {
		sessionIDs[i] = fmt.Sprintf("sesn_135_%05d", i+1)
	}
	return orgUUID, wsUUID, longSessionUUID, longSessionExt, sessionIDs, longThreadUUID, longThreadExt
}

func explainPlanText(t *testing.T, ctx context.Context, sqlDB *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := sqlDB.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN failed for %q: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan EXPLAIN: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate EXPLAIN: %v", err)
	}
	return strings.Join(lines, "\n")
}

func TestScale5000SessionsBaselineAndExplainPostgres(t *testing.T) {
	d, counter := openScale5000Postgres(t)
	ctx := t.Context()
	sqlDB := d.SQLDB()

	orgUUID, wsUUID, longSessionUUID, longSessionExt, sessionIDs, _, longThreadExt := seedScale5000Fixture(t, ctx, sqlDB)
	now := time.Date(2026, 12, 30, 12, 5, 0, 0, time.UTC)

	counter.Reset()
	t0 := time.Now()
	meID := "sevt_bench_me_" + uuid.NewV4().String()[:8]
	longBatch := makeScaleTurnBatch("sevt_bench_hist", longThreadExt, 10, now, SessionEvent{
		UUID:       uuid.NewV4().String(),
		ExternalID: meID,
		EventType:  "span.model_request_end",
		Payload: json.RawMessage(fmt.Sprintf(
			`{"id":%q,"type":"span.model_request_end","model":"claude-sonnet-4-6","model_usage":{"input_tokens":1000,"output_tokens":200},"_model_price":{"input_tokens_per_million_usd":"3","output_tokens_per_million_usd":"15"},"billing":{"list_cost":"0.006","currency":"USD"}}`,
			meID,
		)),
		CreatedAt:   now,
		ProcessedAt: now,
	})
	if _, err := d.AppendSessionEventsIfAbsent(ctx, wsUUID, longSessionExt, longBatch); err != nil {
		t.Fatalf("long session AppendSessionEventsIfAbsent: %v", err)
	}
	longWriteDur, longWriteSQL := time.Since(t0), counter.Reset()

	t0 = time.Now()
	totals, err := d.SumSessionCostTotals(ctx, wsUUID, longSessionExt)
	if err != nil {
		t.Fatalf("SumSessionCostTotals: %v", err)
	}
	longCostDur, longCostSQL := time.Since(t0), counter.Reset()

	t0 = time.Now()
	var actEvents []SessionEvent
	if err := d.WithManagedAgentActivationTx(ctx, func(tx ManagedAgentActivationTx) error {
		sess, err := tx.LockSessionForEvents(ctx, wsUUID, longSessionExt)
		if err != nil {
			return err
		}
		actEvents, err = tx.ListSessionEventsForActivation(ctx, sess)
		return err
	}); err != nil {
		t.Fatalf("ListSessionEventsForActivation: %v", err)
	}
	actDur, actSQL := time.Since(t0), counter.Reset()
	actBytes := 0
	for _, ev := range actEvents {
		actBytes += len(ev.Payload)
	}

	const concurrentWorkers, opsPerWorker = 32, 10
	latencies := make([]time.Duration, concurrentWorkers*opsPerWorker)
	counter.Reset()
	concStart := time.Now()
	var wg sync.WaitGroup
	var errCount atomic.Int64
	for w := range concurrentWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			base := worker * opsPerWorker
			for i := range opsPerWorker {
				sid := sessionIDs[10+(base+i)%4900]
				tid := fmt.Sprintf("sthr_135_%05d", 11+(base+i)%4900)
				evBatch := makeScaleTurnBatch(fmt.Sprintf("sevt_c_%d_%d", worker, i), tid, 5, now)
				opStart := time.Now()
				if _, err := d.AppendSessionEventsIfAbsent(ctx, wsUUID, sid, evBatch); err != nil {
					errCount.Add(1)
				}
				latencies[base+i] = time.Since(opStart)
			}
		}(w)
	}
	wg.Wait()
	concDur, concSQL := time.Since(concStart), counter.Reset()
	if errCount.Load() > 0 {
		t.Fatalf("concurrent AppendSessionEventsIfAbsent had %d errors", errCount.Load())
	}
	slices.Sort(latencies)
	t.Logf("PG17_METRICS_LONG_WRITE: dur=%s sql_queries=%d", longWriteDur, longWriteSQL)
	t.Logf("PG17_METRICS_LONG_COST: dur=%s sql_queries=%d model_cost_usd=%s tool_cost_usd=%s list_cost_usd=%s", longCostDur, longCostSQL, totals.ModelCostUSD, totals.ToolCostUSD, totals.ListCostUSD)
	t.Logf("PG17_METRICS_ACTIVATION: dur=%s sql_queries=%d rows=%d payload_bytes=%d", actDur, actSQL, len(actEvents), actBytes)
	t.Logf("PG17_METRICS_CONCURRENT_5000: ops=%d dur=%s throughput_tx_s=%.1f sql_per_tx=%.1f p50=%s p95=%s p99=%s",
		len(latencies), concDur, float64(len(latencies))/concDur.Seconds(), float64(concSQL)/float64(len(latencies)),
		latencies[len(latencies)*50/100], latencies[len(latencies)*95/100], latencies[len(latencies)*99/100])

	for _, check := range []struct {
		label     string
		wantIndex string
		query     string
		args      []any
	}{
		{
			label:     "EXPLAIN_FIND_PRIMARY_OPT",
			wantIndex: "Index",
			query:     `SELECT uuid, external_id, status FROM session_threads WHERE workspace_uuid = $1 AND session_uuid = $2 AND parent_thread_uuid IS NULL AND deleted_at IS NULL ORDER BY created_at ASC, uuid ASC LIMIT 1`,
			args:      []any{wsUUID, longSessionUUID},
		},
		{
			label:     "EXPLAIN_FIND_LATEST_STATUS_UUID",
			wantIndex: "Index",
			query:     `SELECT uuid, external_id, event_type, payload FROM session_events WHERE workspace_uuid = $1 AND session_uuid = $2 AND deleted_at IS NULL AND event_type IN ('session.thread_status_running','session.thread_status_idle','session.thread_status_rescheduled','session.thread_status_terminated') AND payload->>'session_thread_id' = $3 ORDER BY id DESC LIMIT 1`,
			args:      []any{wsUUID, longSessionUUID, longThreadExt},
		},
		{
			label:     "EXPLAIN_FIND_LATEST_SESSION_RUNNING_UUID",
			wantIndex: "session_events_workspace_session_status_id_v1_idx",
			query:     `SELECT uuid, external_id, processed_at FROM session_events WHERE workspace_uuid = $1 AND session_uuid = $2 AND event_type = 'session.status_running' AND deleted_at IS NULL ORDER BY id DESC LIMIT 1`,
			args:      []any{wsUUID, longSessionUUID},
		},
		{
			label:     "EXPLAIN_LIST_MODEL_PAYLOADS_UUID",
			wantIndex: "session_events_workspace_session_model_end_v1_idx",
			query:     `SELECT payload FROM session_events e WHERE e.workspace_uuid = $1 AND e.session_uuid = $2 AND e.event_type = 'span.model_request_end' AND e.deleted_at IS NULL`,
			args:      []any{wsUUID, longSessionUUID},
		},
		{
			label:     "EXPLAIN_LIST_TOOL_RESULTS_UUID",
			wantIndex: "session_events_workspace_session_tool_result_v1_idx",
			query:     `SELECT payload FROM session_events e WHERE e.workspace_uuid = $1 AND e.session_uuid = $2 AND e.event_type = 'agent.tool_result' AND e.deleted_at IS NULL`,
			args:      []any{wsUUID, longSessionUUID},
		},
		{
			label:     "EXPLAIN_ACTIVATION_EVENTS_OPT",
			wantIndex: "Index",
			query:     `SELECT uuid, external_id, event_type, payload FROM session_events WHERE organization_uuid = $1 AND workspace_uuid = $2 AND session_uuid = $3 AND event_type IN ('user.message', 'user.interrupt', 'user.custom_tool_result', 'user.tool_confirmation', 'user.tool_result') AND deleted_at IS NULL ORDER BY created_at ASC, id ASC`,
			args:      []any{orgUUID, wsUUID, longSessionUUID},
		},
	} {
		plan := explainPlanText(t, ctx, sqlDB, check.query, check.args...)
		t.Logf("%s:\n%s", check.label, plan)
		if !strings.Contains(plan, check.wantIndex) {
			t.Fatalf("%s did not use expected index %q:\n%s", check.label, check.wantIndex, plan)
		}
	}
}

func TestPerfMigrations200To202ConcurrentIndexesPostgres(t *testing.T) {
	const baseVersion int64 = 200 - 1
	ctx, database, provider, store := setupPerfMigrationTest(t, baseVersion)
	for _, item := range []struct {
		fromVersion int64
		toVersion   int64
		indexName   string
	}{
		{baseVersion, 200, "session_events_workspace_session_status_id_v1_idx"},
		{200, 201, "session_events_workspace_session_model_end_v1_idx"},
		{201, 202, "session_events_workspace_session_tool_result_v1_idx"},
	} {
		runMigrationCycle(t, ctx, database, provider, item.fromVersion, item.toVersion, []string{item.indexName}, func(t *testing.T) {
			execMapperFixtureSQL(t, ctx, store, `ANALYZE session_events`)
			assertIndexValidity(t, ctx, database, item.indexName, true)
		})
	}
}

func TestSessionCostAggregationMalformedAndFallbackPayloadsPostgres(t *testing.T) {
	d, _ := openScale5000Postgres(t)
	ctx := t.Context()
	sqlDB := d.SQLDB()
	const (
		orgUUID   = "a1350000-0000-0000-0000-000000000101"
		wsUUID    = "a1350000-0000-0000-0000-000000000102"
		envUUID   = "a1350000-0000-0000-0000-000000000103"
		agentUUID = "a1350000-0000-0000-0000-000000000104"
		keyUUID   = "a1350000-0000-0000-0000-000000000105"
		sesUUID   = "a1350000-0000-0000-0000-000000000106"
		thrUUID   = "a1350000-0000-0000-0000-000000000107"
		sesExt    = "sesn_malformed_cost_01"
		thrExt    = "sthr_malformed_cost_01"
	)
	now := time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC)
	resetAndSeedScaleWorkspace(t, ctx, sqlDB, orgUUID, wsUUID, envUUID, agentUUID, "mcost")
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 'env_mcost', $7, 'agent_mcost', 1, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, $8, $8)`, sesUUID, sesExt, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, now)
	execScaleSQL(t, ctx, sqlDB, `INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, $7, $7)`, thrUUID, thrExt, orgUUID, wsUUID, sesUUID, sesExt, now)

	payloads := []string{
		`{"id":"m1","type":"span.model_request_end","billing":{"currency":"USD","list_cost":"0.125"}}`,
		`{"id":"m2","type":"span.model_request_end","billing":{"currency":"USD","list_cost":""}}`,
		`{"id":"m3","type":"span.model_request_end","billing":{"currency":"USD","list_cost":"NaN"}}`,
		`{"id":"m4","type":"span.model_request_end","billing":{"currency":"USD","list_cost":"abc"}}`,
		`{"id":"m5","type":"span.model_request_end","billing":{"currency":"USD","list_cost":null}}`,
		`{"id":"m6","type":"span.model_request_end","billing":{"currency":"USD","list_cost":true}}`,
		`{"id":"m7","type":"span.model_request_end","billing":{"currency":"USD","list_cost":{}}}`,
		`{"id":"m8","type":"span.model_request_end","billing":{"currency":"USD","list_cost":"1e-5"}}`,
		`{"id":"m9","type":"span.model_request_end","billing":{"currency":"USD","list_cost":1.25}}`,
		`{"id":"m10","type":"span.model_request_end","billing":{"currency":"USD","list_cost":"25"}}`,
		`{"id":"m11","type":"span.model_request_end","billing":null,"model_usage":{"input_tokens":1000000},"_model_price":{"input_tokens_per_million_usd":"3"}}`,
		`{"id":"m12","type":"span.model_request_end","model_usage":{"input_tokens":1000000},"_model_price":{"input_tokens_per_million_usd":"2"}}`,
		`{"id":"m13","type":"span.model_request_end","billing":"corrupt","model_usage":{"output_tokens":1000000},"_model_price":{"output_tokens_per_million_usd":"4"}}`,
		`{"id":"m14","type":"span.model_request_end","billing":{"currency":"EUR","list_cost":"9.99"}}`,
	}
	want := new(big.Rat)
	for i, raw := range payloads {
		want.Add(want, modelRequestDollars([]byte(raw)))
		execScaleSQL(t, ctx, sqlDB, `
			INSERT INTO session_events (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'span.model_request_end', $8::jsonb, $9, $9)`,
			fmt.Sprintf("sevt_mcost_%d", i+1), orgUUID, wsUUID, sesUUID, sesExt, thrUUID, thrExt, raw, now.Add(time.Duration(i)*time.Second))
	}
	totals, err := d.SumSessionCostTotals(ctx, wsUUID, sesExt)
	if err != nil {
		t.Fatalf("SumSessionCostTotals: %v", err)
	}
	if got, ok := new(big.Rat).SetString(totals.ModelCostUSD); !ok || got.Cmp(want) != 0 {
		t.Fatalf("SumSessionCostTotals ModelCostUSD = %q, want exact %s", totals.ModelCostUSD, want.FloatString(6))
	}
	updatedUsage, err := usageListCostWithRuntime(ctx, d.mapperDB, wsUUID, sesUUID, sesExt, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("usageListCostWithRuntime: %v", err)
	}
	var parsed struct {
		ModelCostUSD string `json:"model_cost_usd"`
	}
	if err := json.Unmarshal(updatedUsage, &parsed); err != nil {
		t.Fatalf("unmarshal updatedUsage: %v", err)
	}
	if gotSummary, ok := new(big.Rat).SetString(parsed.ModelCostUSD); !ok || gotSummary.Cmp(want) != 0 {
		t.Fatalf("usageListCostWithRuntime model_cost_usd = %q, want exact %s", parsed.ModelCostUSD, want.FloatString(6))
	}
}
