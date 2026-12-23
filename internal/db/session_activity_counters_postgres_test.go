//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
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
	if containsString(seqScans, "session_events") || containsString(seqScans, "session_threads") {
		t.Fatalf("%s seq scanned history tables: seqScans=%v indexes=%v", label, seqScans, indexes)
	}
	for _, idx := range indexes {
		if strings.Contains(idx, "session_event") || strings.Contains(idx, "session_activity_status") {
			t.Fatalf("%s scanned session_events index %s", label, idx)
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
	if containsString(seqScans, "session_events") {
		t.Fatalf("%s seq scanned session_events: seqScans=%v indexes=%v", label, seqScans, indexes)
	}
	for _, idx := range indexes {
		if strings.Contains(idx, "session_event") || strings.Contains(idx, "session_activity_status") {
			t.Fatalf("%s scanned session_events index %s", label, idx)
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

	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'running', updated_at = $2 WHERE uuid = $1`, thrdRoot, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdRoot, "root", "root", "evt_root_r1", "session.thread_status_running", 1, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdRoot, "root", "root", "evt_root_r1_dup", "session.thread_status_running", 2, base.Add(time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdRoot, "root", "b", "evt_mirror_ignored", "session.thread_status_running", 3, base.Add(time.Second))
	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'running', updated_at = $2 WHERE uuid = $1`, thrdA, base.Add(2*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdA, "a", "a", "evt_a_r1", "session.thread_status_running", 1, base.Add(2*time.Second))
	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'running', updated_at = $2 WHERE uuid = $1`, thrdB, base.Add(3*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdB, "b", "b", "evt_b_r1", "session.thread_status_running", 1, base.Add(3*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdA, "a", "a", "evt_a_i1", "session.thread_status_idle", 2, base.Add(8*time.Second))
	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'idle', updated_at = $2 WHERE uuid = $1`, thrdA, base.Add(8*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdA, "a", "a", "evt_a_i1_dup", "session.thread_status_idle", 3, base.Add(9*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdB, "b", "b", "evt_b_i1", "session.thread_status_idle", 2, base.Add(9*time.Second))
	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'idle', updated_at = $2 WHERE uuid = $1`, thrdB, base.Add(9*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdRoot, "root", "root", "evt_root_i1", "session.thread_status_idle", 4, base.Add(10*time.Second))
	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'idle', updated_at = $2 WHERE uuid = $1`, thrdRoot, base.Add(10*time.Second))

	var dirty bool
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, sessUUID).Scan(&dirty); err != nil || dirty {
		t.Fatalf("expected clean session counter after monotonic concurrent events: dirty=%t err=%v", dirty, err)
	}
	sessRow, found, err := sessMapper.FindByExternalID(ctx, wsUUID, sessExt)
	if err != nil || !found {
		t.Fatalf("FindByExternalID: found=%t err=%v", found, err)
	}
	if gotU, gotS := readActivitySeconds(t, sessRow.Activity.Usage), readActivitySeconds(t, sessRow.Activity.Stats); gotU != 10 || gotS != 22 {
		t.Fatalf("session activity got usage=%g stats=%g want usage=10 stats=22", gotU, gotS)
	}
	threadARow, err := threadMapper.FindByExternalID(ctx, wsUUID, sessExt, "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := readActivitySeconds(t, threadARow.Activity.Usage); got != 6 {
		t.Fatalf("thread a activity got=%g want=6", got)
	}
	threadBRow, err := threadMapper.FindByExternalID(ctx, wsUUID, sessExt, "b")
	if err != nil {
		t.Fatal(err)
	}
	if got := readActivitySeconds(t, threadBRow.Activity.Usage); got != 6 {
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
		{"FindByExternalID", buildSessionMapperFindByExternalID(yourbatis.DialectPostgres, wsUUID, sessExt), false},
		{"ListPage", buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageMapperParams{WorkspaceUUID: wsUUID, Descending: true, FetchLimit: 20}), false},
		{"ThreadFindByExternalID", buildSessionThreadMapperFindByExternalID(yourbatis.DialectPostgres, wsUUID, sessExt, "a"), false},
		{"ThreadList", buildSessionThreadMapperList(yourbatis.DialectPostgres, wsUUID, sessExt), false},
		{"ReadRollup", buildSessionUsageMapperReadRollup(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "")), false},
		{"SumActiveSecondsSession", buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "")), false},
		{"SumActiveSecondsThread", buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, usageTotalsParams(wsUUID, sessExt, "a")), false},
	} {
		plan := explainAnalyzeJSONPlan(t, item.bound.SQL, item.bound.Values(), queryExplain)
		if item.strict {
			assertNoEventScanOrWindow(t, item.label, plan)
		} else {
			assertNoEventScan(t, item.label, plan)
		}
	}

	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'running', updated_at = $2 WHERE uuid = $1`, thrdB, base.Add(12*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, sessUUID, sessExt, thrdB, "b", "b", "evt_b_r2", "session.thread_status_running", 3, base.Add(12*time.Second))
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, sessUUID).Scan(&dirty); err != nil || dirty {
		t.Fatalf("expected clean live session counter: dirty=%t err=%v", dirty, err)
	}
	liveRow, _, err := sessMapper.FindByExternalID(ctx, wsUUID, sessExt)
	if err != nil {
		t.Fatal(err)
	}
	var wantLive sessionActivityProjection
	if err := database.QueryRowContext(ctx, `SELECT oma_session_activity_projection(workspace_uuid, uuid, NULL, NOW(), usage, stats) FROM sessions WHERE uuid = $1`, sessUUID).Scan(&wantLive); err != nil {
		t.Fatal(err)
	}
	if math.Abs(readActivitySeconds(t, liveRow.Activity.Usage)-readActivitySeconds(t, wantLive.Usage)) > 1.0 {
		t.Fatalf("live usage mismatch: got=%s want=%s", liveRow.Activity.Usage, wantLive.Usage)
	}
	if math.Abs(readActivitySeconds(t, liveRow.Activity.Stats)-readActivitySeconds(t, wantLive.Stats)) > 1.0 {
		t.Fatalf("live stats mismatch: got=%s want=%s", liveRow.Activity.Stats, wantLive.Stats)
	}

	execClaimTest(t, ctx, database, `UPDATE session_threads SET status = 'terminated', updated_at = $2 WHERE uuid = $1`, thrdB, base.Add(14*time.Second))
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, sessUUID).Scan(&dirty); err != nil || !dirty {
		t.Fatalf("expected dirty session after direct thread termination: dirty=%t err=%v", dirty, err)
	}
	afterTerm, _, err := sessMapper.FindByExternalID(ctx, wsUUID, sessExt)
	if err != nil {
		t.Fatal(err)
	}
	if gotU, gotS := readActivitySeconds(t, afterTerm.Activity.Usage), readActivitySeconds(t, afterTerm.Activity.Stats); gotU != 12 || gotS != 24 {
		t.Fatalf("terminated fallback mismatch: usage=%g stats=%g want 12/24", gotU, gotS)
	}
}

func TestSessionActivityCountersFallbackTriggersAndBackfillPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}

	ctx, database, provider := newIsolatedMigrationTestDatabase(t, address)
	if _, err := provider.UpTo(ctx, 226); err != nil {
		t.Fatalf("apply migrations up to 226: %v", err)
	}

	const (
		orgUUID      = "f1000000-0000-4000-8000-000000000001"
		wsUUID       = "f2000000-0000-4000-8000-000000000001"
		envUUID      = "f3000000-0000-4000-8000-000000000001"
		closedSess   = "f4000000-0000-4000-8000-000000000001"
		liveSess     = "f4000000-0000-4000-8000-000000000002"
		closedThread = "f5000000-0000-4000-8000-000000000001"
		liveThread   = "f5000000-0000-4000-8000-000000000002"
		outOfOrder   = "f4000000-0000-4000-8000-000000000003"
		oooThread    = "f5000000-0000-4000-8000-000000000003"
	)

	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Backfill Org')`, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'wrk_backfill', $2, 'Backfill WS')`, wsUUID, orgUUID)
	execClaimTest(t, ctx, database, `INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config) VALUES ($1, 'env_backfill', $2, $3, 'Env', '{"type":"cloud"}'::jsonb)`, envUUID, orgUUID, wsUUID)

	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at) VALUES ($1, 'ses_closed', $3, $4, $5, 'env_backfill', gen_random_uuid(), 'agent_bf', 1, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, $6, $6), ($2, 'ses_live', $3, $4, $5, 'env_backfill', gen_random_uuid(), 'agent_bf', 1, '{}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, $6, $6)`, closedSess, liveSess, orgUUID, wsUUID, envUUID, base)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, created_at, updated_at) VALUES ($1, 't_closed', 'ses_closed', $3, $4, $5, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0, $7, $8), ($2, 't_live', 'ses_live', $3, $4, $6, '{}'::jsonb, 'running', '{}'::jsonb, '{}'::jsonb, true, true, 0, $7, $7)`, closedThread, liveThread, orgUUID, wsUUID, closedSess, liveSess, base, base.Add(15*time.Second))

	insertActivityTestEvent(t, ctx, database, wsUUID, closedSess, "ses_closed", closedThread, "t_closed", "t_closed", "bf_c_r", "session.thread_status_running", 1, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, closedSess, "ses_closed", closedThread, "t_closed", "t_closed", "bf_c_i", "session.thread_status_idle", 2, base.Add(15*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, liveSess, "ses_live", liveThread, "t_live", "t_live", "bf_l_r", "session.thread_status_running", 1, base)

	if _, err := provider.UpTo(ctx, 227); err != nil {
		t.Fatalf("apply migration 227: %v", err)
	}

	var closedDirty, liveDirty bool
	var closedSpans int
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, closedSess).Scan(&closedDirty); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_thread_activity_spans WHERE workspace_uuid = $1 AND session_uuid = $2`, wsUUID, closedSess).Scan(&closedSpans); err != nil {
		t.Fatal(err)
	}
	if closedDirty || closedSpans != 1 {
		t.Fatalf("closed backfill mismatch: dirty=%t spans=%d", closedDirty, closedSpans)
	}
	store := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	sessMapper := NewSessionMapper(store)
	closedRow, _, err := sessMapper.FindByExternalID(ctx, wsUUID, "ses_closed")
	if err != nil {
		t.Fatal(err)
	}
	closedSession := closedRow.session()
	closedActive := readActivitySeconds(t, closedSession.Usage)
	closedStats := readActivitySeconds(t, closedSession.Stats)
	if closedActive != 15 || closedStats != 15 {
		t.Fatalf("closed FindByExternalID mismatch: active=%v stats=%v", closedActive, closedStats)
	}
	listed, err := sessMapper.ListPage(ctx, sessionPageMapperParams{WorkspaceUUID: wsUUID, FetchLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var listedClosed *Session
	for _, row := range listed {
		if row.UUID == closedSess {
			s := row.session()
			listedClosed = &s
			break
		}
	}
	if listedClosed == nil {
		t.Fatalf("closed session missing from ListPage")
	}
	listActive := readActivitySeconds(t, listedClosed.Usage)
	listStats := readActivitySeconds(t, listedClosed.Stats)
	if listActive != 15 || listStats != 15 {
		t.Fatalf("closed ListPage mismatch: active=%v stats=%v", listActive, listStats)
	}
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, liveSess).Scan(&liveDirty); err != nil || !liveDirty {
		t.Fatalf("expected live session dirty after backfill: dirty=%t err=%v", liveDirty, err)
	}
	execClaimTest(t, ctx, database, `INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, usage, stats, created_at, updated_at) VALUES ($1, 'ses_ooo', $2, $3, $4, 'env_backfill', gen_random_uuid(), 'agent_bf', 1, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, $5, $5)`, outOfOrder, orgUUID, wsUUID, envUUID, base)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid, agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq, created_at, updated_at) VALUES ($1, 't_ooo', 'ses_ooo', $2, $3, $4, '{}'::jsonb, 'idle', '{}'::jsonb, '{}'::jsonb, true, true, 0, $5, $6)`, oooThread, orgUUID, wsUUID, outOfOrder, base, base.Add(10*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, outOfOrder, "ses_ooo", oooThread, "t_ooo", "t_ooo", "ooo_r1", "session.thread_status_running", 1, base)
	insertActivityTestEvent(t, ctx, database, wsUUID, outOfOrder, "ses_ooo", oooThread, "t_ooo", "t_ooo", "ooo_i1", "session.thread_status_idle", 2, base.Add(10*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, outOfOrder, "ses_ooo", oooThread, "t_ooo", "t_ooo", "ooo_r2", "session.thread_status_running", 3, base.Add(2*time.Second))
	insertActivityTestEvent(t, ctx, database, wsUUID, outOfOrder, "ses_ooo", oooThread, "t_ooo", "t_ooo", "ooo_i2", "session.thread_status_idle", 4, base.Add(8*time.Second))

	var oooDirty bool
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, outOfOrder).Scan(&oooDirty); err != nil || !oooDirty {
		t.Fatalf("expected dirty session on out-of-order event: dirty=%t err=%v", oooDirty, err)
	}
	oooRow, _, err := sessMapper.FindByExternalID(ctx, wsUUID, "ses_ooo")
	if err != nil {
		t.Fatal(err)
	}
	if got := readActivitySeconds(t, oooRow.Activity.Usage); got != 10 {
		t.Fatalf("out-of-order fallback mismatch: got=%g want=10", got)
	}

	execClaimTest(t, ctx, database, `UPDATE session_events SET deleted_at = NOW() WHERE external_id = 'bf_c_i'`)
	if err := database.QueryRowContext(ctx, `SELECT activity_dirty FROM sessions WHERE uuid = $1`, closedSess).Scan(&closedDirty); err != nil || !closedDirty {
		t.Fatalf("expected dirty session after event soft delete: dirty=%t err=%v", closedDirty, err)
	}

	if _, err := provider.DownTo(ctx, 226); err != nil {
		t.Fatalf("rollback migration 227: %v", err)
	}
}
