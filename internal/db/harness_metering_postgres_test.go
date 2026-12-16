//go:build integration

package db

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
	"github.com/superduck-ai/yourbatis"
)

func meteringPayload(cost int, failed bool) string {
	if cost < 0 {
		cost = 1
	}
	return fmt.Sprintf(`{"type":"span.model_request_end","model":"priced","is_error":%t,"billing":{"list_cost":"%d.%06d","currency":"USD"},"_model_price":{"rates":{"input":"%d","output":"0"}},"model_usage":{"input_tokens":1000,"output_tokens":0}}`, failed, cost/100, (cost%100)*10000, cost*10)
}

func TestHarnessMeteringGapPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	r := budgetHarnessReplay{t: t, store: store, database: database, initial: claim.Lease}
	if _, err := r.limit(1); err != nil {
		t.Fatal(err)
	}
	start := func(c HarnessTurnClaim) error {
		_, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{r.event("span.model_request_start", `{"model":"priced"}`)}, nil)
		return err
	}
	if err := start(claim); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelError, []SessionEvent{r.event("span.model_request_end", meteringPayload(-1, true))}, nil); err != nil {
		t.Fatal(err)
	}
	next, err := store.ClaimHarnessTurn(ctx, claim.Lease.Ref, HarnessTurnDelivery{}, "second", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err = start(next); !errors.Is(err, ErrSessionBudgetReached) {
		t.Fatalf("retry after budget spent: %v", err)
	}
}

type meteringState struct {
	Phase       string `json:"phase"`
	Source      string `json:"source"`
	RolledBack  bool   `json:"rolledBack"`
	Duplicate   bool   `json:"duplicate"`
	Raised      bool   `json:"raised"`
	Denied      bool   `json:"denied"`
	Starts      int    `json:"starts"`
	Ends        int    `json:"ends"`
	Records     int    `json:"records"`
	Cents       int64  `json:"cents"`
	BudgetCents int64  `json:"budgetCents"`
}

type meteringReplay struct {
	budgetHarnessReplay
	next       HarnessTurnClaim
	firstEnd   SessionEvent
	source     string
	rolledBack bool
}

func TestHarnessTraceMetering(t *testing.T) {
	RunHarnessTraces(t, "metering", func(t *testing.T, source, data []byte) error {
		r := meteringReplay{budgetHarnessReplay: budgetHarnessReplay{t: t}}
		return harnesstrace.Replay("metering", source, data, r.apply, r.observe)
	})
}

func (r *meteringReplay) race(pair [2]string) (bool, error) {
	if pair != [2]string{"retry", "raiseLimit"} && pair != [2]string{"duplicate", "finish"} {
		return false, fmt.Errorf("invalid metering race %v", pair)
	}
	a, b := raceHarnessActions(func() error { return r.apply(harnesstrace.Command{Op: pair[0]}) }, func() error { return r.apply(harnesstrace.Command{Op: pair[1]}) })
	return pair[0] == "retry" && r.source == "premium" && !r.denied, errors.Join(a, b)
}

func (r *meteringReplay) settle() error {
	retry := &HarnessLLMRetryState{TurnUUID: r.initial.Ref.UUID, StepNumber: r.claim.StepNumber, Provider: "test", PolicyKey: "test", RetryID: "paid", Retry: 1}
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), r.initial, r.claim.CodeSession, HarnessModelDeferRetry, []SessionEvent{r.firstEnd}, &HarnessModelCompletion{DeferredRetry: retry})
	return err
}

func (r *meteringReplay) apply(cmd harnesstrace.Command) error {
	ctx := r.t.Context()
	switch cmd.Op {
	case "init":
		_, r.database, r.store, r.claim = newHarnessControlTurn(r.t)
		r.initial = r.claim.Lease
		if _, err := r.limit(50); err != nil {
			return err
		}
		return r.start(r.claim)
	case "rollback":
		event := r.event("span.model_request_end", meteringPayload(100, true))
		err := hideHarnessCommit(r.t, r.store, false, func(tx yourbatis.Executor) error {
			_, err := recordHarnessEventsTx(ctx, tx, r.initial, r.claim.CodeSession, HarnessModelError, []SessionEvent{event}, nil, r.store.RuntimeUSDPerHour())
			return err
		})
		if err != errHiddenHarnessCommit {
			return fmt.Errorf("rollback: %w", err)
		}
		r.rolledBack = true
	case "premium", "free", "standard":
		cost := map[string]int{"premium": 100, "free": 0, "standard": -1}[cmd.Op]
		r.source = cmd.Op
		r.firstEnd = r.event("span.model_request_end", meteringPayload(cost, true))
		return r.settle()
	case "duplicate":
		err := r.settle()
		if !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("duplicate settlement: %v", err)
		}
		r.duplicate = true
	case "raiseLimit":
		_, err := r.limit(200)
		return err
	case "retry":
		c, err := r.store.ClaimHarnessTurn(ctx, r.initial.Ref, HarnessTurnDelivery{}, "second", time.Now().Add(time.Minute))
		if err != nil {
			return err
		}
		if c.LLMRetry == nil || c.LLMRetry.RetryID != "paid" || c.Lease.Epoch <= r.initial.Epoch {
			return errors.New("lost retry identity or epoch")
		}
		r.next = c
		err = r.start(c)
		if errors.Is(err, ErrSessionBudgetReached) {
			r.denied = true
			return nil
		}
		return err
	case "resume":
		return r.start(r.next)
	case "finish":
		event := r.event("span.model_request_end", meteringPayload(-1, false))
		_, err := r.store.RecordHarnessModelEvents(ctx, r.next.Lease, r.next.CodeSession, HarnessModelEnd, []SessionEvent{event}, &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Text: "done"}})
		return err
	default:
		return fmt.Errorf("unknown metering op %s", cmd.Op)
	}
	return nil
}

