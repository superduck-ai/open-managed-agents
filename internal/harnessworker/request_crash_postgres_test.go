//go:build integration

package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type requestCrashState struct {
	Due      int    `json:"due"`
	Swept    bool   `json:"swept"`
	First    string `json:"first"`
	Phase    string `json:"phase"`
	Epoch    int64  `json:"epoch"`
	Starts   int64  `json:"starts"`
	Sends    int64  `json:"sends"`
	Observed int64  `json:"observed"`
	Tokens   int64  `json:"tokens"`
	Cents    int64  `json:"cents"`
	Ends     int64  `json:"ends"`
	Rejected bool   `json:"rejected"`
	Acked    bool   `json:"acked"`
}

type requestCrashReplay struct {
	*softBudgetReplay
	snapshot requestCrashState
}

func requestStream(n int) string {
	start := "data: " + `{"type":"message_start","message":{"id":"msg_stream","usage":{"input_tokens":1,"output_tokens":0}}}` + "\n\n"
	if n == 1 {
		return start
	}
	delta := "data: " + `{"type":"message_delta","usage":{"input_tokens":3,"output_tokens":0}}` + "\n\n"
	stop := "data: " + `{"type":"message_stop"}` + "\n\n"
	body := start + delta + delta + stop
	if n == 2 {
		body += "data: " + `{"type":"message_delta","usage":{"input_tokens":0}}` + "\n\n"
	}
	return body
}

func TestHarnessTraceRequestCrash(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	harnesstrace.Run(t, "requestCrash", func(t *testing.T, source, data []byte) error {
		r := &requestCrashReplay{softBudgetReplay: newSoftBudgetReplay(t, raw, true)}
		return harnesstrace.Replay("requestCrash", source, data, r.applyCrash, r.observeCrash)
	})
}

func (r *requestCrashReplay) receive(run *directModelRun, n int) error {
	if err := r.respond(n); err != nil {
		return err
	}
	facts, ok := run.facts()
	if !ok || facts.ErrorType != "" {
		return fmt.Errorf("model response ok=%t error=%s", ok, facts.ErrorType)
	}
	r.final = codesessions.HarnessModelFinal{Facts: facts, Next: codesessions.HarnessModelDone, Blocks: []codesessions.HarnessModelBlock{{Text: "ok"}}}
	return nil
}

func (r *requestCrashReplay) loseBuffered() error {
	if _, err := r.pg.Exec(r.ctx, `ALTER TABLE harness_llm_attempts ADD CONSTRAINT fail_observation CHECK (token_state = 'started')`); err != nil {
		return err
	}
	receiveErr := r.receive(r.active, 3)
	_, dropErr := r.pg.Exec(r.ctx, `ALTER TABLE harness_llm_attempts DROP CONSTRAINT fail_observation`)
	if err := errors.Join(receiveErr, dropErr); err != nil {
		return err
	}
	var id string
	if err := r.pg.QueryRow(r.ctx, `SELECT start_event_id FROM harness_llm_attempts WHERE session_uuid=$1 AND token_state='started' AND settlement_due IS NULL`, r.ref.SessionUUID).Scan(&id); err != nil {
		return err
	}
	if u := r.final.Facts.Usage.InputTokens; u == nil || *u != 3 || id != r.active.session.Request().StartID {
		return errors.New("missing uncommitted response")
	}
	return nil
}

