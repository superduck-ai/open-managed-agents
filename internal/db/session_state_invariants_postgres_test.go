//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
)

func seedStateInvariantSession(t *testing.T, store *DB, database *sql.DB, scope TranscriptScope, sessionStatus, threadStatus string, epoch int64) (Session, SessionThread) {
	t.Helper()
	sessionUUID := seedTranscriptArchiveSession(t, database, scope)
	sessionID := "ses_" + sessionUUID
	if _, err := database.ExecContext(
		t.Context(),
		`UPDATE sessions SET status = $1, environment_external_id = $2 WHERE uuid = $3`,
		sessionStatus, "env_"+sessionUUID, sessionUUID,
	); err != nil {
		t.Fatal(err)
	}
	workerStatus := sessionStatus
	if workerStatus != "running" && workerStatus != "idle" && workerStatus != "requires_action" {
		workerStatus = "idle"
	}
	if _, err := database.ExecContext(
		t.Context(),
		`UPDATE code_sessions cs
		 SET status = 'active',
		     current_worker_epoch = $1,
		     worker_status = $2,
		     environment_uuid = s.environment_uuid,
		     environment_external_id = s.environment_external_id
		 FROM sessions s
		 WHERE cs.uuid = $3 AND s.uuid = $4`,
		epoch, workerStatus, scope.CodeSessionUUID, sessionUUID,
	); err != nil {
		t.Fatal(err)
	}
	thread, err := store.CreateSessionThreadIfAbsent(t.Context(), SessionThread{
		UUID:              uuid.NewV4().String(),
		ExternalID:        "sthr_" + uuid.NewV4().String(),
		OrganizationUUID:  scope.OrganizationUUID,
		WorkspaceUUID:     scope.WorkspaceUUID,
		SessionUUID:       sessionUUID,
		SessionExternalID: sessionID,
		AgentSnapshot:     json.RawMessage(`{}`),
		Status:            threadStatus,
		Usage:             json.RawMessage(`{}`),
		Stats:             json.RawMessage(`{}`),
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	session, found, err := store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || !found {
		t.Fatalf("load seeded session: found=%t err=%v", found, err)
	}
	return session, thread
}

func seedCloudEnvironmentAndRunningSandbox(t *testing.T, database *sql.DB, session Session, codeSessionExternalID, providerSandboxID string) (string, string) {
	t.Helper()
	if _, err := database.ExecContext(
		t.Context(),
		`INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, '{"type":"cloud"}'::jsonb, NOW(), NOW())
		 ON CONFLICT (uuid) DO NOTHING`,
		session.EnvironmentUUID, session.EnvironmentExternalID, session.OrganizationUUID, session.WorkspaceUUID, "cloud-env-"+session.EnvironmentUUID,
	); err != nil {
		t.Fatal(err)
	}
	suffix := uuid.NewV4().String()
	workUUID, sandboxUUID := seedClaimWorkSandbox(t, t.Context(), database, codeSessionExternalID, "ewrk_"+suffix, "esbx_"+suffix, providerSandboxID)
	if _, err := database.ExecContext(t.Context(), `UPDATE environment_sandboxes SET state = 'running' WHERE uuid = $1`, sandboxUUID); err != nil {
		t.Fatal(err)
	}
	return workUUID, sandboxUUID
}

func TestTerminatedSessionMonotonicGuardPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, primary := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)

	if err := store.TouchCodeSessionWorkerActivityForEpoch(t.Context(), scope.CodeSessionExternalID, 1); err != nil {
		t.Fatalf("tx1 epoch activity check failed: %v", err)
	}
	_, removal, changed, err := store.ArchiveSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
	if err != nil || !changed || len(removal.CodeSessionIDs) != 1 {
		t.Fatalf("ArchiveSessionThread = (changed=%t, retired=%v, err=%v)", changed, removal.CodeSessionIDs, err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	_, workerErr := store.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		session.WorkspaceUUID,
		session.ExternalID,
		SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 1},
		nil,
		[]SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_late_running_" + uuid.NewV4().String(),
			EventType:   "session.status_running",
			Payload:     json.RawMessage(`{"type":"session.status_running"}`),
			CreatedAt:   now,
			ProcessedAt: now,
		}},
	)
	if !errors.Is(workerErr, ErrWorkerEpochMismatch) {
		t.Fatalf("stale worker after primary thread archive error = %v, want ErrWorkerEpochMismatch", workerErr)
	}

	for _, statusType := range []string{"session.status_running", "session.status_idle", "session.thread_status_running", "session.thread_status_idle"} {
		changes, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_unfenced_" + uuid.NewV4().String(),
			EventType:   statusType,
			Payload:     json.RawMessage(fmt.Sprintf(`{"type":%q}`, statusType)),
			CreatedAt:   now,
			ProcessedAt: now,
		}})
		if err != nil {
			t.Fatalf("unfenced %s returned unexpected error: %v", statusType, err)
		}
		if len(changes.Events) != 0 {
			t.Fatalf("unfenced %s appended %d events on terminated session", statusType, len(changes.Events))
		}
	}

	if _, err := store.SetSessionStatus(t.Context(), session.WorkspaceUUID, session.ExternalID, "running"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SetSessionStatus(running) on terminated session = %v, want ErrInvalidState", err)
	}
	rows, err := NewSessionMapper(store.mapperDB).SetStatus(t.Context(), session.WorkspaceUUID, session.ExternalID, "running")
	if err != nil || rows != 0 {
		t.Fatalf("SessionMapper.SetStatus on terminated session = (%d, %v), want (0, nil)", rows, err)
	}
	threadRows, err := NewSessionThreadMapper(store.mapperDB).SetStatus(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID, "running")
	if err != nil || threadRows != 0 {
		t.Fatalf("SessionThreadMapper.SetStatus on terminated thread = (%d, %v), want (0, nil)", threadRows, err)
	}

	reloadedSession, found, err := store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloadedSession.Status != "terminated" {
		t.Fatalf("reloaded session status = %q (found=%t err=%v), want terminated", reloadedSession.Status, found, err)
	}
	reloadedPrimary, err := store.GetSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
	if err != nil || reloadedPrimary.Status != "terminated" {
		t.Fatalf("reloaded primary status = %q (err=%v), want terminated", reloadedPrimary.Status, err)
	}
}