func (r *meteringReplay) start(c HarnessTurnClaim) error {
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{r.event("span.model_request_start", `{"model":"priced"}`)}, nil)
	return err
}

func (r *meteringReplay) observe() (meteringState, error) {
	ctx := r.t.Context()
	ref := r.initial.Ref
	s := meteringState{Source: r.source, RolledBack: r.rolledBack, Duplicate: r.duplicate, Denied: r.denied}
	_, phase, err := r.store.HarnessTurnTask(ctx, ref)
	if err != nil {
		return s, err
	}
	s.Phase = phase
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='span.model_request_start'),
 count(*) FILTER(WHERE event_type='span.model_request_end') FROM session_events WHERE session_uuid=$1`, ref.SessionUUID).Scan(&s.Starts, &s.Ends)
	if err != nil {
		return s, err
	}
	if s.Denied && s.Starts == 1 && phase == "running" {
		s.Phase = "blocked"
	}
	err = r.database.QueryRowContext(ctx, `SELECT budget->'max_list_cost'->>'amount'='200' FROM sessions WHERE uuid=$1`, ref.SessionUUID).Scan(&s.Raised)
	if err != nil {
		return s, err
	}
	now := time.Now().UTC()
	rows, err := r.store.ListModelUsage(ctx, UsageQuery{OrganizationUUID: ref.OrganizationUUID, WorkspaceUUIDs: []string{ref.WorkspaceUUID}, Timezone: "UTC", Start: now.Add(-time.Hour), End: now.Add(time.Hour), AsOf: now.Add(time.Minute), SessionID: harnessControlSessionID})
	if err != nil {
		return s, err
	}
	s.Records = len(rows)
	for _, row := range rows {
		amount, ok := new(big.Rat).SetString(row.ModelCostUSD)
		if !ok || amount.Cmp(big.NewRat(row.ModelCents, 100)) != 0 {
			return s, fmt.Errorf("analytics=%q ledger=%d", row.ModelCostUSD, row.ModelCents)
		}
		s.Cents += row.ModelCents
	}
	totals, err := r.store.SumSessionUsageTotals(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil {
		return s, err
	}
	amount, ok := new(big.Rat).SetString(totals.ModelCostUSD)
	if !ok || totals.InputTokens != int64(s.Ends)*1000 {
		return s, fmt.Errorf("usage=%s tokens=%d", totals.ModelCostUSD, totals.InputTokens)
	}
	amount.Mul(amount, big.NewRat(100, 1))
	if !amount.IsInt() {
		return s, fmt.Errorf("unexpected fractional cents %s", amount)
	}
	s.BudgetCents = amount.Num().Int64()
	return s, nil
}

func TestHarnessModelRetryPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	r := budgetHarnessReplay{t: t, store: store, database: database, claim: c, initial: c.Lease}
	ref := c.Lease.Ref
	check := func(lease HarnessTurnLease, want error) {
		t.Helper()
		if err := store.CheckHarnessModelRetry(ctx, lease, c.CodeSession); !errors.Is(err, want) {
			t.Fatalf("retry: %v want %v", err, want)
		}
	}
	check(c.Lease, ErrWorkerEpochMismatch)
	session, err := r.limit(1)
	if err != nil {
		t.Fatal(err)
	}
	start := r.event("span.model_request_start", `{"model":"priced"}`)
	if _, err = store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	stale := c.Lease
	stale.Epoch++
	check(stale, ErrWorkerEpochMismatch)
	check(c.Lease, nil)
	check(c.Lease, nil)
	execClaimTest(t, ctx, database, `INSERT INTO session_events(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,event_type,payload,processed_at,created_at,thread_seq)
 SELECT gen_random_uuid(),'sevt_parallel',organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,
 'span.model_request_end',$2,processed_at,created_at,0 FROM session_events WHERE uuid=$1`, ref.UUID, meteringPayload(1, false))
	check(c.Lease, ErrSessionBudgetReached)
	check(stale, ErrWorkerEpochMismatch)
	end := r.event("span.model_request_end", fmt.Sprintf(`{"is_error":true,"model_request_start_id":%q}`, start.ExternalID))
	if _, err = store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelRetryBlocked, []SessionEvent{end}, nil); err != nil {
		t.Fatal(err)
	}
	if _, state, err := store.HarnessTurnTask(ctx, ref); err != nil || state != "running" {
		t.Fatalf("blocked close state=%s err=%v", state, err)
	}
	r.transition = SessionBudgetTransition{Budget: session.Budget, ReachedAt: time.Now().UTC()}
	if err = r.apply(harnesstrace.Command{Op: "reach"}); err != nil {
		t.Fatal(err)
	}
	check(c.Lease, ErrSessionBudgetReached)
	if parked, err := store.ParkHarnessBudget(ctx, c.Lease); err != nil || !parked {
		t.Fatalf("parked=%t err=%v", parked, err)
	}
	if _, err = r.limit(2); err != nil {
		t.Fatal(err)
	}
	check(c.Lease, ErrWorkerEpochMismatch)
}

func TestHarnessModelRetryExpiryPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	start := harnessReplayEvent(c.Lease.Ref, "span.model_request_start", `{"model":"priced"}`)
	if _, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	err := expireWhileBlocked(ctx, database, c.Lease, func(ctx context.Context) error {
		return store.CheckHarnessModelRetry(ctx, c.Lease, c.CodeSession)
	})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("expired while waiting: %v", err)
	}
}
