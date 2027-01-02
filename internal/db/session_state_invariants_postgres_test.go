//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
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
	if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET status = $1 WHERE uuid = $2`, sessionStatus, sessionUUID); err != nil {
		t.Fatal(err)
	}
	workerStatus := sessionStatus
	if workerStatus != "running" && workerStatus != "idle" && workerStatus != "requires_action" {
		workerStatus = "idle"
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE code_sessions SET status = 'active', current_worker_epoch = $1, worker_status = $2 WHERE uuid = $3`, epoch, workerStatus, scope.CodeSessionUUID); err != nil {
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

func TestTerminatedSessionMonotonicGuardPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, primary := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)

	if err := store.TouchCodeSessionWorkerActivityForEpoch(t.Context(), scope.CodeSessionExternalID, 1); err != nil {
		t.Fatalf("tx1 epoch activity check failed: %v", err)
	}

	tx1Committed := make(chan struct{})
	archivedCommitted := make(chan struct{})
	var workerErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		close(tx1Committed)
		<-archivedCommitted
		now := time.Now().UTC().Truncate(time.Microsecond)
		_, workerErr = store.AppendSessionEventsIfAbsentForEpoch(
			t.Context(),
			session.WorkspaceUUID,
			session.ExternalID,
			SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 1},
			[]SessionEvent{{
				UUID:        uuid.NewV4().String(),
				ExternalID:  "sevt_late_running_" + uuid.NewV4().String(),
				EventType:   "session.status_running",
				Payload:     json.RawMessage(`{"type":"session.status_running"}`),
				CreatedAt:   now,
				ProcessedAt: now,
			}},
		)
	})
	<-tx1Committed
	_, removal, changed, err := store.ArchiveSessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID, primary.ExternalID)
	if err != nil || !changed || len(removal.CodeSessionIDs) != 1 {
		t.Fatalf("ArchiveSessionThread = (changed=%t, retired=%v, err=%v)", changed, removal.CodeSessionIDs, err)
	}
	close(archivedCommitted)
	wg.Wait()

	if !errors.Is(workerErr, ErrWorkerEpochMismatch) {
		t.Fatalf("stale worker after primary thread archive error = %v, want ErrWorkerEpochMismatch", workerErr)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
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

func TestStaleWorkerEpochFencePreventsNewTurnMutationPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	session, _ := seedStateInvariantSession(t, store, database, scope, "running", "running", 1)

	if err := store.TouchCodeSessionWorkerActivityForEpoch(t.Context(), scope.CodeSessionExternalID, 1); err != nil {
		t.Fatalf("worker 1 tx1 failed: %v", err)
	}

	tx1Done := make(chan struct{})
	epochRotated := make(chan struct{})
	staleMessageID := "sevt_stale_msg_" + uuid.NewV4().String()
	staleIdleID := "sevt_stale_idle_" + uuid.NewV4().String()
	var staleErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		close(tx1Done)
		<-epochRotated
		now := time.Now().UTC().Truncate(time.Microsecond)
		_, staleErr = store.AppendSessionEventsIfAbsentForEpoch(
			t.Context(),
			session.WorkspaceUUID,
			session.ExternalID,
			SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 1},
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
	})
	<-tx1Done
	newEpoch, err := store.RotateManagedAgentCodeSessionCredentials(t.Context(), session, scope.CodeSessionExternalID, "hash_epoch_2")
	if err != nil || newEpoch != 2 {
		t.Fatalf("RotateManagedAgentCodeSessionCredentials = (%d, %v), want (2, nil)", newEpoch, err)
	}
	close(epochRotated)
	wg.Wait()

	if !errors.Is(staleErr, ErrWorkerEpochMismatch) {
		t.Fatalf("stale epoch append error = %v, want ErrWorkerEpochMismatch", staleErr)
	}
	if _, err := store.GetSessionEvent(t.Context(), session.WorkspaceUUID, session.ExternalID, staleMessageID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale epoch persisted message event: %v", err)
	}
	reloaded, found, err := store.GetSession(t.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil || !found || reloaded.Status != "running" {
		t.Fatalf("session status = %q (found=%t err=%v), want running", reloaded.Status, found, err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	freshID := "sevt_fresh_idle_" + uuid.NewV4().String()
	changes, err := store.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		session.WorkspaceUUID,
		session.ExternalID,
		SessionWorkerEpochFence{CodeSessionExternalID: scope.CodeSessionExternalID, WorkerEpoch: 2},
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

	startBarrier := make(chan struct{})
	const syncWorkers = 6
	var wg sync.WaitGroup
	errs := make(chan error, syncWorkers+1)

	for range syncWorkers {
		wg.Go(func() {
			<-startBarrier
			for range 5 {
				if _, _, _, _, err := store.SyncSessionUsage(t.Context(), session.WorkspaceUUID, session.ExternalID, buildTestUsageJSON); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-startBarrier
		idleAt := baseTime.Add(60 * time.Second)
		_, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_close_interval_" + uuid.NewV4().String(),
			EventType:   "session.status_idle",
			Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
			CreatedAt:   idleAt,
			ProcessedAt: idleAt,
		}})
		if err != nil {
			errs <- err
		}
	})

	close(startBarrier)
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

	prevMS := activeMS
	prevCost := gotCost
	for round := range 4 {
		runAt := baseTime.Add(time.Duration(120+round*20) * time.Second)
		idleAt := runAt.Add(10 * time.Second)
		if _, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  fmt.Sprintf("sevt_round_run_%d_%s", round, uuid.NewV4().String()),
			EventType:   "session.status_running",
			Payload:     json.RawMessage(`{"type":"session.status_running"}`),
			CreatedAt:   runAt,
			ProcessedAt: runAt,
		}}); err != nil {
			t.Fatal(err)
		}
		var roundWG sync.WaitGroup
		roundBarrier := make(chan struct{})
		roundErrs := make(chan error, 5)
		for range 4 {
			roundWG.Go(func() {
				<-roundBarrier
				if _, _, _, _, err := store.SyncSessionUsage(t.Context(), session.WorkspaceUUID, session.ExternalID, buildTestUsageJSON); err != nil {
					roundErrs <- err
				}
			})
		}
		roundWG.Go(func() {
			<-roundBarrier
			if _, err := store.AppendSessionEventsIfAbsent(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{{
				UUID:        uuid.NewV4().String(),
				ExternalID:  fmt.Sprintf("sevt_round_idle_%d_%s", round, uuid.NewV4().String()),
				EventType:   "session.status_idle",
				Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
				CreatedAt:   idleAt,
				ProcessedAt: idleAt,
			}}); err != nil {
				roundErrs <- err
			}
		})
		close(roundBarrier)
		roundWG.Wait()
		close(roundErrs)
		for err := range roundErrs {
			t.Fatalf("round %d concurrent update error: %v", round, err)
		}
		current, found, err := store.GetSessionCore(t.Context(), session.WorkspaceUUID, session.ExternalID)
		if err != nil || !found {
			t.Fatalf("round %d reload: found=%t err=%v", round, found, err)
		}
		curMS, curCostStr := usageDurations(current.Usage)
		curCost, ok := new(big.Rat).SetString(curCostStr)
		if curMS != prevMS+10000 || !ok || curCost.Cmp(prevCost) <= 0 {
			t.Fatalf("round %d lost update: ms=%d (prev=%d) cost=%s (prev=%s)", round, curMS, prevMS, curCostStr, prevCost.FloatString(6))
		}
		prevMS = curMS
		prevCost = curCost
	}
}