func TestStaleWorkerEpochFencePreventsNewTurnAndOrphanThreadPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, primary := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)

	if err := store.TouchCodeSessionWorkerActivityForEpoch(t.Context(), scope.CodeSessionExternalID, 1); err != nil {
		t.Fatalf("worker 1 tx1 failed: %v", err)
	}
	newEpoch, err := store.RotateManagedAgentCodeSessionCredentials(t.Context(), session, scope.CodeSessionExternalID, "hash_epoch_2")
	if err != nil || newEpoch != 2 {
		t.Fatalf("RotateManagedAgentCodeSessionCredentials = (%d, %v), want (2, nil)", newEpoch, err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	orphanChildID := "sthr_orphan_" + uuid.NewV4().String()
	staleMessageID := "sevt_stale_msg_" + uuid.NewV4().String()
	staleIdleID := "sevt_stale_idle_" + uuid.NewV4().String()
	_, staleErr := store.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		session.WorkspaceUUID,
		session.ExternalID,
		SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 1},
		[]SessionThread{{
			UUID:                   uuid.NewV4().String(),
			ExternalID:             orphanChildID,
			OrganizationUUID:       session.OrganizationUUID,
			WorkspaceUUID:          session.WorkspaceUUID,
			SessionUUID:            session.UUID,
			SessionExternalID:      session.ExternalID,
			ParentThreadUUID:       &primary.UUID,
			ParentThreadExternalID: &primary.ExternalID,
			AgentSnapshot:          json.RawMessage(`{"name":"subagent"}`),
			Status:                 "idle",
			Usage:                  json.RawMessage(`{}`),
			Stats:                  json.RawMessage(`{}`),
			CreatedAt:              now,
			UpdatedAt:              now,
		}},
		[]SessionEvent{
			{
				UUID:        uuid.NewV4().String(),
				ExternalID:  staleMessageID,
				EventType:   "agent.message",
				Payload:     json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"stale"}]}`),
				CreatedAt:   now,
				ProcessedAt: now,
			},
			{
				UUID:        uuid.NewV4().String(),
				ExternalID:  staleIdleID,
				EventType:   "session.status_idle",
				Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
				CreatedAt:   now,
				ProcessedAt: now,
			},
		},
	)
	if !errors.Is(staleErr, ErrWorkerEpochMismatch) {
		t.Fatalf("stale epoch append error = %v, want ErrWorkerEpochMismatch", staleErr)
	}
	if _, err := store.GetSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, orphanChildID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale epoch committed orphan child thread: %v", err)
	}
	if _, err := store.GetSessionEvent(t.Context(), session.WorkspaceUUID, session.ExternalID, staleMessageID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale epoch persisted message event: %v", err)
	}
	reloaded, found, err := store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloaded.Status != "running" {
		t.Fatalf("session status = %q (found=%t err=%v), want running", reloaded.Status, found, err)
	}

	freshID := "sevt_fresh_idle_" + uuid.NewV4().String()
	changes, err := store.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		session.WorkspaceUUID,
		session.ExternalID,
		SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 2},
		nil,
		[]SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  freshID,
			EventType:   "session.status_idle",
			Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
			CreatedAt:   now,
			ProcessedAt: now,
		}},
	)
	if err != nil || len(changes.Events) == 0 {
		t.Fatalf("fresh epoch 2 append failed: changes=%+v err=%v", changes, err)
	}
	reloaded, found, err = store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloaded.Status != "idle" {
		t.Fatalf("session status after epoch 2 idle = %q (found=%t err=%v), want idle", reloaded.Status, found, err)
	}
}

func TestExplicitParentTerminationWithTerminatedPrimaryPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, primary := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
	_, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, "sbx_closed_primary")

	now := time.Now().UTC().Truncate(time.Microsecond)
	child, err := store.CreateSessionThreadIfAbsent(t.Context(), SessionThread{
		UUID:                   uuid.NewV4().String(),
		ExternalID:             "sthr_child_" + uuid.NewV4().String(),
		OrganizationUUID:       session.OrganizationUUID,
		WorkspaceUUID:          session.WorkspaceUUID,
		SessionUUID:            session.UUID,
		SessionExternalID:      session.ExternalID,
		ParentThreadUUID:       &primary.UUID,
		ParentThreadExternalID: &primary.ExternalID,
		AgentSnapshot:          json.RawMessage(`{"name":"helper"}`),
		Status:                 "idle",
		Usage:                  json.RawMessage(`{}`),
		Stats:                  json.RawMessage(`{}`),
		CreatedAt:              now,
		UpdatedAt:              now,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, removal, changed, err := store.ArchiveSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
	if err != nil || !changed {
		t.Fatalf("ArchiveSessionThread(primary) = (changed=%t err=%v)", changed, err)
	}
	if len(removal.CodeSessionIDs) != 0 {
		t.Fatalf("primary archive with live child retired worker prematurely: %v", removal.CodeSessionIDs)
	}
	reloaded, found, err := store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloaded.Status != "idle" {
		t.Fatalf("parent status after primary archive with live child = %q (found=%t err=%v), want idle", reloaded.Status, found, err)
	}

	var primaryTermCountBefore int
	if err := database.QueryRowContext(
		t.Context(),
		`SELECT count(*) FROM session_events WHERE workspace_uuid = $1 AND session_uuid = $2 AND event_type = 'session.thread_status_terminated'`,
		session.WorkspaceUUID, session.UUID,
	).Scan(&primaryTermCountBefore); err != nil {
		t.Fatal(err)
	}

	changes, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
		UUID:        uuid.NewV4().String(),
		ExternalID:  "sevt_explicit_term_" + uuid.NewV4().String(),
		EventType:   "session.status_terminated",
		Payload:     json.RawMessage(`{"type":"session.status_terminated"}`),
		CreatedAt:   now.Add(time.Second),
		ProcessedAt: now.Add(time.Second),
	}})
	if err != nil || !changes.SessionTerminated || len(changes.RetiredCodeSessionIDs) != 1 {
		t.Fatalf("explicit session.status_terminated = (%+v, %v)", changes, err)
	}
	var primaryTermCountAfter int
	if err := database.QueryRowContext(
		t.Context(),
		`SELECT count(*) FROM session_events WHERE workspace_uuid = $1 AND session_uuid = $2 AND event_type = 'session.thread_status_terminated'`,
		session.WorkspaceUUID, session.UUID,
	).Scan(&primaryTermCountAfter); err != nil {
		t.Fatal(err)
	}
	if primaryTermCountAfter != primaryTermCountBefore {
		t.Fatalf("explicit parent termination rewrote terminated primary thread: before=%d after=%d", primaryTermCountBefore, primaryTermCountAfter)
	}

	reloaded, found, err = store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloaded.Status != "terminated" {
		t.Fatalf("parent status after explicit termination = %q, want terminated", reloaded.Status)
	}
	var sandboxState, stopReason string
	if err := database.QueryRowContext(t.Context(), `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&sandboxState, &stopReason); err != nil {
		t.Fatal(err)
	}
	if sandboxState != "stopping" || stopReason != "session_terminated" {
		t.Fatalf("sandbox state=%q stop_reason=%q, want stopping/session_terminated", sandboxState, stopReason)
	}

	archived, archivedChanged, err := store.ArchiveSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !archivedChanged || archived.Session.ArchivedAt == nil || archived.Session.Status != "terminated" {
		t.Fatalf("ArchiveSession after explicit termination = (status=%q archived=%v changed=%t err=%v)", archived.Session.Status, archived.Session.ArchivedAt, archivedChanged, err)
	}
	_ = child
}

