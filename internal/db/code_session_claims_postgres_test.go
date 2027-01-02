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

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

const (
	claimTestOrganization = "53000000-0000-0000-0000-000000000001"
	claimTestWorkspace    = "53000000-0000-0000-0000-000000000002"
)

func newCodeSessionClaimTestStore(t *testing.T) (context.Context, *sql.DB, *DB) {
	t.Helper()
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	return ctx, database, &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
}

func seedClaimCodeSession(t *testing.T, ctx context.Context, database *sql.DB, index int, transport, sessionStatus string) string {
	t.Helper()
	sessionUUID := fmt.Sprintf("53000000-0000-0000-0001-%012d", index)
	codeSessionID := fmt.Sprintf("cse_claim_%d", index)
	if _, err := database.ExecContext(ctx, `
		insert into sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) values ($1, $2, $3, $4, '53000000-0000-0000-0000-000000000004',
			'53000000-0000-0000-0000-000000000003', 'env_claim', '53000000-0000-0000-0000-000000000005',
			'agent_claim', 1, '{}', $5)`,
		sessionUUID, fmt.Sprintf("sesn_claim_%d", index), claimTestOrganization, claimTestWorkspace, sessionStatus,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		insert into code_sessions (
			external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			environment_uuid, environment_external_id, metadata, current_worker_epoch
		) values ($1, $2, $3, $4, $5, '53000000-0000-0000-0000-000000000003', 'env_claim',
			jsonb_build_object('config', jsonb_build_object('worker_transport', $6::text)), 1)`,
		codeSessionID, claimTestOrganization, claimTestWorkspace, sessionUUID, fmt.Sprintf("sesn_claim_%d", index), transport,
	); err != nil {
		t.Fatalf("seed code session: %v", err)
	}
	return codeSessionID
}

const claimTestTraceParent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"

func claimTestInput(workerID string) ClaimCodeSessionInput {
	return ClaimCodeSessionInput{
		WorkerID: workerID, OAuthAccessTokenHash: "hash-" + workerID,
		ClaimTTL: 30 * time.Second, LeaseGrace: 10 * time.Second, MaxAttempts: 3, ExhaustedHold: time.Minute,
	}
}

func execClaimTest(t *testing.T, ctx context.Context, database *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.ExecContext(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func reapClaimableTest(t *testing.T, ctx context.Context, store *DB) []string {
	t.Helper()
	ids, err := store.ReapClaimableCodeSessions(ctx, 10*time.Second, 100)
	if err != nil {
		t.Fatalf("ReapClaimableCodeSessions: %v", err)
	}
	return ids
}

func registerIdleClaimTest(t *testing.T, ctx context.Context, store *DB, claim CodeSessionClaim) {
	t.Helper()
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, claim.CodeSessionExternalID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	idle := "idle"
	if _, err := store.UpdateCodeSessionWorkerState(ctx, claim.CodeSessionExternalID, UpdateCodeSessionWorkerStateInput{WorkerEpoch: claim.WorkerEpoch, WorkerStatus: &idle}); err != nil {
		t.Fatal(err)
	}
}

func TestCodeSessionClaimsPostgresNoProgressIdleReleasesExhaustBeyondCapacity(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	const sessionCount, slots = 5, 2
	for index := 1; index <= sessionCount; index++ {
		status := "running"
		if index%2 == 0 {
			status = "rescheduling"
		}
		seedClaimCodeSession(t, ctx, database, index, "claim", status)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		reapClaimableTest(t, ctx, store)
		seen := make(map[string]bool)
		for len(seen) < sessionCount {
			batch := make([]CodeSessionClaim, 0, slots)
			for range min(slots, sessionCount-len(seen)) {
				input := claimTestInput("worker-a")
				input.OAuthAccessTokenHash = fmt.Sprintf("hash-%d-%d", attempt, len(seen))
				claim, found, err := store.ClaimNextCodeSession(ctx, input)
				if err != nil || !found || claim.Exhausted || seen[claim.CodeSessionExternalID] {
					t.Fatalf("attempt %d claim = %+v found=%t repeated=%t err=%v", attempt, claim, found, seen[claim.CodeSessionExternalID], err)
				}
				seen[claim.CodeSessionExternalID] = true
				registerIdleClaimTest(t, ctx, store, claim)
				batch = append(batch, claim)
			}
			for _, claim := range batch {
				if err := store.ReleaseCodeSessionClaim(ctx, claim.CodeSessionExternalID, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
					t.Fatal(err)
				}
			}
		}
		if claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
			t.Fatalf("attempt %d cooldown reclaimed %+v found=%t err=%v", attempt, claim, found, err)
		}
		var preserved int
		if err := database.QueryRowContext(ctx, `select count(*) from code_sessions where worker_claim_attempts = $1`, attempt).Scan(&preserved); err != nil || preserved != sessionCount {
			t.Fatalf("attempt %d preserved budgets=%d want=%d err=%v", attempt, preserved, sessionCount, err)
		}
		execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second'`)
	}
	reapClaimableTest(t, ctx, store)
	for index := range sessionCount {
		claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
		if err != nil || !found || !claim.Exhausted {
			t.Fatalf("exhausted claim %d = %+v found=%t err=%v", index, claim, found, err)
		}
	}
	if claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
		t.Fatalf("exhausted hold reclaimed %+v found=%t err=%v", claim, found, err)
	}
}

func TestCodeSessionClaimsPostgresRequestedInputPrecedesRecovery(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	execClaimTest(t, ctx, database, `update code_sessions set updated_at = now() - interval '1 hour'`)
	requested := seedClaimCodeSession(t, ctx, database, 2, "claim", "idle")
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, requested, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || claim.CodeSessionExternalID != requested || claim.TraceParent != claimTestTraceParent {
		t.Fatalf("requested input claim = %+v found=%t err=%v", claim, found, err)
	}
}

