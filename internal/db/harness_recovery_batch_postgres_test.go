//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type recoveryTiming struct {
	list, queue, begin, lock, work, commit, held, total time.Duration
}

func (r tokenLoad) measureRecovery(ctx context.Context, batch int) (sample recoveryTiming, err error) {
	start := time.Now()
	candidates, err := NewHarnessLLMMapper(r.store.mapperDB).ListRecovery(ctx, nil, 64, false)
	if err != nil {
		return sample, err
	}
	if len(candidates) != 1 || candidates[0].SessionUUID != r.initial.Ref.SessionUUID {
		return sample, fmt.Errorf("unexpected recovery candidates: %d", len(candidates))
	}
	key := tokenSessionKey{WorkspaceUUID: candidates[0].WorkspaceUUID, SessionID: candidates[0].SessionID}
	listed := time.Now()
	release, err := r.store.tokenQueue.enter(ctx, key)
	if err != nil {
		return sample, err
	}
	defer release()
	entered := time.Now()
	tx, err := r.store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		return sample, err
	}
	defer func() { _ = tx.Rollback() }()
	began := time.Now()
	row, found, err := NewHarnessLLMMapper(tx).TryLockTokenSession(ctx, key.WorkspaceUUID, key.SessionID)
	if err != nil {
		return sample, err
	}
	if !found {
		return sample, ErrNotFound
	}
	locked := time.Now()
	count, err := recoverHarnessUsageTx(ctx, tx, row.session(key.WorkspaceUUID, key.SessionID), batch)
	if err != nil {
		return sample, err
	}
	if count != batch {
		return sample, fmt.Errorf("recovered %d want %d", count, batch)
	}
	ready := time.Now()
	if err := tx.Commit(); err != nil {
		return sample, err
	}
	end := time.Now()
	return recoveryTiming{list: listed.Sub(start), queue: entered.Sub(listed), begin: began.Sub(entered), lock: locked.Sub(began),
		work: ready.Sub(locked), commit: end.Sub(ready), held: end.Sub(locked), total: end.Sub(start)}, nil
}

func (r tokenLoad) measureForeground(batch int) (int, int) {
	t := r.t
	t.Helper()
	const requests = 400
	const clients = 4
	samples := make([]tokenTiming, requests)
	start := make(chan struct{})
	stop := make(chan struct{})
	var ready, done, sweep sync.WaitGroup
	var costs []recoveryTiming
	var sweepErr error
	if batch > 0 {
		ready.Add(1)
		sweep.Go(func() {
			ready.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				s, err := r.measureRecovery(t.Context(), batch)
				if err != nil {
					sweepErr = err
					return
				}
				costs = append(costs, s)
			}
		})
	}
	for i := range clients {
		ready.Add(1)
		done.Go(func() {
			ready.Done()
			<-start
			for j := i; j < requests; j += clients {
				samples[j] = r.request(t.Context())
			}
		})
	}
	ready.Wait()
	before := time.Now()
	close(start)
	done.Wait()
	elapsed := time.Since(before)
	close(stop)
	sweep.Wait()
	if sweepErr != nil {
		t.Fatal(sweepErr)
	}
	var total, checkout []time.Duration
	for _, s := range samples {
		if s.err != nil {
			t.Fatal(s.err)
		}
		total = append(total, s.total)
		checkout = append(checkout, s.checkout)
	}
	recovered := batch * len(costs)
	if batch > 0 {
		if len(costs) < 2 {
			t.Fatal("insufficient recovery overlap")
		}
		logRecoveryTiming(t, batch, "mixed", costs[:len(costs)-1])
	}
	logLedgerSamples(t, 100000, "foreground", clients, total)
	logLedgerSamples(t, 100000, "checkout", clients, checkout)
	t.Logf("batch=%d clients=%d requests=%d foreground_rps=%.2f overlap_rows_per_s=%.2f", batch, clients, requests, requests/elapsed.Seconds(), float64(max(0, recovered-batch))/elapsed.Seconds())
	return recovered, requests
}

func logRecoveryTiming(t *testing.T, batch int, mode string, samples []recoveryTiming) {
	t.Helper()
	var elapsed time.Duration
	phases := []string{"list", "queue", "begin", "lock", "work", "commit", "held", "total"}
	values := make([][]time.Duration, len(phases))
	for _, s := range samples {
		elapsed += s.total
		for i, v := range []time.Duration{s.list, s.queue, s.begin, s.lock, s.work, s.commit, s.held, s.total} {
			values[i] = append(values[i], v)
		}
	}
	t.Logf("batch=%d mode=%s sweeps=%d rows_per_s=%.2f", batch, mode, len(samples), float64(batch*len(samples))/elapsed.Seconds())
	for i, phase := range phases {
		logLedgerSamples(t, 100000, mode+"_"+phase, 1, values[i])
	}
}

func TestHarnessBatchRollbackPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	r.seedBacklog(5)
	id := r.initial.Ref.SessionUUID
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET token_usage='{"input_tokens":"bad"}'
		WHERE uuid=(SELECT uuid FROM harness_llm_attempts WHERE session_uuid=$1 ORDER BY settlement_due,uuid OFFSET 2 LIMIT 1)`, id)
	if _, err := r.limit(5); err != nil {
		t.Fatal(err)
	}
	if err := store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		session, err := r.lock(ctx, tx)
		if err != nil {
			return err
		}
		return recoverAndCheckBudget(ctx, tx, session)
	}); !errors.Is(err, errTokenEvidence) {
		t.Fatalf("foreground error=%v", err)
	}
	var due, charged, pending int
	err := database.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM usage_records WHERE session_uuid=$1),
		(SELECT attempts FROM harness_pending_costs WHERE session_uuid=$1)
		FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL`, id).Scan(&due, &charged, &pending)
	if err != nil || due != 5 || pending != 5 || charged != 0 {
		t.Fatalf("due=%d pending=%d charged=%d err=%v", due, pending, charged, err)
	}
	for _, want := range []int{3, 1, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Deferred != 1 || !errors.Is(result.DeferredError, errTokenEvidence) || result.Settled != want {
			t.Fatalf("isolated count=%d want=%d err=%v", result.Settled, want, err)
		}
	}
	costs, err := NewHarnessLLMMapper(store.mapperDB).LockCosts(ctx, r.initial.Ref.WorkspaceUUID, id)
	if err != nil || costs.Count != 1 || costs.Amount == "" {
		t.Fatalf("pending costs=%+v err=%v", costs, err)
	}
	if err := store.CheckHarnessModelRetry(ctx, r.initial, r.claim.CodeSession); !errors.Is(err, errTokenEvidence) {
		t.Fatalf("retry budget err=%v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET token_usage='{"input_tokens":1000,"output_tokens":0}' WHERE session_uuid=$1 AND token_usage->>'input_tokens'='bad'`, id)
	for _, want := range []int{1, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != want {
			t.Fatalf("retry count=%d want=%d err=%v", result.Settled, want, err)
		}
	}
	r.checkMixed(5)
}

func TestHarnessRecoveryBatchPostgres(t *testing.T) {
	if os.Getenv("HARNESS_RECOVERY_BATCH") != "1" {
		t.Skip("opt-in recovery batch load")
	}
	order := []int{0, 2, 4, 8, 16}
	if os.Getenv("HARNESS_BATCH_REVERSE") == "1" {
		slices.Reverse(order)
	}
	for _, batch := range order {
		t.Run(strconv.Itoa(batch), func(t *testing.T) {
			ctx, database, store := mixedTokenStore(t)
			r := mixedTokenSession(t, database, store, 1)
			for range 200 {
				r.addBacklog(500)
			}
			execClaimTest(t, ctx, database, `ANALYZE harness_llm_attempts`)
			execClaimTest(t, ctx, database, `ANALYZE sessions`)
			execClaimTest(t, ctx, database, `ANALYZE harness_thread_state`)
			const warmRows = 128
			const measuredRows = 2048
			idleBatch := batch
			if idleBatch == 0 {
				idleBatch = tokenRecoveryBatch
			}
			var samples []recoveryTiming
			for i := 0; i < warmRows+measuredRows; i += idleBatch {
				s, err := r.measureRecovery(ctx, idleBatch)
				if err != nil {
					t.Fatal(err)
				}
				if i >= warmRows {
					samples = append(samples, s)
				}
			}
			if batch > 0 {
				logRecoveryTiming(t, batch, "idle", samples)
			}
			r.addBacklog(warmRows + measuredRows)
			execClaimTest(t, ctx, database, `ANALYZE session_events`)
			execClaimTest(t, ctx, database, `ANALYZE usage_records`)
			recovered, requests := r.measureForeground(batch)
			written := warmRows + measuredRows + recovered + requests
			var records, cents, tokens, pending int
			err := database.QueryRowContext(ctx, `SELECT count(*),sum(model_cents),sum(input_tokens),
				(SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL)
				FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, r.initial.Ref.SessionUUID).Scan(&records, &cents, &tokens, &pending)
			if err != nil || records != written || cents != written || tokens != written*1000 || pending != 100000-recovered {
				t.Fatalf("written=%d records=%d cents=%d tokens=%d pending=%d err=%v", written, records, cents, tokens, pending, err)
			}
		})
	}
}

func TestHarnessBatchConstraintPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	r.seedBacklog(4)
	id := r.initial.Ref.SessionUUID
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET model='rejected'
		WHERE uuid=(SELECT uuid FROM harness_llm_attempts WHERE session_uuid=$1 ORDER BY settlement_due,uuid OFFSET 2 LIMIT 1)`, id)
	execClaimTest(t, ctx, database, `ALTER TABLE usage_records ADD CONSTRAINT refuse_one CHECK (model <> 'rejected')`)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Deferred != 1 || !errors.Is(result.DeferredError, errTokenEvidence) || result.Settled != 3 {
		t.Fatalf("isolated=%d err=%v", result.Settled, err)
	}
	execClaimTest(t, ctx, database, `ALTER TABLE usage_records DROP CONSTRAINT refuse_one`)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 1 {
		t.Fatalf("repaired=%d err=%v", result.Settled, err)
	}
	r.checkMixed(4)
	checkTokenSequences(t, database, id, 4)
}

func TestHarnessBatchRotationPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	r.seedBacklog(4)
	id := r.initial.Ref.SessionUUID
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET token_usage='{"input_tokens":1000,"output_tokens":0,"cache_creation":null}' WHERE session_uuid=$1`, id)
	r.addBacklog(4)
	for _, want := range []int{0, 4} {
		sweep, err := store.RecoverHarnessUsage(ctx, 64)
		n := sweep.Settled
		if err != nil || n != want || sweep.Deferred != 4-want || (want == 0 && !errors.Is(sweep.DeferredError, errTokenEvidence)) {
			t.Fatalf("rotation count=%d want=%d err=%v", n, want, err)
		}
	}
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET token_usage='{"input_tokens":1000,"output_tokens":0}' WHERE session_uuid=$1 AND settlement_due IS NOT NULL`, id)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 4 {
		t.Fatalf("repaired=%d err=%v", result.Settled, err)
	}
	r.checkMixed(8)
	checkTokenSequences(t, database, id, 8)
}

func TestHarnessBatchWritesPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	id := r.initial.Ref.SessionUUID
	r.seedBacklog(4)
	execClaimTest(t, ctx, database, `CREATE TABLE recovery_updates (flag boolean)`)
	execClaimTest(t, ctx, database, `CREATE FUNCTION count_recovery_updates() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN INSERT INTO recovery_updates VALUES(true); RETURN NEW; END; $$`)
	execClaimTest(t, ctx, database, `CREATE TRIGGER recovery_count AFTER UPDATE OF usage ON sessions FOR EACH ROW EXECUTE FUNCTION count_recovery_updates()`)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 4 {
		t.Fatalf("count=%d err=%v", result.Settled, err)
	}
	var updates, sessionTokens, threadTokens int
	if err := database.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM recovery_updates),s.usage->>'input_tokens',t.usage->>'input_tokens'
		FROM sessions s JOIN session_threads t ON t.session_uuid=s.uuid WHERE s.uuid=$1 AND t.parent_thread_uuid IS NULL`, id).Scan(&updates, &sessionTokens, &threadTokens); err != nil || updates != 1 || sessionTokens != 4000 || threadTokens != 4000 {
		t.Fatalf("updates=%d session=%d thread=%d err=%v", updates, sessionTokens, threadTokens, err)
	}
	r.checkMixed(4)
	checkTokenSequences(t, database, id, 4)
}

func checkTokenSequences(t *testing.T, database *sql.DB, id string, want int) {
	t.Helper()
	var records, seq, span int
	err := database.QueryRowContext(t.Context(), `SELECT count(*),count(DISTINCT e.thread_seq),max(e.thread_seq)-min(e.thread_seq)+1
		FROM session_events e JOIN harness_llm_attempts a ON a.session_uuid=e.session_uuid AND a.settlement_event_id=e.external_id
		WHERE e.session_uuid=$1 AND e.event_type='span.model_request_end' AND e.thread_seq>0`, id).Scan(&records, &seq, &span)
	if err != nil || records != want || seq != want || span != want {
		t.Fatalf("records=%d seq=%d span=%d err=%v", records, seq, span, err)
	}
}

func TestHarnessBatchFatalPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	r.seedBacklog(4)
	execClaimTest(t, ctx, database, `CREATE FUNCTION fail_recovery_write() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'retry transaction' USING ERRCODE='40001'; END; $$`)
	execClaimTest(t, ctx, database, `CREATE TRIGGER fail_recovery BEFORE INSERT ON usage_records FOR EACH ROW EXECUTE FUNCTION fail_recovery_write()`)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err == nil || errors.Is(err, errTokenEvidence) || result.Settled != 0 {
		t.Fatalf("transaction failure=%d err=%v", result.Settled, err)
	}
	var due int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due=observed_at AND settlement_event_id IS NULL`, r.initial.Ref.SessionUUID).Scan(&due); err != nil || due != 4 {
		t.Fatalf("unchanged=%d err=%v", due, err)
	}
	execClaimTest(t, ctx, database, `DROP TRIGGER fail_recovery ON usage_records`)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 4 {
		t.Fatalf("retry=%d err=%v", result.Settled, err)
	}
	r.checkMixed(4)
}

func TestHarnessBatchConflictPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	r := mixedTokenSession(t, database, store, 1)
	id := r.initial.Ref.SessionUUID
	r.seedBacklog(1)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 1 {
		t.Fatalf("seed=%d err=%v", result.Settled, err)
	}
	r.seedBacklog(4)
	execClaimTest(t, ctx, database, `UPDATE harness_llm_attempts SET start_event_id=(
		SELECT start_event_id FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NULL LIMIT 1)
		WHERE uuid=(SELECT uuid FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL ORDER BY settlement_due,uuid LIMIT 1)`, id)
	for _, want := range []int{4, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != want {
			t.Fatalf("settled=%d want=%d err=%v", result.Settled, want, err)
		}
	}
	r.checkMixed(5)
	checkTokenSequences(t, database, id, 5)
}