func TestTerminatedSessionModelRequestEndSettlementPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, primary := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)

	now := time.Now().UTC().Truncate(time.Microsecond)
	startID := "sevt_model_start_" + uuid.NewV4().String()
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
		UUID:        uuid.NewV4().String(),
		ExternalID:  startID,
		EventType:   "span.model_request_start",
		Payload:     json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"span.model_request_start","model":"claude-sonnet-4-6"}`, startID)),
		CreatedAt:   now,
		ProcessedAt: now,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SetSessionStatus(t.Context(), session.WorkspaceUUID, session.ExternalID, "terminated"); err != nil {
		t.Fatal(err)
	}

	lateMsgID := "sevt_late_msg_" + uuid.NewV4().String()
	lateToolID := "sevt_late_tool_" + uuid.NewV4().String()
	endID := startID + "_end"
	pricedEndPayload := fmt.Sprintf(
		`{"id":%q,"type":"span.model_request_end","model_request_start_id":%q,"is_error":false,"model_usage":{"input_tokens":120,"output_tokens":45},"billing":{"list_cost":"25","currency":"USD"}}`,
		endID, startID,
	)
	changes, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{
		{
			UUID:             uuid.NewV4().String(),
			ExternalID:       lateMsgID,
			ThreadExternalID: &primary.ExternalID,
			EventType:        "agent.message",
			Payload:          json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"late"}]}`),
			CreatedAt:        now.Add(time.Second),
			ProcessedAt:      now.Add(time.Second),
		},
		{
			UUID:             uuid.NewV4().String(),
			ExternalID:       lateToolID,
			ThreadExternalID: &primary.ExternalID,
			EventType:        "agent.tool_use",
			Payload:          json.RawMessage(`{"type":"agent.tool_use","name":"bash"}`),
			CreatedAt:        now.Add(time.Second),
			ProcessedAt:      now.Add(time.Second),
		},
		{
			UUID:             uuid.NewV4().String(),
			ExternalID:       endID,
			ThreadExternalID: &primary.ExternalID,
			EventType:        "span.model_request_end",
			Payload:          json.RawMessage(pricedEndPayload),
			CreatedAt:        now.Add(time.Second),
			ProcessedAt:      now.Add(time.Second),
		},
	})
	if err != nil {
		t.Fatalf("post-termination model request settlement failed: %v", err)
	}
	if len(changes.Events) != 1 || changes.Events[0].EventType != "span.model_request_end" {
		t.Fatalf("settled events = %+v, want only span.model_request_end", changes.Events)
	}
	for _, suppressedID := range []string{lateMsgID, lateToolID} {
		if _, err := store.GetSessionEvent(t.Context(), session.WorkspaceUUID, session.ExternalID, suppressedID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("late output %s was not suppressed: %v", suppressedID, err)
		}
	}

	repeatEndID := startID + "_end_retry"
	repeatPayload := fmt.Sprintf(
		`{"id":%q,"type":"span.model_request_end","model_request_start_id":%q,"is_error":false,"model_usage":{"input_tokens":120,"output_tokens":45},"billing":{"list_cost":"25","currency":"USD"}}`,
		repeatEndID, startID,
	)
	repeatChanges, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
		UUID:        uuid.NewV4().String(),
		ExternalID:  repeatEndID,
		EventType:   "span.model_request_end",
		Payload:     json.RawMessage(repeatPayload),
		CreatedAt:   now.Add(2 * time.Second),
		ProcessedAt: now.Add(2 * time.Second),
	}})
	if err != nil || len(repeatChanges.Events) != 0 {
		t.Fatalf("repeated model request end = (%+v, %v), want empty/nil", repeatChanges, err)
	}

	var usageRecordCount int
	if err := database.QueryRowContext(
		t.Context(),
		`SELECT count(*) FROM usage_records WHERE workspace_uuid = $1 AND session_uuid = $2`,
		session.WorkspaceUUID, session.UUID,
	).Scan(&usageRecordCount); err != nil {
		t.Fatal(err)
	}
	if usageRecordCount != 1 {
		t.Fatalf("usage_records count = %d, want 1", usageRecordCount)
	}

	unknownEnd := fmt.Sprintf(`{"id":"sevt_unknown_end","type":"span.model_request_end","model_request_start_id":"sevt_missing_start"}`)
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
		UUID:        uuid.NewV4().String(),
		ExternalID:  "sevt_unknown_end",
		EventType:   "span.model_request_end",
		Payload:     json.RawMessage(unknownEnd),
		CreatedAt:   now.Add(3 * time.Second),
		ProcessedAt: now.Add(3 * time.Second),
	}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("unmatched model request end error = %v, want ErrInvalidState", err)
	}

	updatedSession, totals, found, err := store.SyncSessionUsage(t.Context(), session.WorkspaceUUID, session.ExternalID, buildTestUsageJSON)
	if err != nil || !found {
		t.Fatalf("SyncSessionUsage after settlement = (found=%t err=%v)", found, err)
	}
	if totals.InputTokens != 120 || totals.OutputTokens != 45 || len(updatedSession.Usage) == 0 {
		t.Fatalf("settled totals = %+v usage=%s", totals, string(updatedSession.Usage))
	}
}

