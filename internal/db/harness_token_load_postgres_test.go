//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type tokenLoad struct {
	*budgetHarnessReplay
	ledger bool
}

type tokenTiming struct {
	gate, write, settle, gateLock, endLock, locked, total time.Duration
	checkout                                              time.Duration
	err                                                   error
}

func TestHarnessRecoveryLimitsPostgres(t *testing.T) {
	for _, mode := range []string{"start", "retry", "headroom"} {
		t.Run(mode, func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
			const backlog = 13
			limit := int64(backlog)
			if mode == "headroom" {
				limit++
			}
			if _, err := r.limit(limit); err != nil {
				t.Fatal(err)
			}
			start := func() error {
				_, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{r.event("span.model_request_start", `{"model":"priced"}`)}, nil)
				return err
			}
			if mode == "retry" {
				if err := start(); err != nil {
					t.Fatal(err)
				}
			}
			r.seedBacklog(backlog)
			for _, bound := range []int{1, 64} {
				if result, err := store.RecoverHarnessUsage(ctx, bound); err != nil || result.Settled != min(tokenRecoveryBatch, bound) {
					t.Fatalf("limit=%d n=%d err=%v", bound, result.Settled, err)
				}
			}
			if mode == "headroom" {
				if err := start(); err != nil {
					t.Fatal(err)
				}
				pending, err := NewHarnessLLMMapper(store.mapperDB).LockCosts(ctx, c.Lease.Ref.WorkspaceUUID, c.Lease.Ref.SessionUUID)
				if err != nil || pending.Count != backlog-1-tokenRecoveryBatch {
					t.Fatalf("foreground drained backlog: %+v %v", pending, err)
				}
				for pending.Count > 0 {
					sweep, err := store.RecoverHarnessUsage(ctx, 64)
					n := sweep.Settled
					if err != nil || n == 0 || n > tokenRecoveryBatch {
						t.Fatalf("drain %d: %v", n, err)
					}
					pending.Count -= int64(n)
				}
			} else {
				var err error
				if mode == "retry" {
					err = store.CheckHarnessModelRetry(ctx, c.Lease, c.CodeSession)
				} else {
					err = start()
				}
				if !errors.Is(err, ErrSessionBudgetReached) {
					t.Fatalf("cap admission: %v", err)
				}
			}
			var starts int
			if err := database.QueryRowContext(ctx, `SELECT count(*) FROM session_events WHERE session_uuid=$1 AND event_type='span.model_request_start'`, c.Lease.Ref.SessionUUID).Scan(&starts); err != nil {
				t.Fatal(err)
			}
			want := 1
			if mode == "start" {
				want = 0
			}
			totals, err := store.SumSessionUsageTotals(ctx, c.Lease.Ref.WorkspaceUUID, harnessControlSessionID)
			if err != nil || starts != want || totals.InputTokens != backlog*1000 || totals.ModelCostUSD != "0.130000" {
				t.Fatalf("starts=%d totals=%+v err=%v", starts, totals, err)
			}
			if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 0 {
				t.Fatalf("duplicate %d: %v", result.Settled, err)
			}
		})
	}
}