func (r *requestCrashReplay) applyCrash(c harnesstrace.Command) error {
	s := &r.snapshot
	switch c.Op {
	case "init":
		s.Phase = "ready"
		return r.seed()
	case "beforeSend":
		if _, err := r.worker.turnStarter.StartModelTurn(r.ctx, r.claim, "test/priced", false); err != nil {
			return err
		}
		s.Phase = "lost"
		return r.crash()
	case "send":
		s.Phase = "sending"
		return r.send(r.active)
	case "loseBuffered":
		if err := r.loseBuffered(); err != nil {
			return err
		}
		fallthrough
	case "disconnect", "loseUsage":
		s.Phase = "lost"
		r.final = codesessions.HarnessModelFinal{}
		return r.crash()
	case "recover":
		s.Phase = "recovered"
		return r.claimTurn(true)
	case "partial":
		s.Phase = "pending"
		return r.complete(1)
	case "switchWorker":
		if err := r.expireLease(); err != nil {
			return err
		}
		s.Phase = "switched"
		return r.claimTurn(true)
	case "late":
		if err := r.receive(r.old, 3); err != nil {
			return err
		}
		if err := r.old.finish(r.ctx, r.final); !errors.Is(err, db.ErrWorkerEpochMismatch) {
			return fmt.Errorf("old worker settlement: %v", err)
		}
		s.Rejected = true
		s.Phase = "recovered"
	case "receive", "trailing":
		s.Phase = "received"
		if c.Op == "trailing" {
			return r.receive(r.active, 2)
		}
		return r.receive(r.active, 3)
	case "abandon":
		s.Phase = "abandoned"
	case "improve":
		a := db.HarnessLLMAttempt{Ref: r.ref}
		if err := r.pg.QueryRow(r.ctx, `SELECT uuid,operation_uuid FROM harness_llm_attempts WHERE session_uuid=$1 AND worker_epoch=1`, r.ref.SessionUUID).Scan(&a.UUID, &a.OperationUUID); err != nil {
			return err
		}
		return r.store.ObserveHarnessLLM(r.ctx, a, db.HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(3)), OutputTokens: new(int64(0))}})
	case "sweep":
		s.Swept = true
		return r.sweepUsage()
	case "commit":
		s.Phase = "completed"
		return r.active.finish(r.ctx, r.final)
	case "redeliver":
		msg := &stubSettleMsg{}
		next, err := r.worker.runWork(deliveryBudget{Context: r.ctx, owner: r.ctx}, msg, r.ref, db.HarnessTurnDelivery{}, deliveryEnvelope{}, nil)
		if err != nil || next != nil || len(msg.delays) != 0 {
			return fmt.Errorf("redelivery next=%v nak=%d err=%v", next, len(msg.delays), err)
		}
		s.Acked = msg.acked == 1
	default:
		return fmt.Errorf("unexpected command %s", c.Op)
	}
	return nil
}

func (r *requestCrashReplay) sweepUsage() error {
	results := make(chan error, 4)
	for range cap(results) {
		go func() { _, err := r.store.RecoverHarnessUsage(r.ctx, 16); results <- err }()
	}
	var result error
	for range cap(results) {
		result = errors.Join(result, <-results)
	}
	if result != nil {
		return result
	}
	sweep, err := r.store.RecoverHarnessUsage(r.ctx, 16)
	n := sweep.Settled
	if err != nil || n != 0 {
		return fmt.Errorf("sweep replay recovered=%d err=%v", n, err)
	}
	return nil
}