func buildTestUsageJSON(totals SessionUsageTotals, _ json.RawMessage) json.RawMessage {
	payload := map[string]any{
		"input_tokens":               totals.InputTokens,
		"output_tokens":              totals.OutputTokens,
		"cache_read_input_tokens":    totals.CacheReadInputTokens,
		"list_cost":                  map[string]string{"amount": totals.ListCostUSD, "currency": billing.CurrencyUSD},
		"model_cost_usd":             totals.ModelCostUSD,
		"tool_cost_usd":              totals.ToolCostUSD,
		"model_request_milliseconds": totals.ModelRequestMilliseconds,
	}
	if totals.SessionActiveMilliseconds > 0 {
		payload["session_active_milliseconds"] = totals.SessionActiveMilliseconds
	}
	if totals.RuntimeCostUSD != "" {
		payload["runtime_cost_usd"] = totals.RuntimeCostUSD
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func TestAtomicSessionUsageAccountingZeroLostUpdatesPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	store.runtimeUSDPerHour = big.NewRat(36, 10)
	scope := transcriptTestScope()
	session, _ := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)

	if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET usage = '{"session_active_milliseconds":10000,"runtime_cost_usd":"0.01"}'::jsonb WHERE uuid = $1`, session.UUID); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	if _, err := NewSessionEventMapper(store.mapperDB).Insert(t.Context(), sessionEventWriteParameters(SessionEvent{
		UUID:              uuid.NewV4().String(),
		ExternalID:        "sevt_start_run_" + uuid.NewV4().String(),
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "session.status_running",
		Payload:           json.RawMessage(`{"type":"session.status_running"}`),
		CreatedAt:         baseTime,
		ProcessedAt:       baseTime,
	})); err != nil {
		t.Fatal(err)
	}

	holderConn, err := database.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer holderConn.Close()
	tx, err := holderConn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var lockedUUID string
	if err := tx.QueryRowContext(t.Context(), `SELECT uuid FROM sessions WHERE uuid = $1 FOR UPDATE`, session.UUID).Scan(&lockedUUID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}

	const syncWorkers = 4
	var wg sync.WaitGroup
	errs := make(chan error, syncWorkers+1)
	for range syncWorkers {
		wg.Go(func() {
			if _, _, _, err := store.SyncSessionUsage(t.Context(), session.WorkspaceUUID, session.ExternalID, buildTestUsageJSON); err != nil {
				errs <- err
			}
		})
	}
	wg.Go(func() {
		idleAt := baseTime.Add(60 * time.Second)
		if _, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_close_interval_" + uuid.NewV4().String(),
			EventType:   "session.status_idle",
			Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
			CreatedAt:   idleAt,
			ProcessedAt: idleAt,
		}}); err != nil {
			errs <- err
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiters int
		if err := database.QueryRowContext(
			t.Context(),
			`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND state = 'active'`,
		).Scan(&waiters); err == nil && waiters >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent usage accounting failed: %v", err)
	}

	if err := store.SetSessionUsage(t.Context(), session.WorkspaceUUID, session.ExternalID, json.RawMessage(`{"input_tokens":50,"session_active_milliseconds":10000,"runtime_cost_usd":"0.01"}`)); err != nil {
		t.Fatalf("stale SetSessionUsage failed: %v", err)
	}

	reloaded, found, err := store.GetSessionCore(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found {
		t.Fatalf("reload session: found=%t err=%v", found, err)
	}
	activeMS, runtimeCost := usageDurations(reloaded.Usage)
	if activeMS != 70000 {
		t.Fatalf("session_active_milliseconds = %d, want 70000 (usage=%s)", activeMS, string(reloaded.Usage))
	}
	gotCost, ok := new(big.Rat).SetString(runtimeCost)
	wantCost, _ := new(big.Rat).SetString("0.07")
	if !ok || gotCost.Cmp(wantCost) != 0 {
		t.Fatalf("runtime_cost_usd = %q, want 0.07 (usage=%s)", runtimeCost, string(reloaded.Usage))
	}
}

func TestTerminatedSessionSandboxStopAndReclamationPostgres(t *testing.T) {
	t.Run("primary thread archive stops sandbox and enqueues reclamation", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, primary := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
		_, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, "sbx_primary_archive")

		_, removal, changed, err := store.ArchiveSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
		if err != nil || !changed || removal.Session.Status != "terminated" {
			t.Fatalf("ArchiveSessionThread = (status=%q changed=%t err=%v)", removal.Session.Status, changed, err)
		}

		var state, stopReason string
		if err := database.QueryRowContext(t.Context(), `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&state, &stopReason); err != nil {
			t.Fatal(err)
		}
		if state != "stopping" || stopReason != "session_terminated" {
			t.Fatalf("sandbox state=%q stop_reason=%q, want stopping/session_terminated", state, stopReason)
		}

		removedTargets, err := store.ListRemovedSessionSandboxes(t.Context(), session.OrganizationUUID, session.WorkspaceUUID, session.UUID)
		if err != nil || len(removedTargets) != 1 || removedTargets[0].ProviderSandboxID != "sbx_primary_archive" || !removedTargets[0].Reclaiming {
			t.Fatalf("ListRemovedSessionSandboxes = (%+v, %v)", removedTargets, err)
		}

		candidates, err := store.ListSandboxReclaimCandidates(t.Context(), time.Now().UTC(), "", 10, false)
		if err != nil || len(candidates) != 1 || candidates[0].SandboxUUID != sandboxUUID {
			t.Fatalf("ListSandboxReclaimCandidates = (%+v, %v)", candidates, err)
		}

		claimed, ok, err := store.BeginSandboxReclamation(t.Context(), candidates[0], time.Now().UTC(), false)
		if err != nil || !ok || claimed.ProviderSandboxID != "sbx_primary_archive" {
			t.Fatalf("BeginSandboxReclamation = (%+v, %t, %v)", claimed, ok, err)
		}
		completed, err := store.CompleteSandboxReclamation(t.Context(), claimed)
		if err != nil || !completed {
			t.Fatalf("CompleteSandboxReclamation = (%t, %v)", completed, err)
		}
		if err := database.QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "stopped" {
			t.Fatalf("sandbox state after completion = %q, want stopped", state)
		}
	})

	t.Run("session.status_terminated event stops sandbox", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, _ := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)
		_, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, "sbx_status_terminated")

		now := time.Now().UTC().Truncate(time.Microsecond)
		changes, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_term_" + uuid.NewV4().String(),
			EventType:   "session.status_terminated",
			Payload:     json.RawMessage(`{"type":"session.status_terminated"}`),
			CreatedAt:   now,
			ProcessedAt: now,
		}})
		if err != nil || !changes.SessionTerminated || len(changes.RetiredCodeSessionIDs) != 1 {
			t.Fatalf("AppendSessionEventsIfAbsent(terminated) = (%+v, %v)", changes, err)
		}
		var state, stopReason string
		if err := database.QueryRowContext(t.Context(), `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&state, &stopReason); err != nil {
			t.Fatal(err)
		}
		if state != "stopping" || stopReason != "session_terminated" {
			t.Fatalf("sandbox state=%q stop_reason=%q, want stopping/session_terminated", state, stopReason)
		}
	})

	t.Run("reclamation picks up lingering running sandbox when only code session is terminated", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, _ := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
		_, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, "sbx_orphan_worker")
		if _, err := database.ExecContext(t.Context(), `UPDATE code_sessions SET status = 'terminated' WHERE uuid = $1`, scope.CodeSessionUUID); err != nil {
			t.Fatal(err)
		}

		candidates, err := store.ListSandboxReclaimCandidates(t.Context(), time.Now().UTC(), "", 10, false)
		if err != nil || len(candidates) != 1 || candidates[0].SandboxUUID != sandboxUUID || !candidates[0].Reclaiming {
			t.Fatalf("lingering running sandbox not discovered: (%+v, %v)", candidates, err)
		}

		claimed, ok, err := store.BeginSandboxReclamation(t.Context(), candidates[0], time.Now().UTC(), false)
		if err != nil || !ok || claimed.ProviderSandboxID != "sbx_orphan_worker" {
			t.Fatalf("BeginSandboxReclamation on lingering orphan = (%+v, %t, %v)", claimed, ok, err)
		}
		completed, err := store.CompleteSandboxReclamation(t.Context(), claimed)
		if err != nil || !completed {
			t.Fatalf("CompleteSandboxReclamation on lingering orphan = (%t, %v)", completed, err)
		}
		candidates, err = store.ListSandboxReclaimCandidates(t.Context(), time.Now().UTC(), "", 10, false)
		if err != nil || len(candidates) != 0 {
			t.Fatalf("completed orphan still returned as candidate: (%+v, %v)", candidates, err)
		}
	})

	t.Run("active replacement code session between list and claim keeps work untouched", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, _ := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
		workUUID, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, "sbx_replaced_worker")
		if _, err := database.ExecContext(t.Context(), `UPDATE code_sessions SET status = 'terminated', created_at = NOW() - INTERVAL '1 minute' WHERE uuid = $1`, scope.CodeSessionUUID); err != nil {
			t.Fatal(err)
		}

		candidates, err := store.ListSandboxReclaimCandidates(t.Context(), time.Now().UTC(), "", 10, false)
		if err != nil || len(candidates) != 1 || candidates[0].SandboxUUID != sandboxUUID {
			t.Fatalf("initial candidates = (%+v, %v)", candidates, err)
		}

		replacementUUID := uuid.NewV4().String()
		if _, err := database.ExecContext(
			t.Context(),
			`INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, session_external_id, status, worker_status, current_worker_epoch, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', 'running', 1, NOW(), NOW())`,
			replacementUUID, "cse_"+replacementUUID, session.OrganizationUUID, session.WorkspaceUUID, session.EnvironmentUUID, session.EnvironmentExternalID, session.UUID, session.ExternalID,
		); err != nil {
			t.Fatal(err)
		}

		_, ok, err := store.BeginSandboxReclamation(t.Context(), candidates[0], time.Now().UTC(), false)
		if err != nil || ok {
			t.Fatalf("BeginSandboxReclamation with active replacement = (ok=%t err=%v), want (false, nil)", ok, err)
		}
		var workState, sandboxState string
		if err := database.QueryRowContext(t.Context(), `SELECT state FROM environment_work WHERE uuid = $1`, workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&sandboxState); err != nil {
			t.Fatal(err)
		}
		if workState != "active" || sandboxState != "running" {
			t.Fatalf("active replacement work/sandbox mutated: work=%q sandbox=%q", workState, sandboxState)
		}
	})

	t.Run("termination and sandbox recovery serialize without deadlock", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		for round := range 8 {
			scope := transcriptTestScope()
			session, _ := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
			providerID := fmt.Sprintf("sbx_race_%d", round)
			_, sandboxUUID := seedCloudEnvironmentAndRunningSandbox(t, database, session, scope.CodeSessionExternalID, providerID)
			if _, err := database.ExecContext(t.Context(), `UPDATE code_sessions SET idle_since = NULL WHERE uuid = $1`, scope.CodeSessionUUID); err != nil {
				t.Fatal(err)
			}

			barrier := make(chan struct{})
			errs := make(chan error, 2)
			var wg sync.WaitGroup
			wg.Go(func() {
				<-barrier
				_, err := store.ScheduleEnvironmentSandboxRecoveryForCodeSession(t.Context(), scope.CodeSessionExternalID, providerID, errors.New("sandbox gone"), "")
				if err != nil {
					errs <- fmt.Errorf("recovery: %w", err)
				}
			})
			wg.Go(func() {
				<-barrier
				if round%2 == 0 {
					if _, err := store.SetSessionStatus(t.Context(), session.WorkspaceUUID, session.ExternalID, "terminated"); err != nil {
						errs <- fmt.Errorf("set status terminated: %w", err)
					}
				} else {
					if _, err := store.DeleteSession(t.Context(), session.WorkspaceUUID, session.ExternalID); err != nil {
						errs <- fmt.Errorf("delete session: %w", err)
					}
				}
			})
			close(barrier)
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("round %d lock race error: %v", round, err)
			}
			var finalSandboxState string
			if err := database.QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&finalSandboxState); err != nil {
				t.Fatal(err)
			}
			if finalSandboxState != "stopping" && finalSandboxState != "failed" {
				t.Fatalf("round %d unexpected sandbox state = %q", round, finalSandboxState)
			}
		}
	})
}

