//go:build integration

package db

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessLLMShadowPostgres(t *testing.T) {
	ctx, sqlDB, store, c := newHarnessControlTurn(t)
	r := budgetHarnessReplay{t: t, store: store, database: sqlDB, initial: c.Lease}
	if _, err := r.limit(1); err != nil {
		t.Fatal(err)
	}
	ref := c.Lease.Ref
	ref.ThreadUUID = ref.EffectiveThreadUUID()
	a := HarnessLLMAttempt{UUID: uuid.NewString(), OperationUUID: uuid.NewString(), Ref: ref, Epoch: c.Lease.Epoch, StartID: "same", Model: "priced", Price: &billing.ModelPrice{Rates: &billing.Rates{Input: new("1000"), Output: new("1000"), CacheRead: new("500")}}}
	check := func(cost string, pending, estimated int) {
		t.Helper()
		var matches bool
		err := sqlDB.QueryRowContext(ctx, `SELECT cost_usd=$1 AND pending=$2 AND estimated=$3 FROM harness_token_totals WHERE session_uuid=$4`, cost, pending, estimated, ref.SessionUUID).Scan(&matches)
		if err != nil || !matches {
			t.Fatalf("want %s pending=%d estimated=%d err=%v", cost, pending, estimated, err)
		}
	}
	if err := store.ArmHarnessLLM(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := store.ArmHarnessLLM(ctx, a); !errors.Is(err, ErrInvalidState) {
		t.Fatal("duplicate arm", err)
	}
	estimate := HarnessLLMEvidence{Interrupted: true, Usage: billing.Usage{InputTokens: new(int64(20)), CacheReadTokens: new(int64(2))}}
	foreign := a
	foreign.Ref.WorkspaceUUID = uuid.NewString()
	if err := store.ObserveHarnessLLM(ctx, foreign, estimate); !errors.Is(err, ErrInvalidState) {
		t.Fatal("foreign evidence", err)
	}
	invalid := estimate
	invalid.Usage.InputTokens = new(int64(-1))
	if err := store.ObserveHarnessLLM(ctx, a, invalid); err == nil {
		t.Fatal("negative tokens")
	}
	check("0", 1, 0)
	if err := store.ObserveHarnessLLM(ctx, a, estimate); err != nil {
		t.Fatal(err)
	}
	check("0.021", 0, 1)
	confirm := HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(20)), OutputTokens: new(int64(9)), CacheReadTokens: new(int64(2))}}
	a.Price.Rates.Input = new("500")
	results := make(chan error, 8)
	for range 8 {
		go func() { results <- store.ObserveHarnessLLM(ctx, a, confirm) }()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ObserveHarnessLLM(ctx, a, estimate); !errors.Is(err, ErrInvalidState) {
		t.Fatal("stale estimate", err)
	}
	conflict := confirm
	conflict.Usage.InputTokens = new(int64(990))
	if err := store.ObserveHarnessLLM(ctx, a, conflict); !errors.Is(err, ErrInvalidState) {
		t.Fatal("conflict", err)
	}
	check("0.03", 0, 0)
	a.Price.Rates.Input = new("1000")
	var starts, ends []time.Duration
	for i := -3; i < 100; i++ {
		b := a
		b.UUID = uuid.NewString()
		start := time.Now()
		if err := store.ArmHarnessLLM(ctx, b); err != nil {
			t.Fatal(err)
		}
		mid := time.Now()
		if err := store.ObserveHarnessLLM(ctx, b, conflict); err != nil {
			t.Fatal(err)
		}
		if i >= 0 {
			starts = append(starts, mid.Sub(start))
			ends = append(ends, time.Since(mid))
		}
	}
	check("103.03", 0, 0)
	if _, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{r.event("span.model_request_start", `{"model":"priced"}`)}, nil); err != nil {
		t.Fatalf("shadow affected live budget: %v", err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelError, []SessionEvent{r.event("span.model_request_end", meteringPayload(-1, true))}, nil); err != nil {
		t.Fatal(err)
	}
	totals, err := store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil || totals.ModelCostUSD != "0.010000" {
		t.Fatalf("live totals=%+v err=%v", totals, err)
	}
	check("103.03", 0, 0)
	logLedgerSamples(t, 0, "shadow_arm", 1, starts)
	logLedgerSamples(t, 0, "shadow_observe", 1, ends)
}

func TestHarnessCostRollupPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	ref := c.Lease.Ref
	r := budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease}
	if _, err := r.limit(2); err != nil {
		t.Fatal(err)
	}
	check := func(expected string, denied bool) {
		t.Helper()
		err := store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
			s, err := lockSessionForEvents(ctx, NewSessionMapper(tx), ref.WorkspaceUUID, harnessControlSessionID)
			if err != nil {
				return err
			}
			costs, err := sessionCostsTx(ctx, tx, s)
			if err != nil {
				return err
			}
			full, err := sumUsageTotals(ctx, tx, usageTotalsParams(ref.WorkspaceUUID, harnessControlSessionID, ""))
			if err != nil {
				return err
			}
			if costs.ModelCostUSD != expected || costs.ListCostUSD != full.ListCostUSD {
				return fmt.Errorf("incremental %s full %s want %s", costs.ModelCostUSD, full.ModelCostUSD, expected)
			}
			err = checkHarnessModelBudget(ctx, tx, s)
			if denied && errors.Is(err, ErrSessionBudgetReached) {
				return nil
			}
			if denied && err == nil {
				return errors.New("budget bypass")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check("0.000000", false)
	insert := func(id string) {
		execClaimTest(t, ctx, database, `INSERT INTO session_events(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,event_type,payload,processed_at,created_at,thread_seq)
 SELECT gen_random_uuid(),$2,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,
 'span.model_request_end',$3,processed_at,created_at,0 FROM session_events WHERE uuid=$1`, ref.UUID, id, meteringPayload(-1, false))
	}
	insert("sevt_first")
	check("0.010000", false)
	insert("sevt_second")
	check("0.020000", true)
	execClaimTest(t, ctx, database, `UPDATE session_events SET deleted_at=now() WHERE session_uuid=$1 AND external_id='sevt_first'`, ref.SessionUUID)
	check("0.010000", false)
	execClaimTest(t, ctx, database, `UPDATE session_events SET payload=$2 WHERE session_uuid=$1 AND external_id='sevt_second'`, ref.SessionUUID, meteringPayload(100, false))
	check("1.000000", true)
	execClaimTest(t, ctx, database, `DELETE FROM session_events WHERE session_uuid=$1 AND external_id='sevt_second'`, ref.SessionUUID)
	check("0.000000", false)
}

func TestHarnessUsageRollupPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	ref := c.Lease.Ref
	params := usageTotalsParams(ref.WorkspaceUUID, harnessControlSessionID, "")
	insert := func(id, kind, payload string, us int) {
		t.Helper()
		execClaimTest(t, ctx, database, `INSERT INTO session_events(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,event_type,payload,processed_at,created_at,thread_seq)
 SELECT gen_random_uuid(),$2,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,
 $3,$4,processed_at,created_at+$5*interval '1 microsecond',0 FROM session_events WHERE uuid=$1`, ref.UUID, id, kind, payload, us)
	}
	check := func(warm bool, tokens, ms, searches int64) {
		t.Helper()
		_, found, err := NewSessionUsageMapper(store.mapperDB).ReadRollup(ctx, params)
		if err != nil || found != warm {
			t.Fatalf("warm=%v want %v err=%v", found, warm, err)
		}
		full, err := sumUsageTotals(ctx, store.mapperDB, params)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got, err := store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
			if err != nil {
				t.Fatal(err)
			}
			got.ActiveSeconds = full.ActiveSeconds
			if got != full || got.InputTokens != tokens || got.ModelRequestMilliseconds != ms || got.WebSearchRequests != searches {
				t.Fatalf("got %+v full %+v want %d tokens %d ms %d searches", got, full, tokens, ms, searches)
			}
		}
	}
	check(false, 0, 0, 0)
	const end = `{"model_request_start_id":"sevt_late","billing":{"list_cost":"0.010000","currency":"USD"},"model_usage":{"input_tokens":"9","output_tokens":2,"cache_read_input_tokens":4,"cache_creation_input_tokens":6,"cache_creation":{"ephemeral_5m_input_tokens":"5","ephemeral_1h_input_tokens":1}}}`
	rollback := errors.New("rollback usage")
	err := store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		now := time.Now()
		_, err := NewSessionEventMapper(tx).Insert(ctx, sessionEventWriteParams{
			UUID: uuid.NewString(), ExternalID: "sevt_rollback", OrganizationUUID: ref.OrganizationUUID,
			WorkspaceUUID: ref.WorkspaceUUID, SessionUUID: ref.SessionUUID, SessionExternalID: harnessControlSessionID,
			EventType: "span.model_request_end", Payload: []byte(end), CreatedAt: now, ProcessedAt: &now,
		})
		if err != nil {
			return err
		}
		row, found, err := NewSessionUsageMapper(tx).ReadRollup(ctx, params)
		if err != nil || !found || row.InputTokens != 9 {
			return fmt.Errorf("before rollback %d tokens found=%t err=%v", row.InputTokens, found, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	check(true, 0, 0, 0)
	insert("sevt_end", "span.model_request_end", end, 1500)
	check(true, 9, 0, 0)
	insert("sevt_late", "span.model_request_start", "{}", 0)
	check(false, 9, 2, 0)
	insert("sevt_end2", "span.model_request_end", end, 2500)
	check(true, 18, 5, 0)
	insert("sevt_negative", "span.model_request_end", end, -1500)
	check(true, 27, 5, 0)
	insert("sevt_old", "span.model_request_end", `{"usage":{"input_tokens":"3","output_tokens":-2,"cache_creation":{"ephemeral_5m_input_tokens":"bad"}},"billing":{"list_cost_micro_cents":"21","list_cost":"2"}}`, 0)
	check(false, 30, 5, 0)
	execClaimTest(t, ctx, database, `UPDATE session_events SET created_at=created_at+interval '1 ms' WHERE session_uuid=$1 AND external_id='sevt_late'`, ref.SessionUUID)
	check(false, 30, 3, 0)
	execClaimTest(t, ctx, database, `UPDATE session_events SET deleted_at=now() WHERE session_uuid=$1 AND external_id='sevt_end'`, ref.SessionUUID)
	check(false, 21, 2, 0)
	execClaimTest(t, ctx, database, `DELETE FROM session_events WHERE session_uuid=$1 AND external_id='sevt_late'`, ref.SessionUUID)
	check(false, 21, 0, 0)
	insert("sevt_search", "agent.tool_use", `{"name":"web_search"}`, 0)
	insert("sevt_result", "agent.tool_result", `{"tool_use_id":"sevt_search"}`, 1)
	check(false, 21, 0, 1)
	execClaimTest(t, ctx, database, `UPDATE session_events SET payload='{"is_error":true}' WHERE session_uuid=$1 AND external_id='sevt_result'`, ref.SessionUUID)
	check(false, 21, 0, 0)
}

func TestHarnessPendingCostsPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
	a, _ := r.attempt()
	a.Ref.UUID = uuid.NewString()
	b, _ := r.attempt()
	b.Price = nil
	b.Ref.UUID = uuid.NewString()
	for _, attempt := range []HarnessLLMAttempt{a, b} {
		if err := store.ArmHarnessLLM(ctx, attempt); err != nil {
			t.Fatal(err)
		}
	}
	check := func(count int64, amount string) {
		t.Helper()
		row, err := NewHarnessLLMMapper(store.mapperDB).LockCosts(ctx, a.Ref.WorkspaceUUID, a.Ref.SessionUUID)
		if err != nil || row.Count != count || row.Amount != amount {
			t.Fatalf("count=%d amount=%q err=%v want %d %q", row.Count, row.Amount, err, count, amount)
		}
		var matches bool
		err = database.QueryRowContext(ctx, `SELECT (p.attempts,p.unpriced,p.amount)=(SELECT count(*),count(*)-count(cost_usd),coalesce(sum(cost_usd),0)
 FROM harness_llm_attempts a WHERE a.workspace_uuid=p.workspace_uuid AND a.session_uuid=p.session_uuid AND a.settlement_due IS NOT NULL)
 FROM harness_pending_costs p WHERE p.workspace_uuid=$1 AND p.session_uuid=$2`, a.Ref.WorkspaceUUID, a.Ref.SessionUUID).Scan(&matches)
		if err != nil || !matches {
			t.Fatalf("aggregate mismatch: %v", err)
		}
	}
	partial := HarnessLLMEvidence{Interrupted: true, Usage: billing.Usage{InputTokens: new(int64(1000))}}
	a.Price.Rates.Input = new("99")
	if err := store.ObserveHarnessLLM(ctx, a, partial); err != nil {
		t.Fatal(err)
	}
	check(1, "0.010000")
	full := HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(2000)), OutputTokens: new(int64(0))}}
	if err := store.ObserveHarnessLLM(ctx, a, full); err != nil {
		t.Fatal(err)
	}
	if err := store.ObserveHarnessLLM(ctx, a, partial); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("regression: %v", err)
	}
	check(1, "0.020000")
	results := make(chan error, 8)
	for range 8 {
		go func() { results <- store.ObserveHarnessLLM(ctx, b, full) }()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	check(2, "")
	session, err := r.session()
	if err != nil {
		t.Fatal(err)
	}
	err = hideHarnessCommit(t, store, false, func(tx yourbatis.Executor) error {
		n, err := recoverHarnessUsageTx(ctx, tx, session, 4)
		if err == nil && n != 2 {
			return ErrInvalidState
		}
		return err
	})
	if !errors.Is(err, errHiddenHarnessCommit) {
		t.Fatal(err)
	}
	check(2, "")
	execClaimTest(t, ctx, database, `DELETE FROM harness_llm_attempts WHERE uuid=$1`, b.UUID)
	check(1, "0.020000")
	if result, err := store.RecoverHarnessUsage(ctx, 4); err != nil || result.Settled != 1 {
		t.Fatalf("recovery %d: %v", result.Settled, err)
	}
	if err := store.ObserveHarnessLLM(ctx, a, full); err != nil {
		t.Fatal(err)
	}
	check(0, "0.000000")
}

func TestHarnessSettlementLockPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	ref := c.Lease.Ref
	r := tokenLoad{&budgetHarnessReplay{t: t, store: store, database: database, initial: c.Lease, claim: c}, true}
	if _, err := r.limit(1000); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `CREATE TABLE settlement_writes (fee numeric, tokens bigint);
 CREATE FUNCTION count_settlement_writes() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN INSERT INTO settlement_writes VALUES(NEW.model_delta,NEW.input_tokens); RETURN NULL; END; $$;
 CREATE TRIGGER settlement_counter AFTER UPDATE ON session_cost_rollups FOR EACH ROW EXECUTE FUNCTION count_settlement_writes()`)
	a, end := r.attempt()
	if err := r.persist(ctx, a); err != nil {
		t.Fatal(err)
	}
	apply := func(tx yourbatis.Executor) error {
		s, err := lockTokenSession(ctx, tx, ref.WorkspaceUUID, harnessControlSessionID)
		if err != nil {
			return err
		}
		event := end
		event.ledgerAttemptUUID = a.UUID
		_, err = insertSessionHistoryTx(ctx, tx, &s, []SessionEvent{event}, nil)
		return err
	}
	check := func(want int) {
		t.Helper()
		var count, correct int
		err := database.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE fee=0.01 AND tokens=1000) FROM settlement_writes`).Scan(&count, &correct)
		if err != nil || count != want || correct != want {
			t.Fatalf("updates=%d consistent=%d want=%d err=%v", count, correct, want, err)
		}
	}
	id := a.UUID
	a.UUID = uuid.NewString()
	if err := store.mapperDB.Transaction(ctx, apply); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("missing attempt: %v", err)
	}
	a.UUID = id
	var records int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM usage_records WHERE workspace_uuid=$1 AND attempt_id=$2`, ref.WorkspaceUUID, end.ExternalID).Scan(&records); err != nil || records != 0 {
		t.Fatalf("orphan records=%d err=%v", records, err)
	}
	check(0)
	if err := hideHarnessCommit(t, store, false, apply); !errors.Is(err, errHiddenHarnessCommit) {
		t.Fatal(err)
	}
	check(0)
	results := make(chan error, 8)
	for range 8 {
		go func() { results <- store.mapperDB.Transaction(ctx, apply) }()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	check(1)
	totals, err := store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil || totals.InputTokens != 1000 || totals.ModelCostUSD != "0.010000" {
		t.Fatalf("totals=%+v err=%v", totals, err)
	}
	execClaimTest(t, ctx, database, `UPDATE session_cost_rollups SET input_tokens=9223372036854775807 WHERE session_uuid=$1`, ref.SessionUUID)
	if timing := r.request(ctx); timing.err != nil {
		t.Fatal(timing.err)
	}
	totals, err = store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil || totals.InputTokens != 2000 || totals.ModelCostUSD != "0.020000" {
		t.Fatalf("overflow totals=%+v err=%v", totals, err)
	}
}

