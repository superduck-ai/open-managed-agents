//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type budgetHarnessState struct {
	Phase     string `json:"phase"`
	Capped    bool   `json:"capped"`
	Raised    bool   `json:"raised"`
	Denied    bool   `json:"denied"`
	Attempts  int    `json:"attempts"`
	Pending   bool   `json:"pending"`
	Sent      bool   `json:"sent"`
	Reclaimed bool   `json:"reclaimed"`
	Stale     bool   `json:"stale"`
	Duplicate bool   `json:"duplicate"`
	Late      bool   `json:"late"`
	Starts    int    `json:"starts"`
	Replies   int    `json:"replies"`
}

type budgetHarnessReplay struct {
	t                              *testing.T
	database                       *sql.DB
	store                          *DB
	claim                          HarnessTurnClaim
	initial                        HarnessTurnLease
	transition                     SessionBudgetTransition
	sent                           HarnessWake
	denied, stale, duplicate, late bool
}

func TestHarnessTraceBudgetHarness(t *testing.T) {
	RunHarnessTraces(t, "budgetHarness", func(t *testing.T, source, data []byte) error {
		r := budgetHarnessReplay{t: t}
		return harnesstrace.Replay("budgetHarness", source, data, r.apply, r.observe)
	})
}

func (r *budgetHarnessReplay) event(kind, payload string) SessionEvent {
	return harnessReplayEvent(r.initial.Ref, kind, payload)
}

func harnessReplayEvent(ref HarnessTurnRef, kind, payload string) SessionEvent {
	now := time.Now().UTC()
	return SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID: ref.WorkspaceUUID, SessionUUID: ref.SessionUUID, SessionExternalID: harnessControlSessionID,
		EventType: kind, Payload: json.RawMessage(payload), CreatedAt: now, ProcessedAt: now}
}

func (r *budgetHarnessReplay) session() (Session, error) {
	s, found, err := r.store.GetSession(r.t.Context(), r.initial.Ref.WorkspaceUUID, harnessControlSessionID)
	if err == nil && !found {
		return s, ErrNotFound
	}
	return s, err
}

func (r *budgetHarnessReplay) limit(amount int64) (Session, error) {
	s, err := r.session()
	if err != nil {
		return s, err
	}
	s.Budget = json.RawMessage(fmt.Sprintf(`{"type":"limit","max_list_cost":{"amount":"%d","currency":"USD"}}`, amount))
	if amount == 0 {
		now := time.Now().UTC()
		s.Budget, s.BudgetRemovedAt = nil, &now
	}
	s.BudgetReachedAt = nil
	updated, _, err := r.store.UpdateSession(r.t.Context(), s, r.event("session.updated", `{"type":"session.updated"}`), amount)
	return updated, err
}

func (r *budgetHarnessReplay) deliver(input string) (HarnessTurnClaim, error) {
	return r.store.ClaimHarnessTurn(r.t.Context(), r.initial.Ref, HarnessTurnDelivery{InputUUID: input}, uuid.NewString(), time.Now().Add(time.Minute))
}

func (r *budgetHarnessReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		_, r.database, r.store, r.claim = newHarnessControlTurn(r.t)
		r.initial = r.claim.Lease
		s, err := r.limit(1)
		r.transition = SessionBudgetTransition{Budget: s.Budget, ReachedAt: time.Now().UTC()}
		return err
	case "reach", "lateCap":
		r.late = c.Op == "lateCap"
		events := []SessionEvent{
			r.event("session.thread_status_idle", `{"type":"session.thread_status_idle","stop_reason":{"type":"budget_reached"}}`),
			r.event("session.usage", `{"type":"session.usage"}`),
			r.event("session.status_idle", `{"type":"session.status_idle","stop_reason":{"type":"budget_reached"}}`),
		}
		changes, err := r.store.AppendSessionBudgetReachedEvents(ctx, r.initial.Ref.WorkspaceUUID, harnessControlSessionID, events, r.transition)
		if err == nil && r.late && len(changes.Events) != 0 {
			return errors.New("obsolete budget emitted events")
		}
		return err
	case "start":
		_, err := r.store.RecordHarnessModelEvents(ctx, r.claim.Lease, r.claim.CodeSession, HarnessModelStart, []SessionEvent{r.event("span.model_request_start", `{"model":"priced"}`)}, nil)
		if errors.Is(err, ErrSessionBudgetReached) {
			r.denied = true
			return nil
		}
		return err
	case "raiseLimit":
		_, err := r.limit(100)
		return err
	case "park":
		parked, err := r.store.ParkHarnessBudget(ctx, r.initial)
		if err != nil {
			return err
		}
		session, err := r.session()
		if parked != (session.BudgetReachedAt != nil) {
			return fmt.Errorf("unexpected park result %t", parked)
		}
		r.denied = false
		return err
	case "stalePark":
		if parked, err := r.store.ParkHarnessBudget(ctx, r.initial); parked || !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("stale park=%t: %v", parked, err)
		}
		r.stale = true
	case "publish":
		wakes, err := r.store.ListReadyHarnessInputs(ctx, 10)
		if err != nil || len(wakes) != 1 || wakes[0].Kind != HarnessBudgetResumed || wakes[0].InputUUID == "" || wakes[0].InputUUID == r.initial.Ref.UUID {
			return fmt.Errorf("budget wake: %+v %v", wakes, err)
		}
		r.sent = wakes[0]
		return r.store.MarkHarnessInputPublished(ctx, r.sent)
	case "redeliver":
		claim, err := r.deliver(r.initial.Ref.UUID)
		session, readErr := r.session()
		if readErr != nil {
			return readErr
		}
		if session.BudgetReachedAt != nil {
			if err != nil || claim.State != HarnessWaitingBudget {
				return fmt.Errorf("parked delivery state=%s: %v", claim.State, err)
			}
		} else if !errors.Is(err, ErrInvalidState) {
			return fmt.Errorf("old delivery state=%s: %v", claim.State, err)
		}
		r.duplicate = true
	case "claim":
		ref := r.initial.Ref
		if r.sent.Kind != "" {
			ref.UUID = r.sent.InputUUID
			task, found, err := r.store.HarnessResumeWork(ctx, ref, r.sent.Kind)
			if err != nil || !found || task.Ref.UUID != r.initial.Ref.UUID {
				return fmt.Errorf("resume found=%t task=%+v: %v", found, task, err)
			}
		} else {
			recovery, err := recoveryTestDelivery(ctx, r.store, ref)
			if err != nil {
				return err
			}
			ref.UUID = recovery.InputUUID
		}
		claim, err := r.deliver(ref.UUID)
		if err != nil {
			return err
		}
		r.claim = claim
	case "commit":
		_, err := r.store.RecordHarnessModelEvents(ctx, r.claim.Lease, r.claim.CodeSession, HarnessModelEnd, []SessionEvent{r.event("agent.message", `{"content":[{"type":"text","text":"done"}]}`)}, &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Text: "done"}})
		return err
	default:
		return errors.New("unknown budget operation")
	}
	return nil
}