func TestCodeSessionClaimsPostgresFreshInputBypassesOnlyNoProgressIdleCooldown(t *testing.T) {
	for _, releaseBeforeInput := range []bool{true, false} {
		t.Run(fmt.Sprintf("release_before_input_%t", releaseBeforeInput), func(t *testing.T) {
			ctx, database, store := newCodeSessionClaimTestStore(t)
			id := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
			reapClaimableTest(t, ctx, store)
			claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
			if err != nil || !found {
				t.Fatalf("initial claim=%+v found=%t err=%v", claim, found, err)
			}
			registerIdleClaimTest(t, ctx, store, claim)
			execClaimTest(t, ctx, database, `update code_sessions set worker_claim_attempts = 3 where external_id = $1`, id)
			release := func() {
				t.Helper()
				if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
					t.Fatal(err)
				}
			}
			if releaseBeforeInput {
				release()
			}
			execClaimTest(t, ctx, database, `update code_sessions set idle_since = null where external_id = $1`, id)
			if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
				t.Fatal(err)
			}
			if !releaseBeforeInput {
				if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
					t.Fatalf("live worker stolen found=%t err=%v", found, err)
				}
				release()
			}
			next, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
			if err != nil || !found || next.Exhausted || next.WorkerEpoch != claim.WorkerEpoch+1 || next.TraceParent != claimTestTraceParent {
				t.Fatalf("fresh input claim=%+v found=%t err=%v", next, found, err)
			}
		})
	}
}

func TestCodeSessionClaimsPostgresFreshInputPreservesOtherClaimBudgets(t *testing.T) {
	for _, state := range []string{"inflight", "retry", "exhausted", "permanent"} {
		t.Run(state, func(t *testing.T) {
			ctx, database, store := newCodeSessionClaimTestStore(t)
			id := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
			reapClaimableTest(t, ctx, store)
			claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
			if err != nil || !found {
				t.Fatalf("initial claim=%+v found=%t err=%v", claim, found, err)
			}
			switch state {
			case "retry":
				registerIdleClaimTest(t, ctx, store, claim)
				if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseRetry); err != nil {
					t.Fatal(err)
				}
			case "exhausted":
				registerIdleClaimTest(t, ctx, store, claim)
				execClaimTest(t, ctx, database, `update code_sessions set worker_claim_attempts = 3, worker_lease_expires_at = now() - interval '11 seconds' where external_id = $1`, id)
				reapClaimableTest(t, ctx, store)
				if exhausted, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || !found || !exhausted.Exhausted {
					t.Fatalf("exhausted claim=%+v found=%t err=%v", exhausted, found, err)
				}
			case "permanent":
				if _, err := store.FailCodeSessionClaimPermanently(ctx, FailCodeSessionClaimInput{CodeSessionExternalID: id, WorkerID: "worker-a", WorkerEpoch: claim.WorkerEpoch, MaxAttempts: 3, Hold: time.Minute}); err != nil {
					t.Fatal(err)
				}
			}
			var before, after int
			if err := database.QueryRowContext(ctx, `select worker_claim_attempts from code_sessions where external_id = $1`, id).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
				t.Fatal(err)
			}
			if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-c")); err != nil || found {
				t.Fatalf("fresh input bypassed %s hold found=%t err=%v", state, found, err)
			}
			if err := database.QueryRowContext(ctx, `select worker_claim_attempts from code_sessions where external_id = $1`, id).Scan(&after); err != nil || after != before {
				t.Fatalf("%s attempts=%d want=%d err=%v", state, after, before, err)
			}
		})
	}
}

func TestCodeSessionClaimsPostgresFreshInputDuringExhaustion(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	id := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_attempts = 3, worker_claimed_by = 'empty'`)
	reapClaimableTest(t, ctx, store)
	hold, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || !hold.Exhausted {
		t.Fatalf("expected exhausted hold: %+v err=%v", hold, err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second'`)
	repeated, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || !repeated.Exhausted || repeated.WorkerEpoch != hold.WorkerEpoch {
		t.Fatalf("expected failure publication retry: %+v err=%v", repeated, err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'idle'`)
	if err := store.ResetExhaustedCodeSessionClaim(ctx, hold.CodeSessionUUID, hold.WorkerEpoch); err != nil {
		t.Fatal(err)
	}
	next, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-c"))
	if err != nil || !found || next.Exhausted || next.TraceParent != claimTestTraceParent {
		t.Fatalf("new input lost during failure publication: %+v found=%t err=%v", next, found, err)
	}
}

func TestCodeSessionClaimsPostgresWorkerProgressClearsFreshRequest(t *testing.T) {
	for _, status := range []string{"running", "requires_action"} {
		t.Run(status, func(t *testing.T) {
			checkWorkerProgressClearsRequest(t, status)
		})
	}
}

func checkWorkerProgressClearsRequest(t *testing.T, status string) {
	t.Helper()
	ctx, database, store := newCodeSessionClaimTestStore(t)
	id := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found {
		t.Fatalf("initial claim=%+v found=%t err=%v", claim, found, err)
	}
	registerIdleClaimTest(t, ctx, store, claim)
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateCodeSessionWorkerState(ctx, id, UpdateCodeSessionWorkerStateInput{WorkerEpoch: claim.WorkerEpoch, WorkerStatus: &status}); err != nil {
		t.Fatal(err)
	}
	var requested sql.NullTime
	var attempts int
	if err := database.QueryRowContext(ctx, `select worker_claim_requested_at, worker_claim_attempts from code_sessions where external_id = $1`, id).Scan(&requested, &attempts); err != nil || requested.Valid || attempts != 0 {
		t.Fatalf("worker progress requested=%v attempts=%d err=%v", requested, attempts, err)
	}
	idle := "idle"
	if _, err := store.UpdateCodeSessionWorkerState(ctx, id, UpdateCodeSessionWorkerStateInput{WorkerEpoch: claim.WorkerEpoch, WorkerStatus: &idle}); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'idle' where external_id = 'sesn_claim_1'`)
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
		t.Fatalf("completed input caused idle reclaim found=%t err=%v", found, err)
	}
}