func TestSessionInputOutboxPartialIndexAndExclusiveClaimPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)

	for _, indexName := range []string{"session_input_requests_pending_outbox_idx", "session_input_requests_session_pending_idx"} {
		var valid bool
		if err := database.QueryRowContext(
			t.Context(),
			`SELECT i.indisvalid
			 FROM pg_index i
			 JOIN pg_class c ON c.oid = i.indexrelid
			 WHERE c.relname = $1`,
			indexName,
		).Scan(&valid); err != nil || !valid {
			t.Fatalf("partial index %s indisvalid=%t err=%v", indexName, valid, err)
		}
	}

	scope := transcriptTestScope()
	session, _ := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)

	for i := range 500 {
		if _, err := database.ExecContext(
			t.Context(),
			`INSERT INTO session_input_requests (organization_uuid, workspace_uuid, session_uuid, request_key, fingerprint, event_ids, settled_input_event_ids, handoff_completed, created_at, next_attempt_at)
			 VALUES ($1, $2, $3, $4, 'fp', '[]'::jsonb, '[]'::jsonb, true, NOW() - INTERVAL '1 hour', NOW() - INTERVAL '1 hour')`,
			session.OrganizationUUID, session.WorkspaceUUID, session.UUID, fmt.Sprintf("done-%d", i),
		); err != nil {
			t.Fatal(err)
		}
	}
	pendingEventID := "sevt_idx_pending_" + uuid.NewV4().String()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := NewSessionEventMapper(store.mapperDB).Insert(t.Context(), sessionEventWriteParameters(SessionEvent{
		UUID:              uuid.NewV4().String(),
		ExternalID:        pendingEventID,
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "user.message",
		Payload:           json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"user.message","content":[{"type":"text","text":"indexed"}]}`, pendingEventID)),
		CreatedAt:         now.Add(-5 * time.Second),
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(
		t.Context(),
		`INSERT INTO session_input_requests (organization_uuid, workspace_uuid, session_uuid, request_key, fingerprint, event_ids, settled_input_event_ids, handoff_completed, created_at, next_attempt_at)
		 VALUES ($1, $2, $3, 'pending-1', 'fp', $4::jsonb, '[]'::jsonb, false, NOW() - INTERVAL '5 seconds', NOW() - INTERVAL '5 seconds')`,
		session.OrganizationUUID, session.WorkspaceUUID, session.UUID, fmt.Sprintf(`[%q]`, pendingEventID),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `ANALYZE session_input_requests`); err != nil {
		t.Fatal(err)
	}

	var plan string
	if err := database.QueryRowContext(
		t.Context(),
		`EXPLAIN (FORMAT JSON)
		 SELECT r.id
		 FROM session_input_requests r
		 WHERE NOT r.handoff_completed
		   AND r.next_attempt_at <= NOW()
		   AND r.created_at <= NOW() - INTERVAL '1 second'
		   AND (r.claimed_until IS NULL OR r.claimed_until <= NOW())
		 ORDER BY r.next_attempt_at ASC, r.id ASC
		 LIMIT 64`,
	).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "session_input_requests_pending_outbox_idx") {
		t.Fatalf("expected partial index scan in query plan, got: %s", plan)
	}

	barrier := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	claimedTotal := 0
	for range 2 {
		wg.Go(func() {
			<-barrier
			items, err := store.ClaimPendingSessionInputRequests(context.Background(), time.Now().UTC(), time.Now().UTC().Add(-time.Second), time.Now().UTC().Add(15*time.Second), 64)
			if err != nil {
				t.Errorf("ClaimPendingSessionInputRequests: %v", err)
				return
			}
			mu.Lock()
			claimedTotal += len(items)
			mu.Unlock()
		})
	}
	close(barrier)
	wg.Wait()
	if claimedTotal != 1 {
		t.Fatalf("concurrent replica claim count = %d, want 1", claimedTotal)
	}
}
