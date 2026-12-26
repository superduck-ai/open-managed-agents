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

	"github.com/superduck-ai/yourbatis"
)

func collectPlanNodeTypes(root queryPlanNode) []string {
	var types []string
	var walk func(queryPlanNode)
	walk = func(n queryPlanNode) {
		if n.NodeType != "" {
			types = append(types, n.NodeType)
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(root)
	return types
}

func assertNoEventScanOrWindow(t *testing.T, label string, plan queryPlanNode) {
	t.Helper()
	seqScans, indexes, _, _ := collectQueryPlanSummary(plan)
	nodeTypes := collectPlanNodeTypes(plan)
	for _, table := range []string{"session_events", "session_threads", "session_thread_activity_spans"} {
		if containsString(seqScans, table) {
			t.Fatalf("%s seq scanned %s: seqScans=%v indexes=%v", label, table, seqScans, indexes)
		}
	}
	for _, idx := range indexes {
		if strings.Contains(idx, "session_event") || strings.Contains(idx, "session_activity_status") || strings.Contains(idx, "activity_spans") {
			t.Fatalf("%s scanned history index %s", label, idx)
		}
	}
	for _, nt := range nodeTypes {
		if nt == "WindowAgg" || nt == "Aggregate" {
			t.Fatalf("%s executed unexpected %s node: %v", label, nt, nodeTypes)
		}
	}
}

func assertNoEventScan(t *testing.T, label string, plan queryPlanNode) {
	t.Helper()
	seqScans, indexes, _, _ := collectQueryPlanSummary(plan)
	for _, table := range []string{"session_events", "session_thread_activity_spans"} {
		if containsString(seqScans, table) {
			t.Fatalf("%s seq scanned %s: seqScans=%v indexes=%v", label, table, seqScans, indexes)
		}
	}
	for _, idx := range indexes {
		if strings.Contains(idx, "session_event") || strings.Contains(idx, "session_activity_status") || strings.Contains(idx, "activity_spans") {
			t.Fatalf("%s scanned history index %s", label, idx)
		}
	}
}

func insertActivityTestEvent(t *testing.T, ctx context.Context, database *sql.DB, wsUUID, sessUUID, sessExt, threadUUID, threadExt, payloadThread, eventID, eventType string, seq int, at time.Time) {
	t.Helper()
	execClaimTest(t, ctx, database, `
		INSERT INTO session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at
		) VALUES (
			gen_random_uuid(), $1,
			(SELECT organization_uuid FROM sessions WHERE uuid = $3::uuid),
			$2::uuid, $3::uuid, $4, $5::uuid, $6, $7,
			jsonb_build_object('session_thread_id', $8::text),
			$9, $10::timestamptz, $10::timestamptz
		)
	`, eventID, wsUUID, sessUUID, sessExt, threadUUID, threadExt, eventType, payloadThread, seq, at)
}

func readActivitySeconds(t *testing.T, raw []byte) float64 {
	t.Helper()
	var payload struct {
		ActiveSeconds float64 `json:"active_seconds"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode activity JSON %s: %v", string(raw), err)
	}
	return payload.ActiveSeconds
}

func TestSessionActivityCountersParityAndPlansPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}

	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	const (
		orgUUID  = "e1000000-0000-4000-8000-000000000001"
		wsUUID   = "e2000000-0000-4000-8000-000000000001"
		envUUID  = "e3000000-0000-4000-8000-000000000001"
		sessUUID = "e4000000-0000-4000-8000-000000000001"
		thrdRoot = "e5000000-0000-4000-8000-000000000001"
		thrdA    = "e5000000-0000-4000-8000-000000000002"
		thrdB    = "e5000000-0000-4000-8000-000000000003"
		sessExt  = "sesn_counter_parity"
	)

	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Counter Org')`, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'wrk_counter', $2, 'Counter WS')`, wsUUID, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, 'env_counter', $2, $3, 'Env', '{"type":"cloud"}'::jsonb)`, envUUID, orgUUID, wsUUID)
	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'env_counter', gen_random_uuid(), 'agent_counter', 1, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, $6, $6)`, sessUUID, sessExt, orgUUID, wsUUID, envUUID, base)
	for _, th := range []struct {
		uuid, ext string
		parent    any
	}{
		{thrdRoot, "root", nil},
		{thrdA, "a", thrdRoot},
		{thrdB, "b", thrdRoot},
	} {
		execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, parent_thread_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0, $8, $8)`, th.uuid, th.ext, sessExt, orgUUID, wsUUID, sessUUID, th.parent, base)
	}
	execClaimTest(t, ctx, database, `INSERT INTO session_cost_rollups (workspace_uuid, session_uuid, model_base, model_delta, tool_base, input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, cache_write_5m_tokens, cache_write_1h_tokens, web_search_requests, list_cost_micro_cents, model_request_ms) VALUES ($1, $2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)`, wsUUID, sessUUID)

	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	sessMapper := NewSessionMapper(store)
	threadMapper := NewSessionThreadMapper(store)
	usageMapper := NewSessionUsageMapper(store)

	apply := func(threadExt, status string, at time.Time) {
		t.Helper()
		err := store.Transaction(ctx, func(tx yourbatis.Executor) error {
			sess, err := lockSessionForEvents(ctx, NewSessionMapper(tx), wsUUID, sessExt)
			if err != nil {
				return err
			}
			th, err := NewSessionThreadMapper(tx).FindEventThread(ctx, wsUUID, sess.UUID, threadExt)
			if err != nil {
				return err
			}
			nextSess, nextTh, _ := sess.Activity.ApplyThreadTransition(th.activityState(), th.Status, status, at)
			if _, err := NewSessionThreadMapper(tx).SetStatusAndActivity(ctx, threadStatusActivityParams{
				WorkspaceUUID:     wsUUID,
				SessionExternalID: sessExt,
				ThreadExternalID:  threadExt,
				Status:            status,
				Activity:          nextTh,
			}); err != nil {
				return err
			}
			_, err = NewSessionMapper(tx).SetActivity(ctx, wsUUID, sessExt, nextSess)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	apply("root", "running", base)
	apply("root", "running", base.Add(time.Second))
	apply("a", "running", base.Add(2*time.Second))
	apply("b", "running", base.Add(3*time.Second))
	apply("a", "idle", base.Add(8*time.Second))
	apply("a", "idle", base.Add(9*time.Second))
	apply("b", "idle", base.Add(9*time.Second))
	apply("root", "idle", base.Add(10*time.Second))

	sessRow, found, err := sessMapper.FindByExternalID(ctx, wsUUID, sessExt)
	if err != nil || !found {
		t.Fatalf("FindByExternalID: found=%t err=%v", found, err)
	}
	sess := sessRow.session()
	if gotU, gotS := readActivitySeconds(t, sess.Usage), readActivitySeconds(t, sess.Stats); gotU != 10 || gotS != 22 {
		t.Fatalf("session activity got usage=%g stats=%g want usage=10 stats=22", gotU, gotS)
	}
	if got := readActivitySeconds(t, sessRow.Usage); got != 0 {
		t.Fatalf("persisted sessions.usage should not store active_seconds, got %g", got)
	}
	threadARow, err := threadMapper.FindByExternalID(ctx, wsUUID, sessExt, "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := readActivitySeconds(t, threadARow.thread().Usage); got != 6 {
		t.Fatalf("thread a activity got=%g want=6", got)
	}
	threadBRow, err := threadMapper.FindByExternalID(ctx, wsUUID, sessExt, "b")
	if err != nil {
		t.Fatal(err)
	}
	if got := readActivitySeconds(t, threadBRow.thread().Usage); got != 6 {
		t.Fatalf("thread b activity got=%g want=6", got)
	}
	if got, err := usageMapper.SumActiveSeconds(ctx, usageTotalsParams(wsUUID, sessExt, "")); err != nil || got != 10 {
		t.Fatalf("SumActiveSeconds(session) = %g err=%v want 10", got, err)
	}
	if got, err := usageMapper.SumActiveSeconds(ctx, usageTotalsParams(wsUUID, sessExt, "a")); err != nil || got != 6 {
		t.Fatalf("SumActiveSeconds(thread a) = %g err=%v want 6", got, err)
	}
	rollup, found, err := usageMapper.ReadRollup(ctx, usageTotalsParams(wsUUID, sessExt, ""))
	if err != nil || !found || rollup.ActiveSeconds != 10 {
		t.Fatalf("ReadRollup active_seconds=%g found=%t err=%v want 10", rollup.ActiveSeconds, found, err)
	}

	var spansTable *string
	if err := database.QueryRowContext(ctx, `SELECT to_regclass('session_thread_activity_spans')`).Scan(&spansTable); err != nil {
		t.Fatal(err)
	}
	if spansTable != nil {
		t.Fatalf("expected session_thread_activity_spans dropped, got %s", *spansTable)
	}
	if _, err := database.ExecContext(ctx, `UPDATE sessions SET activity_active_threads = -1 WHERE uuid = $1`, sessUUID); err == nil {
		t.Fatal("expected negative activity_active_threads rejected by CHECK constraint")
	}

	execClaimTest(t, ctx, database, `VACUUM ANALYZE sessions`)
	execClaimTest(t, ctx, database, `VACUUM ANALYZE session_threads`)
	execClaimTest(t, ctx, database, `VACUUM ANALYZE session_events`)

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

	for _, item := range []struct {
		label  string
		bound  yourbatis.BoundSQL
		strict bool
	}{
		{"LockByUUID", buildSessionMapperLockByUUID(yourbatis.DialectPostgres, wsUUID, sessUUID), true},
		{"LockSessionForEvents", buildSessionMapperLockSessionForEvents(yourbatis.DialectPostgres, wsUUID, sessExt), true},
		{"LockForRecovery", buildSessionMapperLockForRecovery(yourbatis.DialectPostgres, wsUUID, sessUUID), true},
		{"LockForResourceMutation", buildSessionMapperLockForResourceMutation(yourbatis.DialectPostgres, wsUUID, sessExt), true},
		{"FindByExternalID", buildSessionMapperFindByExternalID(yourbatis.DialectPostgres, wsUUID, sessExt), true},
		{"ListPage", buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageMapperParams{WorkspaceUUID: wsUUID, Descending: true, FetchLimit: 20}), true},
		{"ThreadFindByExternalID", buildSessionThreadMapperFindByExternalID(yourbatis.DialectPostgres, wsUUID, sessExt, "a"), false},
		{"ThreadList", buildSessionThreadMapperList(yourbatis.DialectPostgres, wsUUID, sessExt), false},
		{"ReadRollup", buildSessionUsageMapperReadRollup(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "")), true},
		{"SumActiveSecondsSession", buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "")), true},
		{"SumActiveSecondsThread", buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "a")), false},
	} {
		plan := explainAnalyzeJSONPlan(t, item.bound.SQL, item.bound.Values(), queryExplain)
		if item.strict {
			assertNoEventScanOrWindow(t, item.label, plan)
		} else {
			assertNoEventScan(t, item.label, plan)
		}
	}
}

