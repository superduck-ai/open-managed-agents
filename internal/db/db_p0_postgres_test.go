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

func TestDeleteSessionIdleAndScheduleRecoveryNoDeadlockPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	execClaimTest(t, ctx, database, `
		INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config)
		VALUES ($1, 'env_claim', $2, $3, 'cloud-env', '{"type":"cloud"}'::jsonb)
		ON CONFLICT DO NOTHING`,
		envUUID, claimTestOrganization, claimTestWorkspace,
	)

	for iter := 1; iter <= 20; iter++ {
		sessionUUID := fmt.Sprintf("53000000-0000-0000-0010-%012d", iter)
		sessionExtID := fmt.Sprintf("sesn_deadlock_%d", iter)
		codeExtID := fmt.Sprintf("cse_deadlock_%d", iter)
		workUUID := fmt.Sprintf("53000000-0000-0000-0011-%012d", iter)
		sandboxUUID := fmt.Sprintf("53000000-0000-0000-0012-%012d", iter)
		providerSandboxID := fmt.Sprintf("sbx_deadlock_%d", iter)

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
			INSERT INTO code_sessions (
				external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
				environment_uuid, environment_external_id, status, worker_status, idle_since, metadata, current_worker_epoch
			) VALUES ($1, $2, $3, $4, $5, $6, 'env_claim', 'active', 'idle', NULL, '{}', 1)`,
			codeExtID, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExtID, envUUID,
		)
		execClaimTest(t, ctx, database, `
			INSERT INTO environment_work (
				uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
				session_uuid, state
			) VALUES ($1, $2, $3, $4, $5, 'env_claim', $6, 'active')`,
			workUUID, fmt.Sprintf("ewrk_deadlock_%d", iter), claimTestOrganization, claimTestWorkspace, envUUID, sessionUUID,
		)
		execClaimTest(t, ctx, database, `
			INSERT INTO environment_sandboxes (
				uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid,
				template, provider_sandbox_id, state
			) VALUES ($1, $2, $3, $4, $5, 'env_claim', $6, 'managed-agent-sandbox', $7, 'running')`,
			sandboxUUID, fmt.Sprintf("esbx_deadlock_%d", iter), claimTestOrganization, claimTestWorkspace, envUUID, workUUID, providerSandboxID,
		)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var delErr, recErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, delErr = store.DeleteSession(ctx, claimTestWorkspace, sessionExtID)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, recErr = store.ScheduleEnvironmentSandboxRecoveryForCodeSession(ctx, codeExtID, providerSandboxID, errors.New("sandbox lost"), "")
		}()
		close(start)
		wg.Wait()

		for _, err := range []error{delErr, recErr} {
			if err == nil {
				continue
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
				t.Fatalf("iteration %d hit PostgreSQL 40P01 deadlock: delErr=%v recErr=%v", iter, delErr, recErr)
			}
			t.Fatalf("iteration %d unexpected error: delErr=%v recErr=%v", iter, delErr, recErr)
		}

		var csStatus string
		if err := database.QueryRowContext(ctx, `SELECT status FROM code_sessions WHERE external_id = $1`, codeExtID).Scan(&csStatus); err != nil || csStatus != "terminated" {
			t.Fatalf("iteration %d code_session status = %q err=%v, want terminated", iter, csStatus, err)
		}
	}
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

	bound := buildCodeSessionClaimMapperLockNextClaimable(yourbatis.DialectPostgres, 10)
	args := make([]any, len(bound.Args))
	for i, arg := range bound.Args {
		args[i] = arg.Value
	}
	explainPlan := func(query string, queryArgs ...any) string {
		t.Helper()
		rows, err := database.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, queryArgs...)
		if err != nil {
			t.Fatalf("EXPLAIN ANALYZE failed: %v", err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}

	emptyPlan := explainPlan(bound.SQL, args...)
	t.Logf("LockNextClaimable empty-queue EXPLAIN (ANALYZE, BUFFERS):\n%s", emptyPlan)
	if !strings.Contains(emptyPlan, "code_sessions_claim_queue_v2_idx") {
		t.Fatalf("expected code_sessions_claim_queue_v2_idx in empty-queue EXPLAIN:\n%s", emptyPlan)
	}
	for _, forbidden := range []string{"Seq Scan on code_sessions", "session_events", "jsonb_each", "sha256"} {
		if strings.Contains(emptyPlan, forbidden) {
			t.Fatalf("forbidden operation %q found in fast-path LockNextClaimable EXPLAIN:\n%s", forbidden, emptyPlan)
		}
	}

	queuedID := "cse_claim_250"
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, queuedID, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	queuedPlan := explainPlan(bound.SQL, args...)
	t.Logf("LockNextClaimable queued EXPLAIN (ANALYZE, BUFFERS):\n%s", queuedPlan)
	if !strings.Contains(queuedPlan, "code_sessions_claim_queue_v2_idx") {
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

	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-fast-before-reap")); err != nil || found {
		t.Fatalf("fast path must not scan unrequested expired lease: found=%t err=%v", found, err)
	}
	requeued, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 100)
	if err != nil || len(requeued) != 1 || requeued[0] != queuedID {
		t.Fatalf("reaper requeued = %v err=%v, want [%s]", requeued, err, queuedID)
	}
	recovered, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-after-reap"))
	if err != nil || !found || recovered.CodeSessionExternalID != queuedID || recovered.TraceParent != "" {
		t.Fatalf("recovered claim = %+v found=%t err=%v", recovered, found, err)
	}
}

func TestServerPoolSeparationAndSessionTimeoutsPostgres(t *testing.T) {
	rawURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if rawURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, _, _ := newIsolatedMigrationTestDatabase(t, rawURL)
	var schema string
	isolatedDB, err := sql.Open("pgx", rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer isolatedDB.Close()
	if err := isolatedDB.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		Database: config.DatabaseConfig{
			URL:                             rawURL,
			MaxConns:                        2,
			MinConns:                        1,
			RiverMaxConns:                   2,
			RiverMinConns:                   1,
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

	t.Run("saturating river pool and listener pool does not starve API pool", func(t *testing.T) {
		listenConn, err := serverDB.ListenerPool().Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer listenConn.Release()

		riverConns := make([]*sql.Conn, 0, 2)
		for range 2 {
			c, err := serverDB.RiverSQLDB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			riverConns = append(riverConns, c)
		}
		defer func() {
			for _, c := range riverConns {
				_ = c.Close()
			}
		}()

		apiCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		var result int
		if err := serverDB.SQLDB().QueryRowContext(apiCtx, `SELECT 42`).Scan(&result); err != nil || result != 42 {
			t.Fatalf("API query starved while River + Listener pools saturated: result=%d err=%v", result, err)
		}
	})
}