func TestCodeSessionClaimsPostgresRejectsIneligibleSessions(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	seedClaimCodeSession(t, ctx, database, 1, "nats", "running")
	idle := seedClaimCodeSession(t, ctx, database, 2, "claim", "idle")
	live := seedClaimCodeSession(t, ctx, database, 3, "claim", "running")
	execClaimTest(t, ctx, database, `update code_sessions set worker_lease_expires_at = now() - interval '5 seconds' where external_id = $1`, live)
	deleted := seedClaimCodeSession(t, ctx, database, 4, "claim", "running")
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, deleted, ""); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update sessions set deleted_at = now() where external_id = 'sesn_claim_4'`)

	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a")); err != nil || found {
		t.Fatalf("ineligible sessions claimed: found=%t err=%v", found, err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestWorkspace, claimTestWorkspace, idle, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign organization request: %v", err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, idle, "worker-a", 1, CodeSessionClaimReleaseRetry); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("release without claim: %v", err)
	}
}

func TestCodeSessionClaimsPostgresConcurrentClaimsAreExclusive(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "idle")
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, codeSessionID, ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan bool, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, found, err := store.ClaimNextCodeSession(ctx, claimTestInput(fmt.Sprintf("worker-%d", i)))
			if err != nil {
				t.Error(err)
			}
			results <- found
		}()
	}
	wg.Wait()
	close(results)
	claimed := 0
	for found := range results {
		if found {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("claimed %d times, want 1", claimed)
	}
}

func TestCodeSessionClaimsPostgresLifecycle(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "idle")
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, codeSessionID, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, codeSessionID, "00-ffffffffffffffffffffffffffffffff-ffffffffffffffff-01"); err != nil {
		t.Fatal(err)
	}
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || claim.Exhausted || claim.CodeSessionExternalID != codeSessionID || claim.WorkerEpoch != 2 {
		t.Fatalf("first claim = %+v found=%t err=%v", claim, found, err)
	}
	if claim.TraceParent != claimTestTraceParent || claim.RequestedAt == nil {
		t.Fatalf("first claim trace=%q requested_at=%v, want the first request's trace", claim.TraceParent, claim.RequestedAt)
	}
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
		t.Fatalf("claim within claim TTL: found=%t err=%v", found, err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, codeSessionID, "worker-b", claim.WorkerEpoch, CodeSessionClaimReleaseRetry); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("release by another worker: %v", err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, codeSessionID, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseHandoff); err != nil {
		t.Fatal(err)
	}
	second, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || second.WorkerEpoch != 3 {
		t.Fatalf("claim after shutdown release = %+v found=%t err=%v", second, found, err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, codeSessionID, "worker-b", second.WorkerEpoch, CodeSessionClaimReleaseRetry); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-c")); err != nil || found {
		t.Fatalf("claim during failure backoff: found=%t err=%v", found, err)
	}

	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second' where external_id = $1`, codeSessionID)
	third, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-c"))
	if err != nil || !found || third.WorkerEpoch != 4 {
		t.Fatalf("claim after backoff = %+v found=%t err=%v", third, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, second.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale epoch register: %v", err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, third.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCodeSessionWorkerConnectedForEpoch(ctx, codeSessionID, third.WorkerEpoch); err != nil {
		t.Fatal(err)
	}
	var requested sql.NullTime
	var attempts int
	if err := database.QueryRowContext(ctx, `select worker_claim_attempts from code_sessions where external_id = $1`, codeSessionID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts == 0 {
		t.Fatal("event stream connect before the worker reported state reset claim attempts")
	}
	idle := "idle"
	if _, err := store.UpdateCodeSessionWorkerState(ctx, codeSessionID, UpdateCodeSessionWorkerStateInput{WorkerEpoch: third.WorkerEpoch, WorkerStatus: &idle}); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `select worker_claim_requested_at, worker_claim_attempts from code_sessions where external_id = $1`, codeSessionID).Scan(&requested, &attempts); err != nil {
		t.Fatal(err)
	}
	if requested.Valid || attempts != 2 {
		t.Fatalf("after register and worker state: requested=%v attempts=%d", requested, attempts)
	}

	execClaimTest(t, ctx, database, `update code_sessions set worker_lease_expires_at = now() - interval '5 seconds' where external_id = $1`, codeSessionID)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-d")); err != nil || found {
		t.Fatalf("idle session with expired lease claimed: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'running' where external_id = 'sesn_claim_1'`)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-d")); err != nil || found {
		t.Fatalf("running session claimed within lease grace: found=%t err=%v", found, err)
	}
	if _, err := store.RecordCodeSessionWorkerHeartbeat(ctx, codeSessionID, third.WorkerEpoch, fixedWorkerLease(20*time.Second, 10*time.Second)); err != nil {
		t.Fatalf("heartbeat within grace: %v", err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_lease_expires_at = now() - interval '11 seconds' where external_id = $1`, codeSessionID)
	reapClaimableTest(t, ctx, store)
	takeover, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-d"))
	if err != nil || !found || takeover.WorkerEpoch != 5 {
		t.Fatalf("takeover after grace = %+v found=%t err=%v", takeover, found, err)
	}
	if takeover.TraceParent != "" {
		t.Fatalf("lease takeover reused dispatch trace=%q", takeover.TraceParent)
	}
	if _, err := store.RecordCodeSessionWorkerHeartbeat(ctx, codeSessionID, third.WorkerEpoch, fixedWorkerLease(20*time.Second, 10*time.Second)); err == nil {
		t.Fatal("stale worker heartbeat accepted after takeover")
	}
}

func TestCodeSessionClaimsPostgresExhaustion(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	expire := `update code_sessions set worker_claim_expires_at = now() - interval '1 second' where external_id = $1`
	reapClaimableTest(t, ctx, store)
	for attempt := 1; attempt <= 3; attempt++ {
		claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
		if err != nil || !found || claim.Exhausted {
			t.Fatalf("attempt %d = %+v found=%t err=%v", attempt, claim, found, err)
		}
		execClaimTest(t, ctx, database, expire, codeSessionID)
	}
	exhausted, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || !exhausted.Exhausted || exhausted.WorkerEpoch != 5 {
		t.Fatalf("exhausted claim = %+v found=%t err=%v", exhausted, found, err)
	}
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a")); err != nil || found {
		t.Fatalf("claim during exhausted hold: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, expire, codeSessionID)
	reapClaimableTest(t, ctx, store)
	repeated, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || !repeated.Exhausted || repeated.WorkerEpoch != exhausted.WorkerEpoch {
		t.Fatalf("repeated hold after failed publication = %+v found=%t err=%v", repeated, found, err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, exhausted.CodeSessionUUID, exhausted.WorkerEpoch-1); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("reset with stale epoch: %v", err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, exhausted.CodeSessionUUID, exhausted.WorkerEpoch); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'idle' where external_id = 'sesn_claim_1'`)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a")); err != nil || found {
		t.Fatalf("failed idle session claimed after recovery-only reset: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'running' where external_id = 'sesn_claim_1'`)
	reapClaimableTest(t, ctx, store)
	if claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a")); err != nil || !found || claim.Exhausted {
		t.Fatalf("claim after new input = %+v found=%t err=%v", claim, found, err)
	}
}