func (r *requestCrashReplay) observeCrash() (requestCrashState, error) {
	s := &r.snapshot
	s.Sends = r.sends.Load()
	var phase string
	var attempts, totalEnds, records, distinctEnds, shadowCost int64
	err := r.pg.QueryRow(r.ctx, `SELECT worker_epoch,execution_state FROM harness_thread_state WHERE execution_input_uuid=$1`, r.ref.UUID).Scan(&s.Epoch, &phase)
	if err != nil {
		return *s, err
	}
	want := "running"
	if s.Phase == "completed" || s.Phase == "pending" {
		want = s.Phase
	}
	if phase != want {
		return *s, fmt.Errorf("turn %s want %s", phase, want)
	}
	err = r.pg.QueryRow(r.ctx, `SELECT count(*),coalesce(sum(input_tokens),0),coalesce(sum(cost_usd)*100,0)::bigint,
 coalesce((array_agg(token_state ORDER BY worker_epoch))[1],'none'),count(*) FILTER (WHERE settlement_due IS NOT NULL) FROM harness_llm_attempts WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&attempts, &s.Observed, &shadowCost, &s.First, &s.Due)
	if err != nil {
		return *s, err
	}
	err = r.pg.QueryRow(r.ctx, `SELECT count(*) FILTER (WHERE event_type='span.model_request_start'),count(*) FILTER (WHERE event_type='span.model_request_end' AND payload ? 'model_usage'),count(*) FILTER (WHERE event_type='span.model_request_end'),count(DISTINCT payload->>'model_request_start_id') FILTER (WHERE event_type='span.model_request_end')
 FROM session_events WHERE session_uuid=$1 AND deleted_at IS NULL`, r.ref.SessionUUID).Scan(&s.Starts, &s.Ends, &totalEnds, &distinctEnds)
	if err != nil {
		return *s, err
	}
	err = r.pg.QueryRow(r.ctx, `SELECT count(*),coalesce(sum(input_tokens),0),coalesce(sum(model_cents),0) FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, r.ref.SessionUUID).Scan(&records, &s.Tokens, &s.Cents)
	if err != nil {
		return *s, err
	}
	totals, err := r.store.SumSessionUsageTotals(r.ctx, r.ref.WorkspaceUUID, softSession)
	if err != nil {
		return *s, err
	}
	if s.Sends != attempts || shadowCost != 2*s.Observed || records != totalEnds || distinctEnds != totalEnds || s.Starts-totalEnds > 1 || totals.InputTokens != s.Tokens || totals.ModelCostUSD != fmt.Sprintf("%.6f", float64(s.Cents)/100) {
		return *s, fmt.Errorf("attempts=%d shadow=%d records=%d totalEnds=%d distinct=%d tokens=%d cost=%s snapshot=%+v", attempts, shadowCost, records, totalEnds, distinctEnds, totals.InputTokens, totals.ModelCostUSD, *s)
	}
	return *s, nil
}

func TestHarnessTokenRecoveryPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	setup := func(t *testing.T, ops ...string) *requestCrashReplay {
		t.Helper()
		r := &requestCrashReplay{softBudgetReplay: newSoftBudgetReplay(t, raw, true)}
		for _, op := range append([]string{"init", "send", "receive"}, ops...) {
			if err := r.applyCrash(harnesstrace.Command{Op: op}); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
		}
		return r
	}
	t.Run("rollback", func(t *testing.T) {
		r := setup(t, "loseUsage")
		if _, err := r.pg.Exec(r.ctx, `ALTER TABLE usage_records ADD CONSTRAINT fail_recovery CHECK (source <> 'managed_agents')`); err != nil {
			t.Fatal(err)
		}
		if result, err := r.store.RecoverHarnessUsage(r.ctx, 8); err != nil || result.Deferred != 1 || result.Settled != 0 {
			t.Fatalf("rollback recovered=%d err=%v", result.Settled, err)
		}
		if s, err := r.observeCrash(); err != nil || s.Due != 1 || s.Ends != 0 || s.Cents != 0 {
			t.Fatalf("rollback %+v %v", s, err)
		}
		if _, err := r.pg.Exec(r.ctx, `ALTER TABLE usage_records DROP CONSTRAINT fail_recovery`); err != nil {
			t.Fatal(err)
		}
		if err := r.sweepUsage(); err != nil {
			t.Fatal(err)
		}
		if s, err := r.observeCrash(); err != nil || s.Due != 0 || s.Ends != 1 || s.Cents != 6 {
			t.Fatalf("recovered %+v %v", s, err)
		}
	})
	t.Run("capOnTakeover", func(t *testing.T) {
		r := setup(t, "loseUsage", "recover")
		if _, err := r.pg.Exec(r.ctx, `UPDATE sessions SET budget=jsonb_set(budget,'{max_list_cost,amount}','"6"') WHERE uuid=$1`, r.ref.SessionUUID); err != nil {
			t.Fatal(err)
		}
		if err := r.send(r.active); !errors.Is(err, db.ErrSessionBudgetReached) {
			t.Fatalf("admitted: %v", err)
		}
		if s, err := r.observeCrash(); err != nil || s.Sends != 1 || s.Cents != 6 || s.Ends != 1 || s.Due != 0 {
			t.Fatalf("budget %+v %v", s, err)
		}
		if err := r.sweepUsage(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("renewalWins", func(t *testing.T) {
		r := setup(t)
		if err := r.expireLease(); err != nil {
			t.Fatal(err)
		}
		tx, err := r.pg.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(r.ctx)
		var pid int
		err = tx.QueryRow(r.ctx, `UPDATE harness_thread_leases SET expires_at=now()+interval '1 minute' WHERE turn_uuid=$1 RETURNING pg_backend_pid()`, r.ref.UUID).Scan(&pid)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			sweep, err := r.store.RecoverHarnessUsage(r.ctx, 8)
			n := sweep.Settled
			if err == nil && n != 0 {
				err = fmt.Errorf("settled live usage: %d", n)
			}
			done <- err
		}()
		for {
			var waiting bool
			if err := tx.QueryRow(r.ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("did not wait for renewal: %v", err)
			case <-time.After(10 * time.Millisecond):
			case <-r.ctx.Done():
				t.Fatal(r.ctx.Err())
			}
		}
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := r.applyCrash(harnesstrace.Command{Op: "commit"}); err != nil {
			t.Fatal(err)
		}
		if s, err := r.observeCrash(); err != nil || s.Due != 0 || s.Ends != 1 || s.Cents != 6 {
			t.Fatalf("normal %+v %v", s, err)
		}
	})
	t.Run("backgroundWithoutRedelivery", func(t *testing.T) {
		r := setup(t, "loseUsage")
		ctx, cancel := context.WithTimeout(r.ctx, 8*time.Second)
		stopped := make(chan struct{})
		go func() { defer close(stopped); r.worker.recoverTokenUsage(ctx) }()
		defer func() { cancel(); <-stopped }()
		for {
			var applied bool
			if err := r.pg.QueryRow(ctx, `SELECT settlement_event_id IS NOT NULL AND settlement_due IS NULL FROM harness_llm_attempts WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&applied); err != nil {
				t.Fatal(err)
			}
			if applied {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(20 * time.Millisecond):
			}
		}
		if s, err := r.observeCrash(); err != nil || s.Ends != 1 || s.Cents != 6 || s.Tokens != 3 || s.Sends != 1 || s.Epoch != 1 {
			t.Fatalf("background %+v %v", s, err)
		}
	})
	t.Run("sharedStart", func(t *testing.T) {
		r := setup(t, "send", "receive", "commit")
		if err := r.sweepUsage(); err != nil {
			t.Fatal(err)
		}
		var starts, ends, tokens, cents int
		err := r.pg.QueryRow(r.ctx, `SELECT count(DISTINCT start_event_id),count(DISTINCT settlement_event_id),sum(u.input_tokens),sum(u.model_cents) FROM harness_llm_attempts a JOIN usage_records u ON u.attempt_id=a.settlement_event_id AND u.workspace_uuid=a.workspace_uuid AND u.source='managed_agents' WHERE a.session_uuid=$1`, r.ref.SessionUUID).Scan(&starts, &ends, &tokens, &cents)
		if err != nil || starts != 1 || ends != 2 || tokens != 6 || cents != 12 {
			t.Fatalf("starts=%d ends=%d tokens=%d cents=%d err=%v", starts, ends, tokens, cents, err)
		}
	})
}

func TestHarnessRecoverySchedulerPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	counts, rounds := []int{1}, 1
	if os.Getenv("HARNESS_SCHEDULER_LOAD") == "1" {
		counts, rounds = []int{1, 4, 16, 32}, 100
	}
	for _, count := range counts {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			r := newSoftBudgetReplay(t, raw, true)
			if err := r.seed(); err != nil {
				t.Fatal(err)
			}
			stores := r.recoveryStores(t, count)
			samples := make([]time.Duration, rounds)
			for i := range samples {
				samples[i] = r.measureRecovery(t, stores)
			}
			slices.Sort(samples)
			t.Logf("workers=%d samples=%d p95_us=%d p99_us=%d max_us=%d", count, rounds, samples[(95*rounds-1)/100].Microseconds(), samples[(99*rounds-1)/100].Microseconds(), samples[rounds-1].Microseconds())
			var records, cents, tokens, due int
			if err := r.pg.QueryRow(t.Context(), `SELECT count(*),sum(model_cents),sum(input_tokens),(SELECT count(*) FROM harness_llm_attempts WHERE settlement_due IS NOT NULL) FROM usage_records WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&records, &cents, &tokens, &due); err != nil || records != rounds || cents != rounds || tokens != 1000*rounds || due != 0 {
				t.Fatalf("records=%d cents=%d tokens=%d due=%d err=%v", records, cents, tokens, due, err)
			}
		})
	}
}

func (r *softBudgetReplay) measureRecovery(t *testing.T, stores []*db.DB) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	r.seedRecovery(t, ctx, r.ref.SessionUUID)
	tx, err := r.pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err = tx.Exec(ctx, "SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE", r.ref.SessionUUID); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, len(stores))
	done := make(chan error, len(stores))
	for _, store := range stores {
		wg.Go(func() {
			w := Worker{database: store, logger: slog.Default()}
			first := true
			w.runTokenRecovery(ctx, func(batch context.Context, limit int) (db.RecoveryResult, error) {
				result, err := store.RecoverHarnessUsage(batch, limit)
				switch {
				case err != nil || result.Deferred > 0:
					done <- fmt.Errorf("recovery %+v: %w", result, errors.Join(err, result.DeferredError))
				case first && !result.Busy:
					done <- errors.New("missed locked session")
				case first:
					ready <- struct{}{}
				case result.Settled > 0:
					done <- nil
				}
				first = false
				return result, err
			})
		})
	}
	for range stores {
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("premature settlement: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	start := time.Now()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return time.Since(start)
}

func (r *softBudgetReplay) recoveryStores(t *testing.T, count int) []*db.DB {
	t.Helper()
	stores := make([]*db.DB, count)
	for i := range stores {
		store, err := db.OpenExisting(t.Context(), config.Config{Database: config.DatabaseConfig{URL: r.pg.Config().ConnString(), MaxConns: 2}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(store.Close)
		stores[i] = store
	}
	return stores
}

func (r *softBudgetReplay) seedRecovery(t *testing.T, ctx context.Context, session string) {
	t.Helper()
	_, err := r.pg.Exec(ctx, `INSERT INTO harness_llm_attempts(organization_uuid,workspace_uuid,session_uuid,thread_uuid,turn_uuid,worker_epoch,operation_uuid,start_event_id,model,price_snapshot,token_usage,token_state,state,pricing,cost_usd,input_tokens,output_tokens,observed_at,settlement_due,recoverable)
 SELECT organization_uuid,workspace_uuid,uuid,uuid,gen_random_uuid(),1,gen_random_uuid(),'sevt_'||gen_random_uuid(),'priced','{"rates":{"input":"10","output":"0"}}','{"input_tokens":1000,"output_tokens":0}','settled','returned','confirmed',0.01,1000,0,now(),now(),true FROM sessions WHERE uuid=$1`, session)
	if err != nil {
		t.Fatal(err)
	}

}

func TestHarnessRecoveryContentionPostgres(t *testing.T) {
	raw, container := os.Getenv("TEST_MIGRATION_DATABASE_URL"), os.Getenv("HARNESS_POSTGRES_CONTAINER")
	if raw == "" || container == "" {
		t.Skip("isolated PostgreSQL container required")
	}
	for _, tc := range []struct{ workers, hot int }{{0, 1}, {32, 0}, {1, 1}, {32, 1}, {32, 4}} {
		t.Run(fmt.Sprintf("workers%d_hot%d", tc.workers, tc.hot), func(t *testing.T) {
			r := newSoftBudgetReplay(t, raw, true)
			if err := r.seed(); err != nil {
				t.Fatal(err)
			}
			if _, err := r.worker.turnStarter.StartModelTurn(r.ctx, r.claim, "test/priced", false); err != nil {
				t.Fatal(err)
			}
			r.runContention(t, container, tc.workers, tc.hot)
		})
	}
}

func postgresCPU(t *testing.T, container string) int64 {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "docker", "exec", container, "cat", "/sys/fs/cgroup/cpu.stat").Output()
	if err != nil {
		t.Fatal(err)
	}
	var us int64
	if _, err := fmt.Sscanf(string(out), "usage_usec %d", &us); err != nil {
		t.Fatal(err)
	}
	return us
}

func (r *softBudgetReplay) runContention(t *testing.T, container string, workers, hot int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	stores := r.recoveryStores(t, workers)
	for range hot {
		var id string
		if err := r.pg.QueryRow(ctx, `INSERT INTO sessions(external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot,status,execution_runtime)
 SELECT 'sesn_'||gen_random_uuid(),organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot,status,execution_runtime FROM sessions WHERE uuid=$1 RETURNING uuid`, r.ref.SessionUUID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pg.Exec(ctx, `INSERT INTO session_threads(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,agent_snapshot,status)
 SELECT 'sthr_'||gen_random_uuid(),organization_uuid,workspace_uuid,uuid,external_id,agent_snapshot,'running' FROM sessions WHERE uuid=$1`, id); err != nil {
			t.Fatal(err)
		}
		r.seedRecovery(t, ctx, id)
	}
	tx, err := r.pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err = tx.Exec(ctx, "SELECT uuid FROM sessions WHERE uuid<>$1 FOR UPDATE", r.ref.SessionUUID); err != nil {
		t.Fatal(err)
	}
	var scans, busy, settled atomic.Int64
	failed := make(chan error, 1)
	for _, store := range stores {
		wg.Go(func() {
			w := Worker{database: store, logger: slog.Default()}
			w.runTokenRecovery(ctx, func(batch context.Context, limit int) (db.RecoveryResult, error) {
				result, err := store.RecoverHarnessUsage(batch, limit)
				if ctx.Err() == nil && (err != nil || result.Deferred > 0) {
					select {
					case failed <- errors.Join(err, result.DeferredError):
					default:
					}
				}
				scans.Add(1)
				if result.Busy {
					busy.Add(1)
				}
				settled.Add(int64(result.Settled))
				return result, err
			})
		})
	}
	check := func() {
		if err := r.store.CheckHarnessModelRetry(ctx, r.claim.Lease, r.claim.CodeSession); err != nil {
			t.Fatal(err)
		}
	}
	check()
	time.Sleep(2 * time.Second)
	first, before := scans.Load(), busy.Load()
	cpu := postgresCPU(t, container)
	start := time.Now()
	samples := make([]time.Duration, 500)
	for i := range samples {
		time.Sleep(time.Until(start.Add(time.Duration(i) * 10 * time.Millisecond)))
		began := time.Now()
		check()
		samples[i] = time.Since(began)
	}
	used := postgresCPU(t, container) - cpu
	elapsed := time.Since(start).Seconds()
	calls, misses := scans.Load()-first, busy.Load()-before
	if settled.Load() != 0 {
		t.Fatal("settled while locked")
	}
	release := time.Now()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if workers > 0 {
		for settled.Load() < int64(hot) {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case err := <-failed:
				t.Fatal(err)
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
	drain := time.Since(release)
	cancel()
	wg.Wait()
	select {
	case err := <-failed:
		t.Fatal(err)
	default:
	}
	if workers > 0 && settled.Load() != int64(hot) {
		t.Fatalf("settled=%d", settled.Load())
	}
	slices.Sort(samples)
	t.Logf("workers=%d hot=%d scans_s=%.2f busy_s=%.2f cpu_pct=%.2f p95_us=%d p99_us=%d drain_ms=%d", workers, hot, float64(calls)/elapsed, float64(misses)/elapsed, float64(used)/elapsed/10000, samples[474].Microseconds(), samples[494].Microseconds(), drain.Milliseconds())
}

func TestHarnessStartArmPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, fault := range []bool{true, false} {
		t.Run(fmt.Sprintf("armFailure=%t", fault), func(t *testing.T) {
			r := &requestCrashReplay{softBudgetReplay: newSoftBudgetReplay(t, raw, true)}
			if err := r.seed(); err != nil {
				t.Fatal(err)
			}
			if fault {
				if _, err := r.pg.Exec(r.ctx, "ALTER TABLE harness_llm_attempts ADD CONSTRAINT reject_arm CHECK (false)"); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.send(r.active); err != nil {
				t.Fatal(err)
			}
			if fault {
				if _, err := r.pg.Exec(r.ctx, "ALTER TABLE harness_llm_attempts DROP CONSTRAINT reject_arm"); err != nil {
					t.Fatal(err)
				}
			}
			var starts, attempts, atomic int
			err := r.pg.QueryRow(r.ctx, `SELECT count(*), count(a.uuid), count(*) FILTER (WHERE a.xmin = e.xmin)
 FROM session_events e LEFT JOIN harness_llm_attempts a ON a.session_uuid=e.session_uuid AND a.start_event_id=e.external_id
 WHERE e.session_uuid=$1 AND e.event_type='span.model_request_start'`, r.ref.SessionUUID).Scan(&starts, &attempts, &atomic)
			want := 1
			if fault {
				want = 0
			}
			if err != nil || starts != 1 || attempts != want || atomic != want || r.sends.Load() != 1 {
				t.Fatalf("starts=%d attempts=%d atomic=%d sends=%d err=%v", starts, attempts, atomic, r.sends.Load(), err)
			}
			if err := r.receive(r.active, 3); err != nil {
				t.Fatal(err)
			}
			if err := r.active.finish(r.ctx, r.final); err != nil {
				t.Fatal(err)
			}
			if err := r.pg.QueryRow(r.ctx, "SELECT count(*) FROM harness_llm_attempts WHERE session_uuid=$1 AND settlement_event_id IS NOT NULL", r.ref.SessionUUID).Scan(&attempts); err != nil || attempts != 1 {
				t.Fatalf("settled attempts=%d err=%v", attempts, err)
			}
		})
	}
}

func TestHarnessStartCommitFailurePostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := newSoftBudgetReplay(t, raw, true)
	if err := r.seed(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pg.Exec(r.ctx, `CREATE FUNCTION fail_start_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'start commit failure'; END; $$;
 CREATE CONSTRAINT TRIGGER fail_start AFTER INSERT ON harness_llm_attempts
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_start_commit()`); err != nil {
		t.Fatal(err)
	}
	if err := r.send(r.active); err == nil || r.sends.Load() != 0 {
		t.Fatalf("failed commit must prevent send: sends=%d err=%v", r.sends.Load(), err)
	}
	var clean bool
	err := r.pg.QueryRow(r.ctx, `SELECT model_started_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM session_events WHERE session_uuid=$1 AND event_type='span.model_request_start')
 AND NOT EXISTS (SELECT 1 FROM harness_llm_attempts WHERE session_uuid=$1)
 FROM harness_thread_state WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&clean)
	if err != nil || !clean {
		t.Fatalf("start transaction did not roll back: clean=%t err=%v", clean, err)
	}
}
