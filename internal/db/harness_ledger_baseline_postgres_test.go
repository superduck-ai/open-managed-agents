//go:build integration

package db

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessLedgerBaselinePostgres(t *testing.T) {
	raw := os.Getenv("HARNESS_LEDGER_SAMPLES")
	if raw == "" {
		t.Skip("use just model-ledger-baseline")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 10 || n > 10000 {
		t.Fatal("HARNESS_LEDGER_SAMPLES must be 10..10000")
	}
	for _, history := range []int{10, 1000, 10000} {
		t.Run(strconv.Itoa(history), func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			ref := c.Lease.Ref
			execClaimTest(t, ctx, database, `INSERT INTO session_events(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,event_type,payload,processed_at,created_at,thread_seq)
 SELECT gen_random_uuid(),'sevt_history_'||i||kind,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,
 'span.model_request_'||kind,CASE WHEN kind='end' THEN $2::jsonb||jsonb_build_object('model_request_start_id','sevt_history_'||i||'start') ELSE '{"model":"priced"}'::jsonb END,
 processed_at,created_at,0 FROM session_events CROSS JOIN generate_series(1,$3) i CROSS JOIN (VALUES ('start'),('end')) k(kind)
 WHERE uuid=$1`, ref.UUID, meteringPayload(-1, false), history)
			execClaimTest(t, ctx, database, `ANALYZE session_events`)
			r := meteringReplay{budgetHarnessReplay: budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}}
			if _, err := r.limit(1000000); err != nil {
				t.Fatal(err)
			}
			r.measureLedgerPath(history, n)
			for _, clients := range []int{1, 8} {
				r.measureLedgerContention(history, n, clients)
			}
		})
	}
}

func (r *meteringReplay) measureLedgerPath(history, n int) {
	t := r.t
	ctx := t.Context()
	ref := r.initial.Ref
	var starts, ends, reads, scans []time.Duration
	for i := -3; i < n; i++ {
		start := r.event("span.model_request_start", `{"model":"priced"}`)
		payload := meteringPayload(-1, true)
		end := r.event("span.model_request_end", payload[:len(payload)-1]+fmt.Sprintf(`,"model_request_start_id":%q}`, start.ExternalID))
		r.firstEnd = end
		if _, err := r.store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID); err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		_, err := r.store.RecordHarnessModelEvents(ctx, r.initial, r.claim.CodeSession, HarnessModelStart, []SessionEvent{start}, nil)
		afterStart := time.Now()
		if err != nil {
			t.Fatal(err)
		}
		if err = r.settle(); err != nil {
			t.Fatal(err)
		}
		afterEnd := time.Now()
		totals, err := r.store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
		afterRead := time.Now()
		if err != nil || totals.InputTokens != int64(history+1)*1000 || totals.ModelCostUSD != fmt.Sprintf("%.6f", float64(history+1)/100) {
			t.Fatalf("history=%d totals=%+v err=%v", history, totals, err)
		}
		full, err := sumUsageTotals(ctx, r.store.mapperDB, usageTotalsParams(ref.WorkspaceUUID, harnessControlSessionID, ""))
		afterScan := time.Now()
		full.ActiveSeconds = totals.ActiveSeconds
		if err != nil || full != totals {
			t.Fatalf("history=%d incremental=%+v full=%+v err=%v", history, totals, full, err)
		}
		if i >= 0 {
			scans = append(scans, afterScan.Sub(afterRead))
			starts = append(starts, afterStart.Sub(before))
			ends = append(ends, afterEnd.Sub(afterStart))
			reads = append(reads, afterRead.Sub(afterEnd))
		}
		execClaimTest(t, ctx, r.database, `DELETE FROM usage_records WHERE workspace_uuid=$1 AND source='managed_agents' AND attempt_id=$2`, ref.WorkspaceUUID, end.ExternalID)
		execClaimTest(t, ctx, r.database, `DELETE FROM session_events WHERE session_uuid=$1 AND uuid IN ($2,$3)`, ref.SessionUUID, start.UUID, end.UUID)
		if i+1 < n {
			r.claim, err = r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, uuid.NewString(), time.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			r.initial = r.claim.Lease
		}
	}
	logLedgerSamples(t, history, "start", 1, starts)
	logLedgerSamples(t, history, "defer", 1, ends)
	logLedgerSamples(t, history, "sum", 1, reads)
	logLedgerSamples(t, history, "scan", 1, scans)
}

type ledgerGateSample struct {
	total, lock, check time.Duration
	err                error
}

func (r *meteringReplay) measureLedgerContention(history, n, clients int) {
	t := r.t
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan ledgerGateSample, clients)
	var totals, locks, checks []time.Duration
	for round := -3; round < n; round++ {
		ready := make(chan struct{}, clients)
		start := make(chan struct{})
		for range clients {
			go func() {
				ready <- struct{}{}
				<-start
				var sample ledgerGateSample
				begin := time.Now()
				sample.err = r.store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
					beforeLock := time.Now()
					session, err := lockSessionForEvents(ctx, NewSessionMapper(tx), r.initial.Ref.WorkspaceUUID, harnessControlSessionID)
					sample.lock = time.Since(beforeLock)
					if err != nil {
						return err
					}
					beforeCheck := time.Now()
					err = checkHarnessModelBudget(ctx, tx, session)
					sample.check = time.Since(beforeCheck)
					return err
				})
				sample.total = time.Since(begin)
				results <- sample
			}()
		}
		for range clients {
			<-ready
		}
		close(start)
		for range clients {
			sample := <-results
			if sample.err != nil {
				t.Fatal(sample.err)
			}
			if round < 0 {
				continue
			}
			totals = append(totals, sample.total)
			locks = append(locks, sample.lock)
			checks = append(checks, sample.check)
		}
	}
	logLedgerSamples(t, history, "gate", clients, totals)
	logLedgerSamples(t, history, "lock_query", clients, locks)
	logLedgerSamples(t, history, "check", clients, checks)
}

func logLedgerSamples(t *testing.T, history int, phase string, clients int, samples []time.Duration) {
	slices.Sort(samples)
	percentile := func(p int) int64 { return samples[(len(samples)*p+99)/100-1].Microseconds() }
	t.Logf("ledger history=%d phase=%s clients=%d n=%d p50_us=%d p95_us=%d p99_us=%d max_us=%d", history, phase, clients, len(samples), percentile(50), percentile(95), percentile(99), percentile(100))
}
