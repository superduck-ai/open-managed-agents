//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func seedDeadlockScenario(t *testing.T, ctx context.Context, database *sql.DB, envUUID, suffix string, codeSessions []struct {
	uuid      string
	extID     string
	createdAt time.Time
}) (sessionUUID, sessionExtID, providerSandboxID string) {
	t.Helper()
	sessionUUID = fmt.Sprintf("53000000-0000-0000-0010-%012s", suffix)
	sessionExtID = "sesn_deadlock_" + suffix
	workUUID := fmt.Sprintf("53000000-0000-0000-0011-%012s", suffix)
	sandboxUUID := fmt.Sprintf("53000000-0000-0000-0012-%012s", suffix)
	providerSandboxID = "sbx_deadlock_" + suffix

	execClaimTest(t, ctx, database, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, '53000000-0000-0000-0000-000000000004',
			$5, 'env_claim', '53000000-0000-0000-0000-000000000005', 'agent_claim', 1, '{}', 'idle')`,
		sessionUUID, sessionExtID, claimTestOrganization, claimTestWorkspace, envUUID,
	)
	execClaimTest(t, ctx, database, `
		INSERT INTO session_threads (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, $6, '{}', 'idle')`,
		fmt.Sprintf("53000000-0000-0000-0013-%012s", suffix), "sthr_deadlock_"+suffix,
		claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExtID,
	)
	for _, cs := range codeSessions {
		execClaimTest(t, ctx, database, `
			INSERT INTO code_sessions (
				uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
				environment_uuid, environment_external_id, status, worker_status, idle_since, metadata, current_worker_epoch, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'env_claim', 'active', 'idle', NULL, '{}', 1, $8)`,
			cs.uuid, cs.extID, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExtID, envUUID, cs.createdAt,
		)
	}
	execClaimTest(t, ctx, database, `
		INSERT INTO environment_work (
			uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
			session_uuid, state
		) VALUES ($1, $2, $3, $4, $5, 'env_claim', $6, 'active')`,
		workUUID, "ewrk_deadlock_"+suffix, claimTestOrganization, claimTestWorkspace, envUUID, sessionUUID,
	)
	execClaimTest(t, ctx, database, `
		INSERT INTO environment_sandboxes (
			uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid,
			template, provider_sandbox_id, state
		) VALUES ($1, $2, $3, $4, $5, 'env_claim', $6, 'managed-agent-sandbox', $7, 'running')`,
		sandboxUUID, "esbx_deadlock_"+suffix, claimTestOrganization, claimTestWorkspace, envUUID, workUUID, providerSandboxID,
	)
	return sessionUUID, sessionExtID, providerSandboxID
}

func TestDeleteSessionIdleAndScheduleRecoveryNoDeadlockPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	execClaimTest(t, ctx, database, `
		INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config)
		VALUES ($1, 'env_claim', $2, $3, 'cloud-env', '{"type":"cloud"}'::jsonb)
		ON CONFLICT DO NOTHING`,
		envUUID, claimTestOrganization, claimTestWorkspace,
	)

	now := time.Now().UTC()
	t.Run("deterministic lock order blocks recovery on sessions before child or work locks", func(t *testing.T) {
		csOlder := "53000000-0000-0000-0020-000000000001"
		csNewer := "53000000-0000-0000-0020-000000000009"
		sessionUUID, _, providerSandboxID := seedDeadlockScenario(t, ctx, database, envUUID, "000000000901", []struct {
			uuid      string
			extID     string
			createdAt time.Time
		}{
			{uuid: csOlder, extID: "cse_det_older", createdAt: now.Add(-time.Minute)},
			{uuid: csNewer, extID: "cse_det_newer", createdAt: now},
		})

		holderTx, err := database.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer holderTx.Rollback()
		var holderPID int
		if err := holderTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		var lockedSession string
		if err := holderTx.QueryRowContext(ctx, `SELECT uuid FROM sessions WHERE uuid = $1 FOR UPDATE`, sessionUUID).Scan(&lockedSession); err != nil {
			t.Fatal(err)
		}

		recCh := make(chan struct {
			scheduled bool
			err       error
		}, 1)
		go func() {
			scheduled, err := store.ScheduleEnvironmentSandboxRecoveryForCodeSession(ctx, "cse_det_newer", providerSandboxID, errors.New("sandbox lost"), "")
			recCh <- struct {
				scheduled bool
				err       error
			}{scheduled: scheduled, err: err}
		}()

		deadline := time.Now().Add(3 * time.Second)
		waiting := false
		for time.Now().Before(deadline) {
			var blockedCount int
			if err := database.QueryRowContext(ctx, `
				SELECT count(*)
				FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid))`, holderPID).Scan(&blockedCount); err == nil && blockedCount > 0 {
				waiting = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !waiting {
			t.Fatal("ScheduleEnvironmentSandboxRecoveryForCodeSession did not block waiting on parent sessions row lock")
		}

		probeTx, err := database.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer probeTx.Rollback()
		var probeID string
		if err := probeTx.QueryRowContext(ctx, `SELECT external_id FROM code_sessions WHERE uuid = $1 FOR UPDATE NOWAIT`, csNewer).Scan(&probeID); err != nil {
			t.Fatalf("recovery locked code_sessions before sessions: %v", err)
		}
		if err := probeTx.QueryRowContext(ctx, `SELECT external_id FROM environment_work WHERE session_uuid = $1 FOR UPDATE NOWAIT`, sessionUUID).Scan(&probeID); err != nil {
			t.Fatalf("recovery locked environment_work before sessions: %v", err)
		}
		if err := probeTx.Rollback(); err != nil {
			t.Fatal(err)
		}

		if err := holderTx.Rollback(); err != nil {
			t.Fatal(err)
		}
		res := <-recCh
		if res.err != nil || !res.scheduled {
			t.Fatalf("seed must actually match and schedule recovery: scheduled=%t err=%v", res.scheduled, res.err)
		}
	})

	t.Run("concurrent idle delete and archive with multiple code_sessions newest UUID last produce zero 40P01", func(t *testing.T) {
		for iter := 1; iter <= 12; iter++ {
			suffix := fmt.Sprintf("%012d", iter)
			csOlderUUID := fmt.Sprintf("53000000-0000-0000-0030-%012d", iter*2-1)
			csNewerUUID := fmt.Sprintf("53000000-0000-0000-0030-%012d", iter*2)
			csNewerExt := fmt.Sprintf("cse_deadlock_new_%d", iter)
			_, sessionExtID, providerSandboxID := seedDeadlockScenario(t, ctx, database, envUUID, suffix, []struct {
				uuid      string
				extID     string
				createdAt time.Time
			}{
				{uuid: csOlderUUID, extID: fmt.Sprintf("cse_deadlock_old_%d", iter), createdAt: now.Add(-time.Minute)},
				{uuid: csNewerUUID, extID: csNewerExt, createdAt: now},
			})

			start := make(chan struct{})
			var wg sync.WaitGroup
			var opErr, recErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if iter%2 == 0 {
					_, _, opErr = store.ArchiveSession(ctx, claimTestWorkspace, sessionExtID)
				} else {
					_, opErr = store.DeleteSession(ctx, claimTestWorkspace, sessionExtID)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				_, recErr = store.ScheduleEnvironmentSandboxRecoveryForCodeSession(ctx, csNewerExt, providerSandboxID, errors.New("sandbox lost"), "")
			}()
			close(start)
			wg.Wait()

			for _, err := range []error{opErr, recErr} {
				if err == nil {
					continue
				}
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
					t.Fatalf("iteration %d hit PostgreSQL 40P01 deadlock: opErr=%v recErr=%v", iter, opErr, recErr)
				}
				t.Fatalf("iteration %d unexpected error: opErr=%v recErr=%v", iter, opErr, recErr)
			}

			var nonTerminated int
			if err := database.QueryRowContext(ctx, `SELECT count(*) FROM code_sessions WHERE session_external_id = $1 AND status <> 'terminated'`, sessionExtID).Scan(&nonTerminated); err != nil || nonTerminated != 0 {
				t.Fatalf("iteration %d non-terminated code_sessions = %d err=%v, want 0", iter, nonTerminated, err)
			}
		}
	})
}

func explainJSONPlan(t *testing.T, ctx context.Context, database *sql.DB, bound yourbatis.BoundSQL) string {
	t.Helper()
	var plan string
	if err := database.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+bound.SQL, bound.Values()...).Scan(&plan); err != nil {
		t.Fatalf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) failed: %v", err)
	}
	return plan
}

func TestCodeSessionClaimsFastPathExplainAnalyzeAndReaperPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	const idleCount = 500
	for i := 1; i <= idleCount; i++ {
		seedClaimCodeSession(t, ctx, database, i, "claim", "idle")
	}
	execClaimTest(t, ctx, database, `
		INSERT INTO session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			event_type, payload
		)
		SELECT gen_random_uuid(), 'sevt_fast_filler_' || g, $1, $2, '53000000-0000-0000-0001-000000000001', 'sesn_claim_1', 'agent.message', '{}'::jsonb
		FROM generate_series(1, 2000) g`,
		claimTestOrganization, claimTestWorkspace,
	)
	execClaimTest(t, ctx, database, `ANALYZE code_sessions`)
	execClaimTest(t, ctx, database, `ANALYZE sessions`)
	execClaimTest(t, ctx, database, `ANALYZE session_events`)

	fastBound := buildCodeSessionClaimMapperLockNextClaimable(yourbatis.DialectPostgres, 10)
	emptyPlan := explainJSONPlan(t, ctx, database, fastBound)
	t.Logf("LockNextClaimable empty-queue EXPLAIN JSON:\n%s", emptyPlan)
	if !strings.Contains(emptyPlan, `"Index Name": "code_sessions_claim_queue_v2_idx"`) {
		t.Fatalf("expected code_sessions_claim_queue_v2_idx in empty-queue EXPLAIN:\n%s", emptyPlan)
	}
	for _, forbidden := range []string{`"Node Type": "Seq Scan"`, "session_events", "jsonb_each", "sha256"} {
		if strings.Contains(emptyPlan, forbidden) {
			t.Fatalf("forbidden %s found in fast-path LockNextClaimable EXPLAIN:\n%s", forbidden, emptyPlan)
		}
	}

	queuedID := "cse_claim_250"
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, queuedID, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	queuedPlan := explainJSONPlan(t, ctx, database, fastBound)
	t.Logf("LockNextClaimable queued EXPLAIN JSON:\n%s", queuedPlan)
	if !strings.Contains(queuedPlan, `"Index Name": "code_sessions_claim_queue_v2_idx"`) {
		t.Fatalf("expected code_sessions_claim_queue_v2_idx in queued EXPLAIN:\n%s", queuedPlan)
	}

	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-fast"))
	if err != nil || !found || claim.CodeSessionExternalID != queuedID {
		t.Fatalf("fast claim = %+v found=%t err=%v", claim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, queuedID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'running' WHERE external_id = 'sesn_claim_250'`)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_lease_expires_at = NOW() - INTERVAL '15 seconds', worker_claim_trace_parent = $2 WHERE external_id = $1`, queuedID, claimTestTraceParent)

	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status = 'requires_action', worker_lease_expires_at = NOW() - INTERVAL '20 seconds', worker_external_metadata = '{}' WHERE external_id = 'cse_claim_251'`)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status = 'requires_action', worker_lease_expires_at = NOW() - INTERVAL '20 seconds', worker_external_metadata = '{"managed_agent_tool_permission_request:sevt_pending_1":{"public_event_id":"sevt_pending_1","request_id":"req_1","provider_tool_use_id":"tool_1"}}' WHERE external_id = 'cse_claim_252'`)
	execClaimTest(t, ctx, database, `ANALYZE code_sessions`)
	execClaimTest(t, ctx, database, `ANALYZE sessions`)

	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-fast-before-reap")); err != nil || found {
		t.Fatalf("fast path must not scan unrequested expired lease: found=%t err=%v", found, err)
	}

	reaperBound := buildCodeSessionClaimMapperRequeueRecoverable(yourbatis.DialectPostgres, 10, 100)
	reaperTx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var reaperPlan string
	if err := reaperTx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+reaperBound.SQL, reaperBound.Values()...).Scan(&reaperPlan); err != nil {
		_ = reaperTx.Rollback()
		t.Fatalf("RequeueRecoverable EXPLAIN failed: %v", err)
	}
	if err := reaperTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	t.Logf("RequeueRecoverable EXPLAIN JSON:\n%s", reaperPlan)
	for _, wantIdx := range []string{`"Index Name": "sessions_live_status_v1_idx"`, `"Index Name": "code_sessions_claim_reaper_v1_idx"`} {
		if !strings.Contains(reaperPlan, wantIdx) {
			t.Fatalf("expected %s in RequeueRecoverable EXPLAIN:\n%s", wantIdx, reaperPlan)
		}
	}

	requeued, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 100)
	if err != nil || len(requeued) != 2 {
		t.Fatalf("reaper requeued = %v err=%v, want 2 (running expired + orphan requires_action, excluding pending tool)", requeued, err)
	}
	recovered, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-after-reap"))
	if err != nil || !found || recovered.TraceParent != "" {
		t.Fatalf("recovered claim = %+v found=%t err=%v", recovered, found, err)
	}

	t.Run("page-2 batch drain requeues more than one batch", func(t *testing.T) {
		for i := 1; i <= 15; i++ {
			execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'running' WHERE external_id = $1`, fmt.Sprintf("sesn_claim_%d", i))
			execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_lease_expires_at = NOW() - INTERVAL '30 seconds' WHERE external_id = $1`, fmt.Sprintf("cse_claim_%d", i))
		}
		firstPage, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 6)
		if err != nil || len(firstPage) != 6 {
			t.Fatalf("page 1 = %d err=%v, want 6", len(firstPage), err)
		}
		secondPage, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 6)
		if err != nil || len(secondPage) != 6 {
			t.Fatalf("page 2 = %d err=%v, want 6", len(secondPage), err)
		}
		thirdPage, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 6)
		if err != nil || len(thirdPage) != 3 {
			t.Fatalf("page 3 = %d err=%v, want 3", len(thirdPage), err)
		}
	})
}

func TestMigrationConcurrentIndexIndisvalidGuardPostgres(t *testing.T) {
	rawURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if rawURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, rawURL)
	if _, err := provider.UpTo(ctx, 206); err != nil {
		t.Fatalf("migrate up to 206: %v", err)
	}
	blockerTx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blockerTx.Rollback()
	if _, err := blockerTx.ExecContext(ctx, `LOCK TABLE code_sessions IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	buildConn, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer buildConn.Close()
	if _, err := buildConn.ExecContext(ctx, `SET statement_timeout = '100ms'`); err != nil {
		t.Fatal(err)
	}
	_, buildErr := buildConn.ExecContext(ctx, `
		CREATE INDEX CONCURRENTLY code_sessions_claim_queue_v2_idx
			ON code_sessions (worker_claim_requested_at ASC, uuid ASC)
			WHERE deleted_at IS NULL AND status = 'active'
			  AND worker_claim_requested_at IS NOT NULL
			  AND metadata #>> '{config,worker_transport}' = 'claim'`)
	if buildErr == nil {
		t.Fatal("expected interrupted CREATE INDEX CONCURRENTLY to time out while blocker transaction is open")
	}
	if err := blockerTx.Rollback(); err != nil {
		t.Fatal(err)
	}

	var isValid bool
	if err := database.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = 'code_sessions_claim_queue_v2_idx'`).Scan(&isValid); err != nil || isValid {
		t.Fatalf("expected invalid leftover index, got isValid=%t err=%v", isValid, err)
	}

	if _, err := provider.UpTo(ctx, 207); err == nil || !strings.Contains(err.Error(), "DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_queue_v2_idx") {
		t.Fatalf("migration 00207 must reject invalid leftover index, got err=%v", err)
	}

	if _, err := database.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_queue_v2_idx`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 208); err != nil {
		t.Fatalf("migration retry after dropping invalid leftover failed: %v", err)
	}
	if err := database.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = 'code_sessions_claim_queue_v2_idx'`).Scan(&isValid); err != nil || !isValid {
		t.Fatalf("rebuilt index validity = (%t, %v), want true", isValid, err)
	}
}

func TestServerPoolSeparationAndSessionTimeoutsPostgres(t *testing.T) {
	rawURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if rawURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx := t.Context()
	_, migratedDB, provider := newIsolatedMigrationTestDatabase(t, rawURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("migrate isolated schema: %v", err)
	}
	var isolatedSchema string
	if err := migratedDB.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&isolatedSchema); err != nil {
		t.Fatal(err)
	}
	schemaURL := rawURL
	sep := "?"
	if strings.Contains(schemaURL, "?") {
		sep = "&"
	}
	schemaURL += sep + "search_path=" + isolatedSchema

	minOne := int32(1)
	cfg := config.Config{
		Database: config.DatabaseConfig{
			URL:                             schemaURL,
			MaxConns:                        2,
			MinConns:                        &minOne,
			RiverMaxConns:                   2,
			RiverMinConns:                   &minOne,
			ListenerMaxConns:                1,
			StatementTimeout:                500 * time.Millisecond,
			LockTimeout:                     150 * time.Millisecond,
			IdleInTransactionSessionTimeout: 250 * time.Millisecond,
		},
	}
	serverDB, err := OpenServer(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("OpenServer: %v", err)
	}
	defer serverDB.Close()

	if serverDB.SQLDB() == serverDB.RiverSQLDB() {
		t.Fatal("RiverSQLDB must use a separate pool from API SQLDB")
	}
	if serverDB.RiverDB() == serverDB {
		t.Fatal("RiverDB must wrap RiverSQLDB separately from API DB")
	}
	if serverDB.ListenerPool() == serverDB.pool {
		t.Fatal("ListenerPool must use a separate pool from API pool")
	}

	t.Run("statement_timeout aborts slow API query", func(t *testing.T) {
		var ignored int
		err := serverDB.SQLDB().QueryRowContext(ctx, `SELECT 1 FROM pg_sleep(1)`).Scan(&ignored)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("expected 57014 query_canceled, got %v", err)
		}
	})

	t.Run("lock_timeout aborts blocked lock acquisition", func(t *testing.T) {
		tx1, err := serverDB.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx1.Rollback()
		if _, err := tx1.ExecContext(ctx, `SELECT pg_advisory_xact_lock(99887766)`); err != nil {
			t.Fatal(err)
		}
		tx2, err := serverDB.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx2.Rollback()
		_, err = tx2.ExecContext(ctx, `SELECT pg_advisory_xact_lock(99887766)`)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("expected 55P03 lock_not_available, got %v", err)
		}
	})

	t.Run("idle_in_transaction_session_timeout terminates idle open transaction", func(t *testing.T) {
		tx, err := serverDB.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			t.Fatal(err)
		}
		time.Sleep(450 * time.Millisecond)
		err = tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
		if err == nil {
			t.Fatal("expected idle_in_transaction_session_timeout error, got nil")
		}
	})

	t.Run("listener pool disables statement_timeout and keeps LISTEN alive", func(t *testing.T) {
		conn, err := serverDB.ListenerPool().Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		var st string
		if err := conn.QueryRow(ctx, `SHOW statement_timeout`).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "0" {
			t.Fatalf("listener statement_timeout = %q, want 0", st)
		}
		if _, err := conn.Exec(ctx, `LISTEN wave2_db_p0_test`); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(650 * time.Millisecond)
			_, _ = serverDB.SQLDB().ExecContext(ctx, `NOTIFY wave2_db_p0_test, 'ok'`)
		}()
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		notification, err := conn.Conn().WaitForNotification(waitCtx)
		if err != nil || notification.Payload != "ok" {
			t.Fatalf("WaitForNotification = (%+v, %v), want payload ok", notification, err)
		}
	})

	t.Run("migration pool disables statement_timeout and keeps lock_timeout", func(t *testing.T) {
		migPool, err := openPoolWithConfig(ctx, migrationPoolConfig(serverDB.pool.Config()))
		if err != nil {
			t.Fatal(err)
		}
		defer migPool.Close()
		var st, lt, idleTx string
		if err := migPool.QueryRow(ctx, `SELECT current_setting('statement_timeout'), current_setting('lock_timeout'), current_setting('idle_in_transaction_session_timeout')`).Scan(&st, &lt, &idleTx); err != nil {
			t.Fatal(err)
		}
		if st != "0" || lt != "5s" || idleTx != "0" {
			t.Fatalf("migration timeouts = (statement=%q, lock=%q, idle_tx=%q), want (0, 5s, 0)", st, lt, idleTx)
		}
		var one int
		if err := migPool.QueryRow(ctx, `SELECT 1 FROM pg_sleep(0.65)`).Scan(&one); err != nil {
			t.Fatalf("migration pool aborted query longer than API statement_timeout: %v", err)
		}
	})

	t.Run("saturating river and listener pools does not starve API pool and saturating API pool does not block RiverDB worker queries", func(t *testing.T) {
		listenConn, err := serverDB.ListenerPool().Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer listenConn.Release()

		for range 2 {
			c, err := serverDB.RiverSQLDB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
		}
		apiCtx, cancelAPI := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancelAPI()
		var result int
		if err := serverDB.SQLDB().QueryRowContext(apiCtx, `SELECT 42`).Scan(&result); err != nil || result != 42 {
			t.Fatalf("API query starved while River + Listener pools saturated: result=%d err=%v", result, err)
		}
	})

	t.Run("real RiverDB mapper queries run cleanly while API pool is 100% saturated", func(t *testing.T) {
		for range 2 {
			c, err := serverDB.SQLDB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
		}
		workerCtx, cancelWorker := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancelWorker()
		requeued, err := serverDB.RiverDB().ReapClaimableCodeSessions(workerCtx, 10*time.Second, 10)
		if err != nil || len(requeued) != 0 {
			t.Fatalf("RiverDB.ReapClaimableCodeSessions under API saturation = (%v, %v)", requeued, err)
		}
		if _, err := serverDB.RiverDB().GetDeployment(workerCtx, claimTestWorkspace, "dep_missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("RiverDB.GetDeployment under API saturation = %v, want ErrNotFound", err)
		}
	})
}