func tokenLoadSamples(t *testing.T) int {
	t.Helper()
	raw := os.Getenv("HARNESS_TOKEN_SAMPLES")
	if raw == "" {
		t.Skip("use just model-token-load")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 100 || n > 10000 {
		t.Fatal("HARNESS_TOKEN_SAMPLES must be 100..10000")
	}
	return n
}

func TestHarnessTokenLoadPostgres(t *testing.T) {
	n := tokenLoadSamples(t)
	for _, test := range []struct {
		name             string
		clients, backlog int
		ledger           bool
	}{
		{"legacy1", 1, 0, false}, {"ledger1", 1, 0, true}, {"legacy8", 8, 0, false}, {"ledger8", 8, 0, true}, {"backlog8", 8, 1024, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			database.SetMaxIdleConns(16)
			r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, test.ledger}
			if _, err := r.limit(10000000); err != nil {
				t.Fatal(err)
			}
			if err := store.RenewHarnessTurn(ctx, c.Lease, time.Now().Add(30*time.Minute)); err != nil {
				t.Fatal(err)
			}
			r.runLoad(16, test.clients, 0, false)
			r.runLoad(n, test.clients, test.backlog, true)
			total, err := store.SumSessionUsageTotals(ctx, c.Lease.Ref.WorkspaceUUID, harnessControlSessionID)
			want := int64(n + 16 + test.backlog)
			var records, cents, due int64
			if err != nil {
				t.Fatal(err)
			}
			if err = database.QueryRowContext(ctx, `SELECT count(*),sum(model_cents),(SELECT count(*) FROM harness_llm_attempts WHERE settlement_due IS NOT NULL) FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, c.Lease.Ref.SessionUUID).Scan(&records, &cents, &due); err != nil {
				t.Fatal(err)
			}
			if records != want || cents != want || due != 0 || total.InputTokens != 1000*want || total.ModelCostUSD != fmt.Sprintf("%.6f", float64(want)/100) {
				t.Fatalf("want=%d records=%d cents=%d due=%d totals=%+v", want, records, cents, due, total)
			}
		})
	}
}

func (r tokenLoad) seedBacklog(n int) {
	r.addBacklog(n)
	execClaimTest(r.t, r.t.Context(), r.database, `ANALYZE harness_llm_attempts`)
}

func (r tokenLoad) addBacklog(n int) {
	ref := r.initial.Ref
	execClaimTest(r.t, r.t.Context(), r.database, `INSERT INTO harness_llm_attempts(organization_uuid,workspace_uuid,session_uuid,thread_uuid,turn_uuid,worker_epoch,operation_uuid,start_event_id,model,price_snapshot,token_usage,token_state,state,pricing,cost_usd,input_tokens,output_tokens,observed_at,settlement_due,recoverable)
 SELECT $1,$2,$3,$4,gen_random_uuid(),1,gen_random_uuid(),'sevt_'||gen_random_uuid(),'priced','{"rates":{"input":"10","output":"0"}}','{"input_tokens":1000,"output_tokens":0}','settled','returned','confirmed',0.01,1000,0,now(),now(),true FROM generate_series(1,$5) i`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, ref.EffectiveThreadUUID(), n)
}

func (r tokenLoad) runLoad(n, clients, backlog int, report bool) {
	t := r.t
	samples := make([]tokenTiming, n)
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	for id := range clients {
		ready.Add(1)
		done.Go(func() {
			ready.Done()
			<-start
			for i := id; i < n; i += clients {
				samples[i] = r.request(t.Context())
			}
		})
	}
	ready.Wait()
	var recovery sync.WaitGroup
	var recovered, maxBatch int
	var drain time.Duration
	var drainErr error
	if backlog > 0 {
		r.seedBacklog(backlog)
		recovery.Go(func() {
			before := time.Now()
			for {
				sweep, err := r.store.RecoverHarnessUsage(t.Context(), 64)
				count := sweep.Settled
				if err != nil || count == 0 {
					drainErr = err
					break
				}
				maxBatch = max(maxBatch, count)
				recovered += count
				if recovered > backlog {
					drainErr = fmt.Errorf("unexpected recovery count %d", recovered)
					break
				}
			}
			drain = time.Since(before)
		})
		time.Sleep(5 * time.Millisecond)
	}
	before := time.Now()
	close(start)
	done.Wait()
	elapsed := time.Since(before)
	recovery.Wait()
	if drainErr != nil {
		t.Fatal(drainErr)
	}
	var gate, write, settle, gateLock, endLock, locked, total []time.Duration
	for _, s := range samples {
		if s.err != nil {
			t.Fatal(s.err)
		}
		gate = append(gate, s.gate)
		write = append(write, s.write)
		settle = append(settle, s.settle)
		gateLock = append(gateLock, s.gateLock)
		endLock = append(endLock, s.endLock)
		locked = append(locked, s.locked)
		total = append(total, s.total)
	}
	if !report {
		return
	}
	t.Logf("load clients=%d backlog=%d n=%d rps=%.2f elapsed_ms=%d sweep_rows=%d max_batch=%d drain_ms=%d", clients, backlog, n, float64(n)/elapsed.Seconds(), elapsed.Milliseconds(), recovered, maxBatch, drain.Milliseconds())
	for _, phase := range []struct {
		name   string
		values []time.Duration
	}{{"total", total}, {"gate", gate}, {"write", write}, {"settle", settle}, {"gate_lock", gateLock}, {"end_lock", endLock}, {"locked", locked}} {
		logLedgerSamples(t, backlog, phase.name, clients, phase.values)
	}
}

func (r tokenLoad) attempt() (HarnessLLMAttempt, SessionEvent) {
	ref := r.initial.Ref
	a := HarnessLLMAttempt{Recoverable: true, Ref: ref, UUID: uuid.NewString(), OperationUUID: uuid.NewString(), StartID: "sevt_" + uuid.NewString(), Epoch: r.initial.Epoch, Model: "priced", Price: &billing.ModelPrice{Rates: &billing.Rates{Input: new("10"), Output: new("0")}}}
	a.Ref.ThreadUUID = ref.EffectiveThreadUUID()
	payload := meteringPayload(-1, false)
	end := r.event("span.model_request_end", payload[:len(payload)-1]+fmt.Sprintf(`,"model_request_start_id":%q}`, a.StartID))
	end.ExternalID = a.StartID + "_end"
	end.UsageIncrement = &SessionUsageIncrement{InputTokens: new(int64(1000)), OutputTokens: new(int64(0))}
	return a, end
}

func (r tokenLoad) persist(ctx context.Context, a HarnessLLMAttempt) error {
	if err := r.store.ArmHarnessLLM(ctx, a); err != nil {
		return err
	}
	return r.store.ObserveHarnessLLM(ctx, a, HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(1000)), OutputTokens: new(int64(0))}})
}

func (r tokenLoad) lock(ctx context.Context, tx yourbatis.Executor) (Session, error) {
	if r.ledger {
		return lockTokenSession(ctx, tx, r.initial.Ref.WorkspaceUUID, r.claim.CodeSession.SessionExternalID)
	}
	return lockSessionForEvents(ctx, NewSessionMapper(tx), r.initial.Ref.WorkspaceUUID, r.claim.CodeSession.SessionExternalID)
}

func (r tokenLoad) request(ctx context.Context) (s tokenTiming) {
	a, end := r.attempt()
	key := tokenSessionKey{WorkspaceUUID: a.Ref.WorkspaceUUID, SessionID: r.claim.CodeSession.SessionExternalID}
	before := time.Now()
	s.err = r.store.modelTransaction(ctx, key, func(tx yourbatis.Executor) error {
		begin := time.Now()
		s.checkout = begin.Sub(before)
		session, err := r.lock(ctx, tx)
		s.gateLock = time.Since(begin)
		if err != nil {
			return err
		}
		if r.ledger {
			return recoverAndCheckBudget(ctx, tx, session)
		}
		return checkHarnessModelBudget(ctx, tx, session)
	})
	if s.err != nil {
		return
	}
	admitted := time.Now()
	s.gate = admitted.Sub(before)
	if r.ledger {
		if s.err = r.persist(ctx, a); s.err != nil {
			return
		}
	}
	written := time.Now()
	s.write = written.Sub(admitted)
	s.err = r.store.modelTransaction(ctx, key, func(tx yourbatis.Executor) error {
		begin := time.Now()
		session, err := r.lock(ctx, tx)
		s.endLock = time.Since(begin)
		held := time.Now()
		defer func() { s.locked = time.Since(held) }()
		if err != nil {
			return err
		}
		if r.ledger {
			end.ledgerAttemptUUID = a.UUID
		}
		_, err = insertSessionHistoryTx(ctx, tx, &session, []SessionEvent{end}, nil)
		return err
	})
	s.settle = time.Since(written)
	s.total = time.Since(before)
	return
}

func TestHarnessTokenCyclePostgres(t *testing.T) {
	n := tokenLoadSamples(t)
	for _, mode := range []string{"legacy", "ledger"} {
		t.Run(mode, func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, mode == "ledger"}
			if _, err := r.limit(10000000); err != nil {
				t.Fatal(err)
			}
			var cycles, settles []time.Duration
			var clock time.Time
			for i := -16; i < n; i++ {
				if i == 0 {
					clock = time.Now()
				}
				begin := time.Now()
				a, end := r.attempt()
				start := r.event("span.model_request_start", `{"model":"priced"}`)
				start.ExternalID = a.StartID
				if _, err := store.RecordHarnessModelEvents(ctx, r.initial, r.claim.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
					t.Fatal(err)
				}
				if r.ledger {
					if err := r.persist(ctx, a); err != nil {
						t.Fatal(err)
					}
					r.initial.LedgerAttemptUUID = a.UUID
				}
				settlement := meteringReplay{budgetHarnessReplay: *r.budgetHarnessReplay, firstEnd: end}
				before := time.Now()
				if err := settlement.settle(); err != nil {
					t.Fatal(err)
				}
				settled := time.Now()
				next, err := store.ClaimHarnessTurn(ctx, r.initial.Ref, HarnessTurnDelivery{}, uuid.NewString(), time.Now().Add(time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				r.initial, r.claim = next.Lease, next
				if i >= 0 {
					cycles = append(cycles, time.Since(begin))
					settles = append(settles, settled.Sub(before))
				}
			}
			elapsed := time.Since(clock)
			totals, err := store.SumSessionUsageTotals(ctx, c.Lease.Ref.WorkspaceUUID, harnessControlSessionID)
			if err != nil || totals.InputTokens != int64(n+16)*1000 || totals.ModelCostUSD != fmt.Sprintf("%.6f", float64(n+16)/100) {
				t.Fatalf("totals=%+v err=%v", totals, err)
			}
			if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 0 {
				t.Fatalf("repeat settlement: %d %v", result.Settled, err)
			}
			t.Logf("cycle mode=%s n=%d rps=%.2f", mode, n, float64(n)/elapsed.Seconds())
			logLedgerSamples(t, 0, "cycle", 1, cycles)
			logLedgerSamples(t, 0, "commit", 1, settles)
		})
	}
}

func mixedTokenSession(t *testing.T, database *sql.DB, store *DB, index int) tokenLoad {
	t.Helper()
	ctx := t.Context()
	id := fmt.Sprintf("sesn_claim_%d", index)
	session := fmt.Sprintf("53000000-0000-0000-0001-%012d", index)
	code := seedClaimCodeSession(t, ctx, database, index, sessioncontract.CloudHarnessRuntime, "running")
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime=$1,budget='{"type":"limit","max_list_cost":{"amount":"10000000","currency":"USD"}}' WHERE uuid=$2`, sessioncontract.CloudHarnessRuntime, session)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status='active' WHERE external_id=$1`, code)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,agent_snapshot,status) VALUES ($1,$2,$3,$4,$5,'{}','running')`, fmt.Sprintf("sthr_load_%d", index), claimTestOrganization, claimTestWorkspace, session, id)
	ref := appendHarnessTestInput(t, store, session, id, "sevt_"+uuid.NewString())
	c, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, uuid.NewString(), time.Now().Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
}