func (r *budgetHarnessReplay) observe() (budgetHarnessState, error) {
	ctx := r.t.Context()
	ref := r.initial.Ref
	s := budgetHarnessState{Denied: r.denied, Stale: r.stale, Duplicate: r.duplicate, Late: r.late, Sent: r.sent.Kind != ""}
	session, err := r.session()
	if err != nil {
		return s, err
	}
	s.Capped = session.BudgetReachedAt != nil
	s.Raised = string(session.Budget) != string(r.transition.Budget)
	row, found, err := NewCloudHarnessMapper(r.store.mapperDB).Find(ctx, ref)
	if err != nil || !found {
		return s, fmt.Errorf("turn found=%t: %v", found, err)
	}
	s.Phase, s.Attempts, s.Reclaimed = row.State, row.Attempts, row.WorkerEpoch > r.initial.Epoch
	wakes, err := r.store.ListReadyHarnessInputs(ctx, 10)
	if err != nil || len(wakes) > 1 {
		return s, fmt.Errorf("wake count %d: %v", len(wakes), err)
	}
	s.Pending = len(wakes) == 1
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='span.model_request_start'),count(*) FILTER(WHERE event_type='agent.message') FROM session_events WHERE session_uuid=$1`, ref.SessionUUID).Scan(&s.Starts, &s.Replies)
	return s, err
}

func TestHarnessBudgetConcurrentPostgres(t *testing.T) {
	for _, amount := range []int64{0, 100} {
		t.Run(fmt.Sprintf("limit%d", amount), func(t *testing.T) { raceHarnessBudget(t, amount) })
	}
}

func raceHarnessBudget(t *testing.T, amount int64) {
	r := budgetHarnessReplay{t: t}
	run := func(ops ...string) {
		t.Helper()
		for _, op := range ops {
			if err := r.apply(harnesstrace.Command{Op: op}); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
		}
	}
	run("init", "reach", "start")
	if !r.denied {
		t.Fatal("budget did not block model start")
	}
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		<-start
		_, err := r.limit(amount)
		result <- err
	}()
	close(start)
	parked, parkErr := r.store.ParkHarnessBudget(t.Context(), r.initial)
	if raiseErr := <-result; raiseErr != nil || parkErr != nil {
		t.Fatalf("park=%v raise=%v", parkErr, raiseErr)
	}
	r.denied = false
	s, err := r.observe()
	if err != nil || s.Phase != "pending" || s.Capped || !s.Raised || s.Pending != parked || s.Attempts != 0 || s.Starts != 0 {
		t.Fatalf("after race %+v: %v", s, err)
	}
	if parked {
		run("publish")
	}
	run("claim", "stalePark", "start")
	session, err := r.session()
	if err != nil || session.Status != "running" {
		t.Fatalf("resumed status=%s: %v", session.Status, err)
	}
	run("commit")
	s, err = r.observe()
	if err != nil || s.Phase != "completed" || s.Attempts != 1 || s.Starts != 1 || s.Replies != 1 {
		t.Fatalf("after retry %+v: %v", s, err)
	}
}