func TestHarnessCancelledModelEndImmutableOnRecoveryPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	ref := c.Lease.Ref
	ref.ThreadUUID = ref.EffectiveThreadUUID()
	startID := maevents.HarnessModelRequestID(c.CodeSession.ExternalID, ref.UUID, c.Lease.Epoch)
	now := time.Now().UTC()
	startEvent := SessionEvent{
		UUID: uuid.NewString(), ExternalID: startID, EventType: "span.model_request_start",
		Payload:   []byte(fmt.Sprintf(`{"id":%q,"type":"span.model_request_start","model":"priced"}`, startID)),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{startEvent}, nil); err != nil {
		t.Fatal(err)
	}
	attempt := HarnessLLMAttempt{
		UUID: uuid.NewString(), OperationUUID: uuid.NewString(), Ref: ref, Epoch: c.Lease.Epoch,
		StartID: startID, Model: "priced", Recoverable: true,
		Price: &billing.ModelPrice{Rates: &billing.Rates{Input: new("10"), Output: new("20")}},
	}
	if err := store.ArmHarnessLLM(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	interrupt := newHarnessInterruptTestEvent(nil)
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	cancelledID := startID + "_end"
	var beforePayload []byte
	if err := database.QueryRowContext(ctx, `SELECT payload FROM session_events WHERE workspace_uuid=$1 AND external_id=$2`, ref.WorkspaceUUID, cancelledID).Scan(&beforePayload); err != nil {
		t.Fatal(err)
	}
	if err := store.ObserveHarnessLLM(ctx, attempt, HarnessLLMEvidence{
		Interrupted: true,
		Usage:       billing.Usage{InputTokens: new(int64(384)), OutputTokens: new(int64(167))},
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := store.RecoverHarnessUsage(ctx, 4); err != nil || result.Settled != 1 {
		t.Fatalf("RecoverHarnessUsage = %+v, err=%v", result, err)
	}
	var afterPayload []byte
	if err := database.QueryRowContext(ctx, `SELECT payload FROM session_events WHERE workspace_uuid=$1 AND external_id=$2`, ref.WorkspaceUUID, cancelledID).Scan(&afterPayload); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforePayload, afterPayload) {
		t.Fatalf("cancelled span.model_request_end mutated: before=%s after=%s", beforePayload, afterPayload)
	}
	wantRecoveredID := maevents.StablePublicEventID(attempt.UUID, "usage") + "_end"
	var boundID string
	if err := database.QueryRowContext(ctx, `SELECT COALESCE(settlement_event_id,'') FROM harness_llm_attempts WHERE uuid=$1`, attempt.UUID).Scan(&boundID); err != nil || boundID != wantRecoveredID {
		t.Fatalf("settlement_event_id = %q, want %q, err=%v", boundID, wantRecoveredID, err)
	}
	var recoveredSeq int64
	var internalOnly string
	if err := database.QueryRowContext(ctx, `SELECT thread_seq, COALESCE(payload->>'_internal_usage_only','') FROM session_events WHERE workspace_uuid=$1 AND external_id=$2`, ref.WorkspaceUUID, wantRecoveredID).Scan(&recoveredSeq, &internalOnly); err != nil {
		t.Fatalf("recovered event query err=%v", err)
	}
	if recoveredSeq != 0 || internalOnly != "true" {
		t.Fatalf("recovered thread_seq=%d internal_only=%q, want 0 and true", recoveredSeq, internalOnly)
	}
	page, _, err := store.ListSessionEventsPage(ctx, ListSessionEventsPageParams{
		WorkspaceUUID: ref.WorkspaceUUID, SessionExternalID: harnessControlSessionID, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range page {
		if ev.ExternalID == wantRecoveredID {
			t.Fatalf("internal conflict recovery event %q leaked to public ListSessionEventsPage", wantRecoveredID)
		}
	}
	totals, err := store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil || totals.InputTokens != 384 || totals.OutputTokens != 167 {
		t.Fatalf("totals = %+v, err=%v", totals, err)
	}
}