func seedCloudSandboxForSession(t *testing.T, database *sql.DB, session Session, providerSandboxID string) (string, string) {
	t.Helper()
	if _, err := database.ExecContext(
		t.Context(),
		`INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, 'cloud-env', '{"type":"cloud"}'::jsonb, NOW(), NOW())`,
		session.EnvironmentUUID, session.EnvironmentExternalID, session.OrganizationUUID, session.WorkspaceUUID,
	); err != nil {
		t.Fatal(err)
	}
	workUUID := uuid.NewV4().String()
	sandboxUUID := uuid.NewV4().String()
	if _, err := database.ExecContext(
		t.Context(),
		`INSERT INTO environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', NOW(), NOW())`,
		workUUID, "ewrk_"+workUUID, session.OrganizationUUID, session.WorkspaceUUID, session.EnvironmentUUID, session.EnvironmentExternalID, session.UUID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(
		t.Context(),
		`INSERT INTO environment_sandboxes (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, work_external_id, provider, template, provider_sandbox_id, state, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'e2b', 'base', $9, 'running', NOW(), NOW())`,
		sandboxUUID, "esbx_"+sandboxUUID, session.OrganizationUUID, session.WorkspaceUUID, session.EnvironmentUUID, session.EnvironmentExternalID, workUUID, "ewrk_"+workUUID, providerSandboxID,
	); err != nil {
		t.Fatal(err)
	}
	return workUUID, sandboxUUID
}

func TestTerminatedSessionSandboxStopAndReclamationPostgres(t *testing.T) {
	t.Run("primary thread archive stops sandbox and enqueues reclamation", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, primary := seedStateInvariantSession(t, store, database, scope, "idle", "idle", 1)
		_, sandboxUUID := seedCloudSandboxForSession(t, database, session, "sbx_primary_archive")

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
		_, sandboxUUID := seedCloudSandboxForSession(t, database, session, "sbx_status_terminated")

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

	t.Run("reclamation picks up lingering running sandbox on terminated code session", func(t *testing.T) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		session, _ := seedStateInvariantSession(t, store, database, scope, "terminated", "terminated", 1)
		_, sandboxUUID := seedCloudSandboxForSession(t, database, session, "sbx_orphan_terminated")
		if _, err := database.ExecContext(t.Context(), `UPDATE code_sessions SET status = 'terminated' WHERE uuid = $1`, scope.CodeSessionUUID); err != nil {
			t.Fatal(err)
		}

		candidates, err := store.ListSandboxReclaimCandidates(t.Context(), time.Now().UTC(), "", 10, false)
		if err != nil || len(candidates) != 1 || candidates[0].SandboxUUID != sandboxUUID || !candidates[0].Reclaiming {
			t.Fatalf("lingering running sandbox not discovered: (%+v, %v)", candidates, err)
		}

		claimed, ok, err := store.BeginSandboxReclamation(t.Context(), candidates[0], time.Now().UTC(), false)
		if err != nil || !ok || claimed.ProviderSandboxID != "sbx_orphan_terminated" {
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
}