func (r tokenLoad) checkMixed(want int) {
	t := r.t
	t.Helper()
	ref := r.initial.Ref
	total, err := r.store.SumSessionUsageTotals(t.Context(), ref.WorkspaceUUID, r.claim.CodeSession.SessionExternalID)
	if err != nil {
		t.Fatal(err)
	}
	var records, cents, due int
	err = r.database.QueryRowContext(t.Context(), `SELECT count(*),sum(model_cents),(SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL) FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, ref.SessionUUID).Scan(&records, &cents, &due)
	if err != nil || records != want || cents != want || due != 0 || total.InputTokens != int64(want)*1000 || total.ModelCostUSD != fmt.Sprintf("%.6f", float64(want)/100) {
		t.Fatalf("session=%s want=%d records=%d cents=%d due=%d totals=%+v err=%v", ref.SessionUUID, want, records, cents, due, total, err)
	}
}

func TestHarnessTokenMixedPostgres(t *testing.T) {
	n := tokenLoadSamples(t)
	for _, test := range []struct {
		name         string
		hot, backlog int
	}{{"normal", 0, 0}, {"hot", 16, 0}, {"recovery", 16, 1024}} {
		t.Run(test.name, func(t *testing.T) {
			const workers = 4
			ctx, database, store := mixedTokenStore(t)
			sessions := make([]tokenLoad, workers+1)
			for i := range sessions {
				sessions[i] = mixedTokenSession(t, database, store, i+1)
				sessions[i].runLoad(8, 1, 0, false)
			}
			if test.backlog > 0 {
				sessions[0].seedBacklog(test.backlog)
			}
			normal := make([]tokenTiming, n)
			var hot []tokenTiming
			if test.hot > 0 {
				hot = make([]tokenTiming, n*2)
			}
			var ready, done sync.WaitGroup
			start := make(chan struct{})
			var before time.Time
			var elapsed [2][]time.Duration
			elapsed[0] = make([]time.Duration, workers)
			elapsed[1] = make([]time.Duration, test.hot)
			launch := func(group, id int, r tokenLoad, samples []tokenTiming) {
				ready.Add(1)
				done.Go(func() {
					ready.Done()
					<-start
					for i := id; i < len(samples); i += len(elapsed[group]) {
						samples[i] = r.request(ctx)
					}
					elapsed[group][id] = time.Since(before)
				})
			}
			var recovered [workers]int
			var recoveryErr [workers]error
			var drain [workers]time.Duration
			for worker := range workers {
				launch(0, worker, sessions[worker+1], normal)
				for id := worker; id < test.hot; id += workers {
					launch(1, id, sessions[0], hot)
				}
				if test.backlog > 0 {
					ready.Add(1)
					done.Go(func() {
						ready.Done()
						<-start
						for {
							sweep, err := store.RecoverHarnessUsage(ctx, 64)
							count := sweep.Settled
							if err != nil || count == 0 {
								recoveryErr[worker] = err
								break
							}
							recovered[worker] += count
							if count > tokenRecoveryBatch || recovered[worker] > test.backlog {
								recoveryErr[worker] = ErrInvalidState
								break
							}
						}
						drain[worker] = time.Since(before)
					})
				}
			}
			ready.Wait()
			initial := store.pool.Stat()
			before = time.Now()
			close(start)
			done.Wait()
			stats := store.pool.Stat()
			if err := errors.Join(recoveryErr[:]...); err != nil {
				t.Fatal(err)
			}
			var swept int
			var drained time.Duration
			for i := range workers {
				swept += recovered[i]
				drained = max(drained, drain[i])
			}
			if swept != test.backlog {
				t.Fatalf("swept=%d want=%d", swept, test.backlog)
			}
			var foreground time.Duration
			for group, samples := range [][]tokenTiming{normal, hot} {
				if len(samples) == 0 {
					continue
				}
				var duration time.Duration
				for _, d := range elapsed[group] {
					duration = max(duration, d)
				}
				foreground = max(foreground, duration)
				var total, checkout []time.Duration
				for _, s := range samples {
					if s.err != nil {
						t.Fatal(s.err)
					}
					total = append(total, s.total)
					checkout = append(checkout, s.checkout)
				}
				label := []string{"normal", "hot"}[group]
				t.Logf("group=%s clients=%d n=%d rps=%.2f", label, len(elapsed[group]), len(samples), float64(len(samples))/duration.Seconds())
				logLedgerSamples(t, test.backlog, label, len(elapsed[group]), total)
				logLedgerSamples(t, test.backlog, label+"_checkout", len(elapsed[group]), checkout)
			}
			t.Logf("pool=8 workers=%d waits=%d wait_ms=%d swept=%d drain_ms=%d foreground_rps=%.2f", workers, stats.EmptyAcquireCount()-initial.EmptyAcquireCount(), (stats.EmptyAcquireWaitTime() - initial.EmptyAcquireWaitTime()).Milliseconds(), swept, drained.Milliseconds(), float64(n+len(hot))/foreground.Seconds())
			sessions[0].checkMixed(8 + len(hot) + test.backlog)
			for i := range workers {
				sessions[i+1].checkMixed(8 + (n+workers-1-i)/workers)
			}
		})
	}
}

func mixedTokenStore(t *testing.T) (context.Context, *sql.DB, *DB) {
	t.Helper()
	ctx, database, _ := newCodeSessionClaimTestStore(t)
	var schema string
	if err := database.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return t.Context(), database, NewTraceWorkerStore(t, schema)
}

func NewTraceWorkerStore(t *testing.T, schema string) *DB {
	t.Helper()
	ctx := t.Context()
	cfg, err := harnessWorkerPoolConfig(os.Getenv("TEST_MIGRATION_DATABASE_URL"), 8)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := connectPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store := newDB(pool, nil)
	t.Cleanup(store.Close)
	return store
}

func TestHarnessPoolIsolationPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	normal := mixedTokenSession(t, database, store, 2)
	key := tokenSessionKey{WorkspaceUUID: hot.initial.Ref.WorkspaceUUID, SessionID: hot.claim.CodeSession.SessionExternalID}
	held, err := store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	if _, err = lockTokenSession(ctx, held, key.WorkspaceUUID, key.SessionID); err != nil {
		t.Fatal(err)
	}
	const clients = 16
	results := make(chan error, clients)
	blocked, cancel := context.WithCancel(ctx)
	defer cancel()
	for range clients {
		go func() { results <- hot.request(blocked).err }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.tokenQueue.mu.Lock()
		refs := 0
		if slot := store.tokenQueue.sessions[key]; slot != nil {
			refs = slot.refs
		}
		store.tokenQueue.mu.Unlock()
		acquired := store.pool.Stat().AcquiredConns()
		if refs == clients && acquired == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hot waiters=%d acquired=%d", refs, acquired)
		}
		time.Sleep(time.Millisecond)
	}
	probe, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if timing := normal.request(probe); timing.err != nil {
		t.Fatalf("unrelated request: %v", timing.err)
	}
	cancel()
	for range clients {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request: %v", err)
		}
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if timing := hot.request(probe); timing.err != nil {
		t.Fatalf("hot request after cancellation: %v", timing.err)
	}
	normal.checkMixed(1)
	hot.checkMixed(1)
}

func TestHarnessRecoveryCoalescePostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	other := mixedTokenSession(t, database, store, 2)
	hot.seedBacklog(5)
	key := tokenSessionKey{WorkspaceUUID: hot.initial.Ref.WorkspaceUUID, SessionID: hot.claim.CodeSession.SessionExternalID}
	release, err := store.tokenQueue.enter(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	leader, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := store.RecoverHarnessUsage(leader, 64)
		result <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		store.tokenQueue.mu.Lock()
		waiting := store.tokenQueue.sessions[key].refs == 2
		store.tokenQueue.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recovery did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	other.seedBacklog(2)
	probe, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if result, err := store.RecoverHarnessUsage(probe, 64); err != nil || result.Settled != 2 {
		t.Fatalf("other session: %d %v", result.Settled, err)
	}
	other.checkMixed(2)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader: %v", err)
	}
	release()
	for _, want := range []int{4, 1, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != want {
			t.Fatalf("retry: %d want %d %v", result.Settled, want, err)
		}
	}
	hot.checkMixed(5)
}

func TestHarnessRecoveryWindowPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	other := mixedTokenSession(t, database, store, 2)
	hot.seedBacklog(68)
	other.seedBacklog(2)
	held, err := store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	if _, err := lockTokenSession(ctx, held, hot.initial.Ref.WorkspaceUUID, hot.claim.CodeSession.SessionExternalID); err != nil {
		t.Fatal(err)
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if result, err := store.RecoverHarnessUsage(probe, 1); err != nil || !result.Busy || !result.More || result.Settled != 0 {
		t.Fatalf("locked first page: %+v %v", result, err)
	}
	if result, err := store.RecoverHarnessUsage(probe, 64); err != nil || result.Settled != 2 {
		t.Fatalf("blocked first session: %d %v", result.Settled, err)
	}
	other.checkMixed(2)
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range 17 {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != 4 {
			t.Fatalf("resumed: %d %v", result.Settled, err)
		}
	}
	hot.checkMixed(68)
}

func TestHarnessRecoveryRotationPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	other := mixedTokenSession(t, database, store, 2)
	hot.seedBacklog(68)
	other.seedBacklog(1)
	for _, limit := range []int{64, 1} {
		sweep, err := store.RecoverHarnessUsage(ctx, limit)
		n := sweep.Settled
		if err != nil || sweep.More || n != min(limit, 5) {
			t.Fatalf("limit=%d count=%d err=%v", limit, n, err)
		}
		other.checkMixed(1)
	}
	other.seedBacklog(1)
	if result, err := store.RecoverHarnessUsage(ctx, 1); result.Settled != 1 || err != nil {
		t.Fatalf("rotated: %d %v", result.Settled, err)
	}
	other.checkMixed(2)
	if result, err := store.RecoverHarnessUsage(ctx, 1); result.Settled != 1 || err != nil {
		t.Fatalf("wrapped: %d %v", result.Settled, err)
	}
	var due int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_due IS NOT NULL", hot.initial.Ref.SessionUUID).Scan(&due); err != nil || due != 62 {
		t.Fatalf("hot pending=%d err=%v", due, err)
	}
}

func holdFirstToken(t *testing.T, database *sql.DB, session string) *sql.Tx {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var id string
	if err := tx.QueryRowContext(t.Context(), `SELECT uuid FROM harness_llm_attempts
		WHERE session_uuid=$1 AND settlement_due IS NOT NULL ORDER BY settlement_due,uuid LIMIT 1 FOR UPDATE`, session).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestHarnessRecoveryBusyAttemptPostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	other := mixedTokenSession(t, database, store, 2)
	hot.seedBacklog(5)
	other.seedBacklog(1)
	held := holdFirstToken(t, database, hot.initial.Ref.SessionUUID)
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if result, err := store.RecoverHarnessUsage(probe, 64); err != nil || result.Settled != 5 {
		t.Fatalf("unlocked rows=%d err=%v", result.Settled, err)
	}
	other.checkMixed(1)
	if result, err := store.RecoverHarnessUsage(probe, 64); err != nil || !result.Busy || result.Settled != 0 {
		t.Fatalf("busy row=%d err=%v", result.Settled, err)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Settled != want {
			t.Fatalf("retry=%d want=%d err=%v", result.Settled, want, err)
		}
	}
	hot.checkMixed(5)
}

func TestHarnessRecoveryProcessPostgres(t *testing.T) {
	if os.Getenv("HARNESS_RECOVERY_PROCESSES") != "4" {
		t.Skip("opt-in recovery load")
	}
	if dir := os.Getenv("HARNESS_RECOVERY_DIR"); dir != "" {
		store := NewTraceWorkerStore(t, os.Getenv("HARNESS_RECOVERY_SCHEMA"))
		id := os.Getenv("HARNESS_RECOVERY_INDEX")
		if err := os.WriteFile(filepath.Join(dir, id), nil, 0600); err != nil {
			t.Fatal(err)
		}
		waitRecoveryFile(t, filepath.Join(dir, "start"))
		total, sweeps := 0, 0
		for {
			sweeps++
			sweep, err := store.RecoverHarnessUsage(t.Context(), 64)
			n := sweep.Settled
			if err != nil || n > 64 {
				t.Fatalf("sweep: %d %v", n, err)
			}
			if n == 0 {
				break
			}
			total += n
		}
		if err := os.WriteFile(filepath.Join(dir, id+".count"), fmt.Appendf(nil, "%d %d", total, sweeps), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	ctx, database, store := mixedTokenStore(t)
	var schema string
	if err := database.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	hot := mixedTokenSession(t, database, store, 1)
	hot.seedBacklog(1024)
	var cold []tokenLoad
	for i := 2; i <= 5; i++ {
		r := mixedTokenSession(t, database, store, i)
		r.seedBacklog(1)
		cold = append(cold, r)
	}
	dir := t.TempDir()
	run, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var done sync.WaitGroup
	for i := range 4 {
		cmd := exec.CommandContext(run, os.Args[0], "-test.run=^TestHarnessRecoveryProcessPostgres$")
		cmd.Env = append(os.Environ(), "HARNESS_RECOVERY_SCHEMA="+schema, "HARNESS_RECOVERY_DIR="+dir, "HARNESS_RECOVERY_INDEX="+strconv.Itoa(i))
		done.Go(func() {
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("recovery process: %v %.500s", err, out)
				cancel()
			}
		})
	}
	defer func() { cancel(); done.Wait() }()
	for i := range 4 {
		waitRecoveryFile(t, filepath.Join(dir, strconv.Itoa(i)))
	}
	var released chan error
	if os.Getenv("HARNESS_RECOVERY_HOLD") == "1" {
		held := holdFirstToken(t, database, hot.initial.Ref.SessionUUID)
		released = make(chan error, 1)
		time.AfterFunc(500*time.Millisecond, func() { released <- held.Rollback() })
	}
	start := time.Now()
	if err := os.WriteFile(filepath.Join(dir, "start"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		var pending bool
		if err := database.QueryRowContext(run, "SELECT EXISTS(SELECT 1 FROM harness_llm_attempts WHERE session_uuid <> $1 AND settlement_due IS NOT NULL)", hot.initial.Ref.SessionUUID).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	coldElapsed := time.Since(start)
	done.Wait()
	total, sweeps := 0, 0
	var distribution []int
	for i := range 4 {
		data, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(i)+".count"))
		if err != nil {
			t.Fatal(err)
		}
		var count, calls int
		if _, err := fmt.Sscan(string(data), &count, &calls); err != nil {
			t.Fatal(err)
		}
		distribution = append(distribution, count)
		sweeps += calls
		total += count
	}
	if released != nil {
		if err := <-released; err != nil {
			t.Fatal(err)
		}
		sweep, err := store.RecoverHarnessUsage(ctx, 64)
		n := sweep.Settled
		if err != nil || n > 1 {
			t.Fatalf("after unlock=%d err=%v", n, err)
		}
		total += n
	}
	elapsed := time.Since(start)
	t.Logf("sweeps=%d workers=%v", sweeps, distribution)
	if total != 1028 {
		t.Fatalf("count=%d", total)
	}
	hot.checkMixed(1024)
	for _, r := range cold {
		r.checkMixed(1)
	}
	t.Logf("processes=4 cold_ms=%d drain_ms=%d rows=%d rps=%.2f", coldElapsed.Milliseconds(), elapsed.Milliseconds(), total, float64(total)/elapsed.Seconds())
}

func waitRecoveryFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s", filepath.Base(path))
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHarnessRecoveryProbePostgres(t *testing.T) {
	ctx, database, store := mixedTokenStore(t)
	hot := mixedTokenSession(t, database, store, 1)
	hot.seedBacklog(1)
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE", hot.initial.Ref.SessionUUID); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		before := store.pool.Stat().AcquireCount()
		result, err := store.RecoverHarnessUsage(ctx, 64)
		if err != nil || !result.Busy || result.Settled != 0 || result.More {
			t.Fatalf("locked sweep %d: %+v %v", i, result, err)
		}
		if acquired := store.pool.Stat().AcquireCount() - before; i == 1 && acquired != 1 {
			t.Fatalf("locked retry acquired %d connections", acquired)
		}
	}
	other := mixedTokenSession(t, database, store, 2)
	other.seedBacklog(1)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || !result.Busy || result.Settled != 1 {
		t.Fatalf("mixed: %+v %v", result, err)
	}
	other.checkMixed(1)
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || !result.Busy || result.Settled != 0 {
		t.Fatalf("recheck: %+v %v", result, err)
	}
	for i := 3; i <= 6; i++ {
		mixedTokenSession(t, database, store, i).seedBacklog(1)
	}
	rows, err := NewHarnessLLMMapper(store.mapperDB).ListRecovery(ctx, nil, 65, true)
	if err != nil || len(rows) != 5 || rows[0].Locked {
		t.Fatalf("large page %+v: %v", rows, err)
	}
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || !result.Busy || result.Settled != 4 {
		t.Fatalf("larger page: %+v %v", result, err)
	}
	if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || !result.Busy || result.Settled != 0 {
		t.Fatalf("before release: %+v %v", result, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if result, err := store.RecoverHarnessUsage(ctx, 64); err != nil || result.Busy || result.Settled != want {
			t.Fatalf("released: %+v %v", result, err)
		}
	}
	hot.checkMixed(1)
}

func TestHarnessLedgerReplayPostgres(t *testing.T) {
	for _, mode := range []string{"observe_timeout", "arm_unknown", "arm_missing", "observe_unknown"} {
		t.Run(mode, func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
			a, end := r.attempt()
			start := r.event("span.model_request_start", `{"model":"priced"}`)
			start.ExternalID = a.StartID
			if _, err := store.RecordHarnessModelEvents(ctx, r.initial, c.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
				t.Fatal(err)
			}
			ev := HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(1000)), OutputTokens: new(int64(0))}}
			if mode != "arm_missing" {
				if err := store.ArmHarnessLLM(ctx, a); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "observe_timeout" {
				lock, err := database.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Rollback()
				if _, err = lock.ExecContext(ctx, "SELECT 1 FROM harness_llm_attempts WHERE uuid=$1 FOR UPDATE", a.UUID); err != nil {
					t.Fatal(err)
				}
				limited, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				err = store.ObserveHarnessLLM(limited, a, ev)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("expected blocked observation", err)
				}
				if err = lock.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "observe_unknown" {
				if err := store.ObserveHarnessLLM(ctx, a, ev); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "observe_timeout" || mode == "observe_unknown" {
				r.initial.LedgerAttemptUUID = a.UUID
			}
			r.initial.LedgerReplay = &HarnessLedgerReplay{Attempt: a, Evidence: ev}
			if mode == "observe_timeout" {
				stale := r.initial
				stale.Epoch++
				if _, err := store.RecordHarnessModelEvents(ctx, stale, c.CodeSession, HarnessModelError, []SessionEvent{end}, nil); !errors.Is(err, ErrWorkerEpochMismatch) {
					t.Fatalf("stale lease: %v", err)
				}
			}
			err := hideHarnessCommit(t, store, false, func(tx yourbatis.Executor) error {
				_, err := recordHarnessEventsTx(ctx, tx, r.initial, c.CodeSession, HarnessModelError, []SessionEvent{end}, nil, store.RuntimeUSDPerHour())
				return err
			})
			if !errors.Is(err, errHiddenHarnessCommit) {
				t.Fatal(err)
			}
			var count int
			if err = database.QueryRowContext(ctx, "SELECT count(*) FROM harness_llm_attempts WHERE uuid=$1 AND settlement_event_id IS NOT NULL", a.UUID).Scan(&count); err != nil || count != 0 {
				t.Fatal("binding survived rollback", count, err)
			}
			replay := meteringReplay{budgetHarnessReplay: *r.budgetHarnessReplay, firstEnd: end}
			if err := replay.settle(); err != nil {
				t.Fatal(err)
			}
			var state string
			var ok bool
			err = database.QueryRowContext(ctx, `SELECT a.token_state, a.settlement_event_id=$2 AND a.settlement_due IS NULL AND a.input_tokens=1000 AND a.output_tokens=0 AND t.pending=0 AND t.cost_usd=0.01 AND (SELECT count(*) FROM usage_records WHERE attempt_id=$2)=1 FROM harness_llm_attempts a JOIN harness_token_totals t USING (organization_uuid,workspace_uuid,session_uuid) WHERE a.uuid=$1`, a.UUID, end.ExternalID).Scan(&state, &ok)
			if err != nil || state != "settled" || !ok {
				t.Fatalf("state=%s consistent=%t err=%v", state, ok, err)
			}
		})
	}
}

func TestReplayContentionPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
	a, end := r.attempt()
	start := r.event("span.model_request_start", `{"model":"priced"}`)
	start.ExternalID = a.StartID
	if _, err := store.RecordHarnessModelEvents(ctx, r.initial, c.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ArmHarnessLLM(ctx, a); err != nil {
		t.Fatal(err)
	}
	r.initial.LedgerAttemptUUID = a.UUID
	r.initial.LedgerReplay = &HarnessLedgerReplay{Attempt: a, Evidence: HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(1000)), OutputTokens: new(int64(0))}}}
	lock, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err = lock.ExecContext(ctx, "SELECT 1 FROM harness_llm_attempts WHERE uuid=$1 FOR UPDATE", a.UUID); err != nil {
		t.Fatal(err)
	}
	m := NewHarnessLLMMapper(store.mapperDB)
	other := a
	other.Ref.WorkspaceUUID = uuid.NewString()
	if busy, err := m.ReplayBusy(ctx, other); err != nil || busy {
		t.Fatal("attempt visible outside workspace", busy, err)
	}
	if busy, err := m.ReplayBusy(ctx, a); err != nil || !busy {
		t.Fatal("attempt lock not detected", busy, err)
	}
	limited, cancelWait := context.WithTimeout(ctx, 30*time.Millisecond)
	err = store.waitForLedgerReplay(limited, r.initial.normalized())
	cancelWait()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("replay wait ignored cancellation", err)
	}
	database.SetMaxOpenConns(2)
	database.SetMaxIdleConns(0)
	closed := database.Stats().MaxIdleClosed
	done := make(chan error, 1)
	replay := meteringReplay{budgetHarnessReplay: *r.budgetHarnessReplay, firstEnd: end}
	go func() { done <- replay.settle() }()
	deadline := time.After(time.Second)
	for database.Stats().MaxIdleClosed == closed {
		select {
		case err := <-done:
			t.Fatal("replay did not wait", err)
		case <-deadline:
			t.Fatal("replay did not release its connection")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case err := <-done:
		t.Fatal("replay completed while attempt locked", err)
	case <-time.After(100 * time.Millisecond):
	}
	var unlocked bool
	if err = lock.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE uuid=$1 FOR UPDATE SKIP LOCKED)", a.Ref.SessionUUID).Scan(&unlocked); err != nil {
		t.Fatal(err)
	}
	probe, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	pingErr := database.PingContext(probe)
	t.Logf("session available=%t, second connection wait=%v, err=%v", unlocked, time.Since(started), pingErr)
	if err = lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if !unlocked || pingErr != nil {
		t.Fatal("ledger wait occupied session or connection")
	}
	var bound bool
	if err = database.QueryRowContext(ctx, "SELECT token_state='settled' AND settlement_event_id=$2 FROM harness_llm_attempts WHERE uuid=$1", a.UUID, end.ExternalID).Scan(&bound); err != nil || !bound {
		t.Fatal(bound, err)
	}
	settled, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer settled.Rollback()
	if _, err = settled.ExecContext(ctx, "SELECT 1 FROM harness_llm_attempts WHERE uuid=$1 FOR UPDATE", a.UUID); err != nil {
		t.Fatal(err)
	}
	if busy, err := m.ReplayBusy(ctx, a); err != nil || busy {
		t.Fatal("settled attempt should bypass preflight lock", busy, err)
	}
}