func TestCodeSessionClaimsPostgresExhaustedRetryPreservesFreshInput(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	expire := `update code_sessions set worker_claim_expires_at = now() - interval '1 second' where external_id = $1`
	reapClaimableTest(t, ctx, store)
	for range 3 {
		if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a")); err != nil || !found {
			t.Fatalf("claim = found=%t err=%v", found, err)
		}
		execClaimTest(t, ctx, database, expire, codeSessionID)
	}
	exhausted, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || !exhausted.Exhausted {
		t.Fatalf("exhausted claim = %+v found=%t err=%v", exhausted, found, err)
	}
	execClaimTest(t, ctx, database, expire, codeSessionID)
	reapClaimableTest(t, ctx, store)
	repeated, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found || !repeated.Exhausted {
		t.Fatalf("repeated exhausted claim = %+v found=%t err=%v", repeated, found, err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, codeSessionID, claimTestTraceParent); err != nil {
		t.Fatalf("fresh input during repeated hold: %v", err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, exhausted.CodeSessionUUID, exhausted.WorkerEpoch); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'idle' where external_id = 'sesn_claim_1'`)
	next, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || next.Exhausted {
		t.Fatalf("fresh input during repeated exhausted hold was lost: claim=%+v found=%t err=%v", next, found, err)
	}
}

func TestCodeSessionClaimsPostgresExhaustionClearsCrashedRegistration(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found {
		t.Fatalf("claim = %+v found=%t err=%v", claim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions
		set worker_lease_expires_at = now() - interval '11 seconds', worker_claim_attempts = 3
		where external_id = $1`, codeSessionID)
	reapClaimableTest(t, ctx, store)
	exhausted, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || !exhausted.Exhausted || exhausted.WorkerEpoch != claim.WorkerEpoch+1 {
		t.Fatalf("exhausted claim = %+v found=%t err=%v", exhausted, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale register after exhaustion: %v", err)
	}
	var leaseCleared bool
	if err := database.QueryRowContext(ctx, `select worker_lease_expires_at is null from code_sessions where external_id = $1`, codeSessionID).Scan(&leaseCleared); err != nil || !leaseCleared {
		t.Fatalf("exhaustion kept the crashed worker lease: cleared=%t err=%v", leaseCleared, err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, exhausted.CodeSessionUUID, exhausted.WorkerEpoch); err != nil {
		t.Fatalf("reset after crashed registration: %v", err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = null where external_id = $1`, codeSessionID)
	reapClaimableTest(t, ctx, store)
	if recovered, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || !found || recovered.Exhausted {
		t.Fatalf("claim after reset = %+v found=%t err=%v", recovered, found, err)
	}
}

func TestCodeSessionClaimsPostgresPermanentFailure(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found {
		t.Fatalf("claim = %+v found=%t err=%v", claim, found, err)
	}
	input := FailCodeSessionClaimInput{CodeSessionExternalID: codeSessionID, WorkerID: "worker-b", WorkerEpoch: claim.WorkerEpoch, MaxAttempts: 3, Hold: time.Minute}
	if _, err := store.FailCodeSessionClaimPermanently(ctx, input); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("permanent failure by another worker: %v", err)
	}
	input.WorkerID = "worker-a"
	failed, err := store.FailCodeSessionClaimPermanently(ctx, input)
	if err != nil || !failed.Exhausted || failed.CodeSessionUUID == "" || failed.WorkerEpoch != claim.WorkerEpoch+1 {
		t.Fatalf("permanent failure = %+v err=%v", failed, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale register after permanent failure: %v", err)
	}
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
		t.Fatalf("permanently failed session claimed during hold: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second' where external_id = $1`, codeSessionID)
	reapClaimableTest(t, ctx, store)
	again, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || !again.Exhausted || again.WorkerEpoch != failed.WorkerEpoch {
		t.Fatalf("unreset permanent failure must stay exhausted: %+v found=%t err=%v", again, found, err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, failed.CodeSessionUUID, failed.WorkerEpoch-1); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("reset with the fenced epoch: %v", err)
	}
	if err := store.ResetExhaustedCodeSessionClaim(ctx, failed.CodeSessionUUID, failed.WorkerEpoch); err != nil {
		t.Fatal(err)
	}
}

func TestCodeSessionClaimsPostgresIdleReleaseClearsLease(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeSessionID := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-a"))
	if err != nil || !found {
		t.Fatalf("claim = %+v found=%t err=%v", claim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, codeSessionID, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'idle' where external_id = 'sesn_claim_1'`)
	if err := store.ReleaseCodeSessionClaim(ctx, codeSessionID, "worker-b", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("idle release by another worker: %v", err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, codeSessionID, "worker-a", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b")); err != nil || found {
		t.Fatalf("idle released session claimed without input: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `update sessions set status = 'running' where external_id = 'sesn_claim_1'`)
	reapClaimableTest(t, ctx, store)
	next, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-b"))
	if err != nil || !found || next.WorkerEpoch != claim.WorkerEpoch+1 {
		t.Fatalf("claim after idle release = %+v found=%t err=%v", next, found, err)
	}
}

func fixedWorkerLease(ttl, grace time.Duration) WorkerLeasePolicy {
	return func(string) WorkerLeaseTimings { return WorkerLeaseTimings{TTL: ttl, Grace: grace} }
}

func TestManagedAgentLaunchCleanupPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 1, "nats", "running")
	session := Session{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, ExternalID: "sesn_claim_1"}
	epoch, err := store.RotateManagedAgentCodeSessionCredentials(ctx, session, codeID, "replacement-hash")
	if err != nil || epoch != 2 {
		t.Fatalf("recovery = (%d, %v)", epoch, err)
	}
	for _, tc := range []struct {
		name    string
		session Session
		epoch   int64
	}{
		{"stale launch", session, 1}, {"missing epoch", session, 0},
		{"other workspace", Session{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestOrganization}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminated, err := store.TerminateManagedAgentLaunch(ctx, tc.session, codeID, tc.epoch)
			if err != nil || terminated {
				t.Fatalf("incorrect cleanup = (%t, %v)", terminated, err)
			}
		})
	}
	var status, hash string
	if err := database.QueryRowContext(ctx, `select status, oauth_access_token_hash from code_sessions where external_id = $1`, codeID).Scan(&status, &hash); err != nil {
		t.Fatal(err)
	}
	if status != "active" || hash != "replacement-hash" {
		t.Fatalf("recovered session changed: %s %s", status, hash)
	}
	terminated, err := store.TerminateManagedAgentLaunch(ctx, session, codeID, epoch)
	if err != nil || !terminated {
		t.Fatalf("current cleanup = (%t, %v)", terminated, err)
	}
	if _, err := store.RotateManagedAgentCodeSessionCredentials(ctx, session, codeID, "too-late"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recovered a terminated launch: %v", err)
	}
	if terminated, err := store.TerminateManagedAgentLaunch(ctx, session, codeID, epoch); err != nil || terminated {
		t.Fatalf("repeated cleanup = (%t, %v)", terminated, err)
	}
}

func TestOAuthHandoffCommitsBeforeWorkerClaim(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	id := seedClaimCodeSession(t, ctx, database, 1, "claim", "idle")
	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata='{"managed_agent_tool_permission_request:grant":{}}' where external_id=$1`, id)
	options := CodeSessionHandoffOptions{CompletedToolID: "grant", WorkerTraceParent: new(claimTestTraceParent)}
	if _, err := store.PrepareActiveCodeSessionHandoff(ctx, id, options); err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var lockedID string
	if err := tx.QueryRowContext(ctx, `SELECT external_id FROM code_sessions WHERE external_id = $1 FOR UPDATE NOWAIT`, id).Scan(&lockedID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("PrepareActiveCodeSessionHandoff held row lock: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimNextCodeSession(ctx, claimTestInput("before")); ok || err != nil {
		t.Fatalf("交接前领取 %v, %v", ok, err)
	}
	failed := errors.New("交接失败")
	if _, _, err := store.CompleteActiveCodeSessionHandoff(ctx, id, options, func(CodeSession) error { return failed }); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimNextCodeSession(ctx, claimTestInput("during")); ok || err != nil {
		t.Fatalf("交接失败后领取 %v, %v", ok, err)
	}
	if _, woke, err := store.CompleteActiveCodeSessionHandoff(ctx, id, options, nil); err != nil || !woke {
		t.Fatalf("CompleteActiveCodeSessionHandoff = (woke=%t, err=%v)", woke, err)
	}
	worker, ok, err := store.ClaimNextCodeSession(ctx, claimTestInput("after"))
	if err != nil || !ok || worker.CodeSessionExternalID != id {
		t.Fatalf("接手时授权交接未完成: ok=%v err=%v", ok, err)
	}
	var pending bool
	if err := database.QueryRowContext(ctx, `select worker_external_metadata ? 'managed_agent_tool_permission_request:grant' from code_sessions where external_id=$1`, id).Scan(&pending); err != nil || pending {
		t.Fatalf("交接后仍有待授权请求 %v, %v", pending, err)
	}
}

func TestCodeSessionClaimsPostgresMetadataPreservesClaimBudget(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	id := seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status = 'requires_action'`)
	reapClaimableTest(t, ctx, store)
	input := claimTestInput("replacement")
	input.MaxAttempts = 5
	for attempt := 1; attempt <= input.MaxAttempts; attempt++ {
		claim, found, err := store.ClaimNextCodeSession(ctx, input)
		if err != nil || !found || claim.Exhausted {
			t.Fatalf("attempt %d: found=%t exhausted=%t err=%v", attempt, found, claim.Exhausted, err)
		}
		if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
				t.Fatal(err)
			}
		}
		updated, err := store.UpdateCodeSessionWorkerState(ctx, id, UpdateCodeSessionWorkerStateInput{
			WorkerEpoch: claim.WorkerEpoch, ExternalMetadataSet: true, ExternalMetadata: []byte(`{"task_summary":null,"pending_action":null}`),
		})
		if err != nil || updated.WorkerStatus != "requires_action" {
			t.Fatalf("metadata changed worker state: status=%q err=%v", updated.WorkerStatus, err)
		}
		var attempts int
		var requested bool
		if err := database.QueryRowContext(ctx, `SELECT worker_claim_attempts, worker_claim_requested_at IS NOT NULL FROM code_sessions WHERE external_id = $1`, id).Scan(&attempts, &requested); err != nil {
			t.Fatal(err)
		}
		if attempts != attempt || requested != (attempt == 1) {
			t.Errorf("metadata on attempt %d: attempts=%d requested=%t", attempt, attempts, requested)
		}
		if err := store.ReleaseCodeSessionClaim(ctx, id, input.WorkerID, claim.WorkerEpoch, CodeSessionClaimReleaseRetry); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_claim_expires_at = now() - interval '1 second' WHERE external_id = $1`, id)
	}
	if hold, found, err := store.ClaimNextCodeSession(ctx, input); err != nil || !found || !hold.Exhausted {
		t.Fatalf("expected exhaustion after five failures: found=%t exhausted=%t err=%v", found, hold.Exhausted, err)
	}
}

func TestCodeSessionClaimsPostgresOrphanAction(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	id := seedClaimCodeSession(t, ctx, database, 1, "claim", "idle")
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	primaryUUID := "53000000-0000-0000-0002-000000000001"
	primaryID := "sthr_orphan_primary"
	execClaimTest(t, ctx, database, `
		insert into session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
		values ($1, $2, $3, $4, $5, 'sesn_claim_1', '{}', 'idle')`,
		primaryUUID, primaryID, claimTestOrganization, claimTestWorkspace, sessionUUID,
	)

	execClaimTest(t, ctx, database, `update code_sessions set worker_status = 'requires_action', worker_external_metadata = '{"managed_agent_tool_permission_request":{"public_event_id":"sevt_1","request_id":"req_1","provider_tool_use_id":"call_1"}}' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-legacy")); err != nil || found {
		t.Fatalf("legacy pending key must stay dormant: found=%t err=%v", found, err)
	}

	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata = '{"managed_agent_tool_permission_request:sevt_1":{"public_event_id":"sevt_1","request_id":"req_1","provider_tool_use_id":"call_1"}}' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-keyed")); err != nil || found {
		t.Fatalf("keyed pending key must stay dormant: found=%t err=%v", found, err)
	}

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000009', 'sevt_1', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'agent.custom_tool_use', '{"name":"AskUserQuestion"}'::jsonb
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)

	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata = '{"managed_agent_tool_permission_request:sevt_1":{"public_event_id":"sevt_1","event_type":"agent.custom_tool_use","request_id":"req_1","provider_tool_use_id":"call_1"}}' where external_id = $1`, id)
	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, tool_use_id
		) values (
			'53000000-0000-0000-0005-000000000008', 'sevt_wrong_kind_tool_result', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.tool_result', '{"content":[{"type":"text","text":"wrong kind"}]}'::jsonb, 'sevt_1'
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-wrong-kind")); err != nil || found {
		t.Fatalf("plain user.tool_result must not satisfy AskUserQuestion: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_wrong_kind_tool_result'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, tool_use_id
		) values (
			'53000000-0000-0000-0005-000000000010', 'sevt_saved_ans_1', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.custom_tool_result', '{"content":[{"type":"text","text":"ok"}]}'::jsonb, 'sevt_1'
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)
	if _, err := NewCodeSessionClaimMapper(store.mapperDB).RequestIfClaimTransport(ctx, claimTestOrganization, claimTestWorkspace, id); err != nil {
		t.Fatal(err)
	}
	firstTakeover, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-post-commit-1"))
	if err != nil || !found || firstTakeover.Exhausted {
		t.Fatalf("first takeover after saved answer = %+v found=%t err=%v", firstTakeover, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, firstTakeover.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_lease_expires_at = now() - interval '1 minute' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	secondTakeover, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-post-register-crash"))
	if err != nil || !found || secondTakeover.Exhausted || secondTakeover.WorkerEpoch != firstTakeover.WorkerEpoch+1 {
		t.Fatalf("second takeover after RegisterWorker crash while pending key present = %+v found=%t err=%v", secondTakeover, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, secondTakeover.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-post-register-crash", secondTakeover.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_saved_ans_1'`)

	childUUID := "53000000-0000-0000-0002-000000000002"
	childID := "sthr_orphan_child"
	execClaimTest(t, ctx, database, `
		insert into session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, parent_thread_uuid, agent_snapshot, status)
		values ($1, $2, $3, $4, $5, 'sesn_claim_1', $6, '{}', 'idle')`,
		childUUID, childID, claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID,
	)
	childHistoryID := maevents.ToolUseEventID(id, "child_call_1", childID)
	childPublicID := "sevt_child_primary_copy_1"
	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000020', $6, $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'agent.tool_use', jsonb_build_object('session_thread_id', $7::text, 'original_event_id', $8::text)
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID, childPublicID, childID, childHistoryID,
	)
	execClaimTest(t, ctx, database, `
		update code_sessions set worker_external_metadata = jsonb_build_object(
			'managed_agent_tool_permission_request:' || $2::text,
			jsonb_build_object('public_event_id', $2::text, 'event_type', 'agent.tool_use', 'request_id', 'req_child', 'provider_tool_use_id', 'child_call_1', 'session_thread_id', $3::text)
		) where external_id = $1`,
		id, childPublicID, childID,
	)
	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000021', 'sevt_primary_only_intr', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.interrupt', jsonb_build_object('session_thread_id', $5::text)
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-primary-intr-vs-child")); err != nil || found {
		t.Fatalf("primary-only interrupt must not satisfy unanswered child request: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_primary_only_intr'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, tool_use_id
		) values (
			'53000000-0000-0000-0005-000000000022', 'sevt_child_hist_confirm', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.tool_confirmation', '{"result":"allow"}'::jsonb, $6
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, childUUID, childID, childHistoryID,
	)
	reapClaimableTest(t, ctx, store)
	childClaim1, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-child-hist-1"))
	if err != nil || !found || childClaim1.Exhausted {
		t.Fatalf("child history ID reply must wake session: %+v found=%t err=%v", childClaim1, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, childClaim1.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_lease_expires_at = now() - interval '1 minute' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	childClaim2, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-child-hist-2"))
	if err != nil || !found || childClaim2.Exhausted || childClaim2.WorkerEpoch != childClaim1.WorkerEpoch+1 {
		t.Fatalf("second takeover after child RegisterWorker crash = %+v found=%t err=%v", childClaim2, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, childClaim2.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-child-hist-2", childClaim2.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_child_hist_confirm'`)

	childBUUID := "53000000-0000-0000-0002-000000000003"
	childBID := "sthr_orphan_child_b"
	execClaimTest(t, ctx, database, `
		insert into session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, parent_thread_uuid, agent_snapshot, status)
		values ($1, $2, $3, $4, $5, 'sesn_claim_1', $6, '{}', 'idle')`,
		childBUUID, childBID, claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID,
	)
	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, tool_use_id
		) values (
			'53000000-0000-0000-0005-000000000024', 'sevt_wrong_child_b_reply', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.tool_result', jsonb_build_object('session_thread_id', $5::text, 'content', jsonb_build_array(jsonb_build_object('type', 'text', 'text', 'wrong child'))), $6
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, childBUUID, childBID, childHistoryID,
	)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-wrong-child-b")); err != nil || found {
		t.Fatalf("reply attributed to child B must not satisfy child A pending tool: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_wrong_child_b_reply'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, tool_use_id
		) values (
			'53000000-0000-0000-0005-000000000025', 'sevt_omitted_thread_reply', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.tool_result', '{"content":[{"type":"text","text":"omitted thread"}]}'::jsonb, $6
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID, childHistoryID,
	)
	reapClaimableTest(t, ctx, store)
	omittedClaim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-omitted-thread"))
	if err != nil || !found || omittedClaim.Exhausted {
		t.Fatalf("omitted-thread reply must satisfy child A pending tool: %+v found=%t err=%v", omittedClaim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, omittedClaim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-omitted-thread", omittedClaim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_omitted_thread_reply'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000023', 'sevt_child_only_intr', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.interrupt', jsonb_build_object('session_thread_id', $5::text)
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, childUUID, childID,
	)
	reapClaimableTest(t, ctx, store)
	childIntrClaim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-child-intr"))
	if err != nil || !found || childIntrClaim.Exhausted {
		t.Fatalf("child-only interrupt must satisfy child request: %+v found=%t err=%v", childIntrClaim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, childIntrClaim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-child-intr", childIntrClaim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)

	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata = '{"managed_agent_tool_permission_request:sevt_1":{"public_event_id":"sevt_1","event_type":"agent.custom_tool_use","request_id":"req_1","provider_tool_use_id":"call_1"}}' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-child-intr-vs-primary")); err != nil || found {
		t.Fatalf("child-only interrupt must not satisfy unanswered primary request: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_child_only_intr'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000026', 'sevt_offloaded_child_intr_summary', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.interrupt', jsonb_build_object('type', 'user.interrupt', 'size', 40000, 'preview', '...', 'session_thread_id', $5::text)
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, childUUID, childID,
	)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-offloaded-child-intr-summary")); err != nil || found {
		t.Fatalf("offloaded >32 KiB child-only interrupt summary must not wake unanswered primary: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_offloaded_child_intr_summary'`)

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000027', 'sevt_legacy_offloaded_child_intr', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'user.interrupt', jsonb_build_object('type', 'user.interrupt', 'size', 40000, 'preview', '...')
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, childUUID, childID,
	)
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-legacy-offloaded-child-intr")); err != nil || found {
		t.Fatalf("legacy offloaded child-only interrupt (column fallback) must not wake unanswered primary: found=%t err=%v", found, err)
	}
	execClaimTest(t, ctx, database, `delete from session_events where external_id = 'sevt_legacy_offloaded_child_intr'`)

	trace1 := "00-11111111111111111111111111111111-1111111111111111-01"
	trace2 := "00-22222222222222222222222222222222-2222222222222222-01"
	if _, err := NewCodeSessionClaimMapper(store.mapperDB).RequestIfClaimTransport(ctx, claimTestOrganization, claimTestWorkspace, id); err != nil {
		t.Fatal(err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, trace1); err != nil {
		t.Fatal(err)
	}
	turn1Claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-trace-1"))
	if err != nil || !found || turn1Claim.TraceParent != trace1 {
		t.Fatalf("turn 1 claim trace = %q want %q err=%v", turn1Claim.TraceParent, trace1, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, turn1Claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-trace-1", turn1Claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCodeSessionClaimMapper(store.mapperDB).RequestIfClaimTransport(ctx, claimTestOrganization, claimTestWorkspace, id); err != nil {
		t.Fatal(err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, trace2); err != nil {
		t.Fatal(err)
	}
	turn2Claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-trace-2"))
	if err != nil || !found || turn2Claim.TraceParent != trace2 {
		t.Fatalf("turn 2 claim trace = %q want %q err=%v", turn2Claim.TraceParent, trace2, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, turn2Claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-trace-2", turn2Claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)

	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata = '{"managed_agent_tool_permission_request":{"public_event_id":"sevt_1","request_id":"req_1","provider_tool_use_id":"call_1"},"managed_agent_tool_permission_request:sevt_1":null}' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	shadowed, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-shadowed"))
	if err != nil || !found || shadowed.Exhausted || shadowed.CodeSessionExternalID != id {
		t.Fatalf("legacy key shadowed by invalid keyed entry must be claimable: %+v found=%t err=%v", shadowed, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, shadowed.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-shadowed", shadowed.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `update code_sessions set worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)

	execClaimTest(t, ctx, database, `update code_sessions set worker_external_metadata = '{"pending_action":{"request_id":"req_1"},"managed_agent_tool_permission_request:wrong":{"public_event_id":"sevt_1","request_id":"req_1","provider_tool_use_id":"call_1"}}' where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	claim, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-orphan"))
	if err != nil || !found || claim.Exhausted || claim.CodeSessionExternalID != id {
		t.Fatalf("orphan requires_action claim = %+v found=%t err=%v", claim, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, claim.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-leased")); err != nil || found {
		t.Fatalf("active lease must exclude orphan claim: found=%t err=%v", found, err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-orphan", claim.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}
	reapClaimableTest(t, ctx, store)
	if _, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-cooldown")); err != nil || found {
		t.Fatalf("no-progress orphan release must enter cooldown: found=%t err=%v", found, err)
	}
	if err := store.RequestCodeSessionWorker(ctx, claimTestOrganization, claimTestWorkspace, id, claimTestTraceParent); err != nil {
		t.Fatal(err)
	}
	woken, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-woken"))
	if err != nil || !found || woken.Exhausted || woken.TraceParent != claimTestTraceParent {
		t.Fatalf("fresh request must bypass no-progress requires_action cooldown: %+v found=%t err=%v", woken, found, err)
	}
	if _, _, err := store.RegisterCodeSessionWorkerAtEpoch(ctx, id, woken.WorkerEpoch, CodeSessionWorkerBinding{}, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseCodeSessionClaim(ctx, id, "worker-woken", woken.WorkerEpoch, CodeSessionClaimReleaseIdle); err != nil {
		t.Fatal(err)
	}

	execClaimTest(t, ctx, database, `update code_sessions set worker_status = 'running', worker_claim_expires_at = now() - interval '1 second', worker_claim_attempts = 0 where external_id = $1`, id)
	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		) values (
			'53000000-0000-0000-0005-000000000001', 'sevt_split_req', $1, $2, $3, 'sesn_claim_1',
			$4, $5, 'session.thread_status_idle',
			jsonb_build_object('session_thread_id', $5::text, 'stop_reason', jsonb_build_object('type', 'requires_action'))
		)`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)
	reapClaimableTest(t, ctx, store)
	split, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-split"))
	if err != nil || !found || split.Exhausted {
		t.Fatalf("split-running orphan claim = %+v found=%t err=%v", split, found, err)
	}

	execClaimTest(t, ctx, database, `update code_sessions set worker_status = 'requires_action', worker_lease_expires_at = null, worker_claim_expires_at = null, worker_claim_requested_at = null, worker_claim_attempts = 3 where external_id = $1`, id)
	reapClaimableTest(t, ctx, store)
	hold, found, err := store.ClaimNextCodeSession(ctx, claimTestInput("worker-exhaust"))
	if err != nil || !found || !hold.Exhausted {
		t.Fatalf("exhausted orphan claim = %+v found=%t err=%v", hold, found, err)
	}

	execClaimTest(t, ctx, database, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload
		)
		select gen_random_uuid(), 'sevt_filler_' || g, $1, $2, $3, 'sesn_claim_1', $4, $5, 'agent.message', '{}'::jsonb
		from generate_series(1, 2000) g`,
		claimTestOrganization, claimTestWorkspace, sessionUUID, primaryUUID, primaryID,
	)
	execClaimTest(t, ctx, database, `ANALYZE session_events`)
	bound := buildCodeSessionClaimMapperRequeueRecoverable(yourbatis.DialectPostgres, 10, 100)
	args := make([]any, len(bound.Args))
	for i, arg := range bound.Args {
		args[i] = arg.Value
	}
	rows, err := database.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+bound.SQL, args...)
	if err != nil {
		t.Fatalf("explain RequeueRecoverable: %v", err)
	}
	defer rows.Close()
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(planLines, "\n")
	t.Logf("RequeueRecoverable EXPLAIN:\n%s", plan)
	for _, wantIdx := range []string{"session_events_control_reply_lookup_idx", "session_events_interrupt_lookup_idx", "session_activity_status_idx"} {
		if !strings.Contains(plan, wantIdx) {
			t.Fatalf("expected index %s in RequeueRecoverable EXPLAIN:\n%s", wantIdx, plan)
		}
	}
}
