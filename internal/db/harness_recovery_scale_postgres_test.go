//go:build integration

package db

import (
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func explainTokenRecovery(t *testing.T, database *sql.DB, phase string, bound yourbatis.BoundSQL) {
	t.Helper()
	ctx := t.Context()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	args := make([]any, len(bound.Args))
	for i, arg := range bound.Args {
		args[i] = arg.Value
	}
	rows, err := tx.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF) "+bound.SQL, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Logf("plan=%s %s", phase, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessRecoveryScalePostgres(t *testing.T) {
	if os.Getenv("HARNESS_RECOVERY_SCALE") != "1" {
		t.Skip("opt-in recovery scale")
	}
	for _, size := range []int{10000, 100000} {
		for _, clients := range []int{1, 2} {
			t.Run(strconv.Itoa(size)+"/"+strconv.Itoa(clients), func(t *testing.T) {
				ctx, database, store := mixedTokenStore(t)
				var hot []tokenLoad
				for i := range clients {
					r := mixedTokenSession(t, database, store, i+1)
					for remaining := size / clients; remaining > 0; remaining -= 500 {
						r.addBacklog(min(remaining, 500))
					}
					hot = append(hot, r)
				}
				var cold []tokenLoad
				for i := 3; i <= 6; i++ {
					r := mixedTokenSession(t, database, store, i)
					r.addBacklog(1)
					cold = append(cold, r)
				}
				d := yourbatis.DialectPostgres
				execClaimTest(t, ctx, database, `ANALYZE harness_llm_attempts`)
				explainTokenRecovery(t, database, "fresh", buildHarnessLLMMapperListRecovery(d, nil, 64, false))
				execClaimTest(t, ctx, database, `ANALYZE sessions`)
				execClaimTest(t, ctx, database, `ANALYZE harness_thread_state`)
				explainTokenRecovery(t, database, "list", buildHarnessLLMMapperListRecovery(d, nil, 64, false))
				for _, r := range append(hot, cold[0]) {
					ref := r.initial.Ref
					explainTokenRecovery(t, database, r.claim.CodeSession.SessionExternalID, buildHarnessLLMMapperLockRecovery(d, ref.WorkspaceUUID, ref.SessionUUID, 4, true))
				}
				if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 4*clients+4 {
					t.Fatalf("initial sweep: n=%d err=%v", result.Settled, err)
				}
				var samples []time.Duration
				var elapsed time.Duration
				const rounds = 100
				for i := range rounds {
					for _, r := range hot {
						r.addBacklog(4)
					}
					cold[i%len(cold)].addBacklog(1)
					start := time.Now()
					sweep, err := store.RecoverHarnessUsage(ctx, 64)
					n := sweep.Settled
					duration := time.Since(start)
					if err != nil || n != 4*clients+1 {
						t.Fatalf("round=%d n=%d err=%v", i, n, err)
					}
					elapsed += duration
					samples = append(samples, duration)
				}
				logLedgerSamples(t, size, "sweep", clients, samples)
				t.Logf("scale=%d clients=%d rounds=%d rows_per_s=%.2f", size, clients, rounds, float64((4*clients+1)*rounds)/elapsed.Seconds())
				for _, r := range cold {
					r.checkMixed(1 + rounds/len(cold))
				}
				for _, r := range hot {
					var pending, records, cents int
					if err := database.QueryRowContext(ctx, `SELECT count(*),sum(model_cents),(SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL) FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, r.initial.Ref.SessionUUID).Scan(&records, &cents, &pending); err != nil || pending != size/clients-4 || records != 4*(rounds+1) || cents != records {
						t.Fatalf("hot records=%d cents=%d pending=%d err=%v", records, cents, pending, err)
					}
				}
			})
		}
	}
}

func TestHarnessRecoveryChurnPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	second := mixedTokenSession(t, database, store, 2)
	third := mixedTokenSession(t, database, store, 3)
	const cycles = 12
	hot.addBacklog(cycles)
	for cycle := range cycles {
		second.addBacklog(1)
		third.addBacklog(1)
		for slot := range 3 {
			if result, err := store.RecoverHarnessUsage(ctx, 1); err != nil || result.Settled != 1 {
				t.Fatalf("cycle=%d slot=%d n=%d err=%v", cycle, slot, result.Settled, err)
			}
			if slot == 1 {
				second.checkMixed(cycle + 1)
			}
		}
		third.checkMixed(cycle + 1)
	}
	hot.checkMixed(cycles)
}

func TestHarnessRecoveryIndexPostgres(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	check := func(ordered bool) {
		t.Helper()
		var current, legacy int
		err := database.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE c.relname='harness_token_recovery_order'),
			count(*) FILTER (WHERE c.relname IN ('harness_token_recovery_due','harness_token_recovery_session'))
			FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
			WHERE i.indrelid='harness_llm_attempts'::regclass AND i.indisvalid AND i.indpred IS NOT NULL`).Scan(&current, &legacy)
		if err != nil || (ordered && (current != 1 || legacy != 0)) || (!ordered && (current != 0 || legacy != 2)) {
			t.Fatalf("ordered=%t current=%d legacy=%d err=%v", ordered, current, legacy, err)
		}
	}
	if _, err := provider.UpTo(ctx, 218); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := provider.Down(ctx); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := provider.UpTo(ctx, 218); err != nil {
		t.Fatal(err)
	}
	check(true)
}