func TestSessionActivityRefcountBackfillAndRollbackPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}

	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, 232); err != nil {
		t.Fatalf("apply migrations up to 232: %v", err)
	}

	const (
		orgUUID      = "f1000000-0000-4000-8000-000000000001"
		wsUUID       = "f2000000-0000-4000-8000-000000000001"
		envUUID      = "f3000000-0000-4000-8000-000000000001"
		closedSess   = "f4000000-0000-4000-8000-000000000001"
		liveSess     = "f4000000-0000-4000-8000-000000000002"
		closedThread = "f5000000-0000-4000-8000-000000000001"
		liveThread   = "f5000000-0000-4000-8000-000000000002"
	)

	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Backfill Org')`, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'wrk_backfill', $2, 'Backfill WS')`, wsUUID, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, 'env_backfill', $2, $3, 'Env', '{"type":"cloud"}'::jsonb)`, envUUID, orgUUID, wsUUID)
	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at) VALUES ($1, 'ses_closed', $3, $4, $5, 'env_backfill', gen_random_uuid(), 'agent_bf', 1, '{}'::jsonb, 'idle', '{"active_seconds":99,"input_tokens":7}'::jsonb, '{}'::jsonb, $6, $6), ($2, 'ses_live', $3, $4, $5, 'env_backfill', gen_random_uuid(), 'agent_bf', 1, '{}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, $6, $6)`, closedSess, liveSess, orgUUID, wsUUID, envUUID, base)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, created_at, updated_at) VALUES ($1, 't_closed', 'ses_closed', $3, $4, $5, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0, $7, $8), ($2, 't_live', 'ses_live', $3, $4, $6, '{}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, true, true, 0, $7, $7)`, closedThread, liveThread, orgUUID, wsUUID, closedSess, liveSess, base, base.Add(15*time.Second))

	insertActivityTestEvent(t, ctx, database, wsUUID, closedSess, "ses_closed", closedThread, "t_closed", "t_closed", "bf_c_r", "session.thread_status_running", 1, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, closedSess, "ses_closed", closedThread, "t_closed", "t_closed", "bf_c_i", "session.thread_status_idle", 2, base.Add(15*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, liveSess, "ses_live", liveThread, "t_live", "t_live", "bf_l_r", "session.thread_status_running", 1, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, liveSess, "ses_live", liveThread, "t_live", "t_live", "bf_l_sr", "session.status_running", 2, base)

	if _, err := provider.UpTo(ctx, 233); err != nil {
		t.Fatalf("apply migration 233: %v", err)
	}

	var activeThreads int
	var unionMicros, sumMicros int64
	var hasActiveKey bool
	if err := database.QueryRowContext(ctx, `SELECT activity_active_threads, activity_union_micros, activity_sum_micros, usage ? 'active_seconds' FROM sessions WHERE uuid = $1`, closedSess).Scan(&activeThreads, &unionMicros, &sumMicros, &hasActiveKey); err != nil {
		t.Fatal(err)
	}
	if activeThreads != 0 || unionMicros != 15_000_000 || sumMicros != 15_000_000 || hasActiveKey {
		t.Fatalf("closed backfill mismatch: active=%d union=%d sum=%d hasActiveKey=%t", activeThreads, unionMicros, sumMicros, hasActiveKey)
	}
	var liveActive int
	var runtimeSince *time.Time
	if err := database.QueryRowContext(ctx, `SELECT activity_active_threads, runtime_running_since FROM sessions WHERE uuid = $1`, liveSess).Scan(&liveActive, &runtimeSince); err != nil {
		t.Fatal(err)
	}
	if liveActive != 1 || runtimeSince == nil {
		t.Fatalf("live backfill mismatch: active=%d runtimeSince=%v", liveActive, runtimeSince)
	}

	if _, err := provider.DownTo(ctx, 232); err != nil {
		t.Fatalf("rollback migration 233: %v", err)
	}
}

func TestSessionUsageEventMatchesGetAndIncludesContractFieldsPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}

	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	const (
		orgUUID   = "a1000000-0000-4000-8000-000000000001"
		wsUUID    = "a2000000-0000-4000-8000-000000000001"
		envUUID   = "a3000000-0000-4000-8000-000000000001"
		sessUUID  = "a4000000-0000-4000-8000-000000000001"
		thrdUUID  = "a5000000-0000-4000-8000-000000000001"
		sessExt   = "sesn_usage_parity"
		threadExt = "sthr_usage_parity"
	)

	base := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Microsecond)
	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Parity Org')`, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'wrk_parity', $2, 'Parity WS')`, wsUUID, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, 'env_parity', $2, $3, 'Env', '{"type":"cloud"}'::jsonb)`, envUUID, orgUUID, wsUUID)
	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, activity_active_threads, activity_union_micros, activity_sum_micros, activity_last_at, runtime_running_since, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'env_parity', gen_random_uuid(), 'agent_parity', 1, '{}'::jsonb, 'running', '{"input_tokens":100,"output_tokens":50}'::jsonb, '{}'::jsonb, 1, 0, 0, $6, $6, $6, $6)`, sessUUID, sessExt, orgUUID, wsUUID, envUUID, base)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, activity_running_since, activity_closed_micros, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, true, true, 0, $7, 0, $7, $7)`, thrdUUID, threadExt, sessExt, orgUUID, wsUUID, sessUUID, base)
	execClaimTest(t, ctx, database, `INSERT INTO session_cost_rollups (workspace_uuid, session_uuid, model_base, model_delta, tool_base, input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, cache_write_5m_tokens, cache_write_1h_tokens, web_search_requests, list_cost_micro_cents, model_request_ms) VALUES ($1, $2, '0', 0, '0', 100, 50, 0, 0, 0, 0, 0, 0, 0)`, wsUUID, sessUUID)

	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	endAt := base.Add(12102 * time.Millisecond).Add(321 * time.Microsecond)
	var settledEvents []SessionEvent
	err := store.Transaction(ctx, func(tx yourbatis.Executor) error {
		sess, err := lockSessionForEvents(ctx, NewSessionMapper(tx), wsUUID, sessExt)
		if err != nil {
			return err
		}
		primaryRow, err := NewSessionThreadMapper(tx).FindEventPrimary(ctx, wsUUID, sess.UUID)
		if err != nil {
			return err
		}
		primary := primaryRow.thread(sess)
		batch := []SessionEvent{
			{UUID: "b1000000-0000-4000-8000-000000000001", ExternalID: "sevt_ti", EventType: "session.thread_status_idle", StatusThreadID: threadExt, Payload: []byte(`{"type":"session.thread_status_idle","session_thread_id":"sthr_usage_parity"}`), CreatedAt: endAt, ProcessedAt: endAt},
			{UUID: "b1000000-0000-4000-8000-000000000002", ExternalID: "sevt_u", EventType: "session.usage", CreatedAt: endAt, ProcessedAt: endAt},
			{UUID: "b1000000-0000-4000-8000-000000000003", ExternalID: "sevt_si", EventType: "session.status_idle", Payload: []byte(`{"type":"session.status_idle"}`), CreatedAt: endAt, ProcessedAt: endAt},
		}
		var checks eventThreadChecks
		var ok bool
		settledEvents, ok, err = tryInsertIdleSettlementBatchTx(ctx, tx, &sess, &primary, &checks, batch, nil)
		if err != nil {
			return err
		}
		if !ok {
			t.Fatal("expected idle batch settlement path to run")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var evPayload struct {
		Usage map[string]any `json:"usage"`
	}
	for _, ev := range settledEvents {
		if ev.EventType == "session.usage" {
			if err := json.Unmarshal(ev.Payload, &evPayload); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, key := range []string{"active_seconds", "cache_creation", "server_tool_use", "list_cost", "model_cost_usd", "tool_cost_usd", "model_request_milliseconds", "session_active_milliseconds", "budget"} {
		if _, ok := evPayload.Usage[key]; !ok {
			t.Fatalf("session.usage missing required field %q: %+v", key, evPayload.Usage)
		}
	}
	sessRow, found, err := NewSessionMapper(store).FindByExternalID(ctx, wsUUID, sessExt)
	if err != nil || !found {
		t.Fatalf("FindByExternalID: found=%t err=%v", found, err)
	}
	getActive := readActivitySeconds(t, sessRow.session().Usage)
	evActive, _ := evPayload.Usage["active_seconds"].(float64)
	if evActive != 12.102321 || getActive != 12.102321 {
		t.Fatalf("active_seconds mismatch: event=%g get=%g want 12.102321", evActive, getActive)
	}
	var hasPersistedActive bool
	if err := database.QueryRowContext(ctx, `SELECT usage ? 'active_seconds' FROM sessions WHERE uuid = $1`, sessUUID).Scan(&hasPersistedActive); err != nil {
		t.Fatal(err)
	}
	if hasPersistedActive {
		t.Fatal("sessions.usage must not persist active_seconds")
	}
}
