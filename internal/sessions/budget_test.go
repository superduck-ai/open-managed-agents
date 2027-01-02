package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestParseBudgetInput(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantBudget  bool
		wantRemoved bool
		wantErr     bool
	}{
		{name: "absent", raw: "", wantBudget: false, wantRemoved: false},
		{name: "null removes", raw: "null", wantBudget: false, wantRemoved: true},
		{name: "valid", raw: `{"type":"limit","max_list_cost":{"amount":"2500","currency":"USD"}}`, wantBudget: true},
		{name: "invalid", raw: `{"type":"limit","max_list_cost":{"amount":"0"}}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			budget, removed, err := ParseBudgetInput(json.RawMessage(test.raw))
			if test.wantErr {
				if err == nil {
					t.Fatalf("ParseBudgetInput(%s) = no error, want error", test.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseBudgetInput(%s) error = %v", test.raw, err)
			}
			if (budget != nil) != test.wantBudget {
				t.Fatalf("budget present = %v, want %v", budget != nil, test.wantBudget)
			}
			if removed != test.wantRemoved {
				t.Fatalf("removed = %v, want %v", removed, test.wantRemoved)
			}
		})
	}
}

func TestBudgetGate(t *testing.T) {
	for _, eventType := range []string{"user.tool_confirmation", "user.tool_result", "user.custom_tool_result", "user.interrupt"} {
		if err := budgetGate(eventType); err != nil {
			t.Fatalf("budgetGate(%s) = %v, want nil", eventType, err)
		}
	}
	if err := budgetGate("user.message"); err == nil {
		t.Fatal("budgetGate(user.message) = nil, want error")
	}
}

func TestFilterEventsAtBudgetCap(t *testing.T) {
	inputs := []json.RawMessage{
		json.RawMessage(`{"type":"user.tool_result","tool_use_id":"tool_1"}`),
		json.RawMessage(`{"type":"user.interrupt"}`),
		json.RawMessage(`{"type":"user.custom_tool_result"}`),
	}
	filtered, err := filterEventsAtBudgetCap(inputs)
	if err != nil {
		t.Fatalf("filterEventsAtBudgetCap error = %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("len(filtered) = %d, want 2 (interrupt dropped)", len(filtered))
	}

	if _, err := filterEventsAtBudgetCap([]json.RawMessage{json.RawMessage(`{"type":"user.message"}`)}); err == nil {
		t.Fatal("non-settlement event accepted, want budget gate error")
	}
	if _, err := filterEventsAtBudgetCap([]json.RawMessage{json.RawMessage(`"not-an-object"`)}); err == nil {
		t.Fatal("non-object event accepted, want error")
	}
}

func TestSessionUsageJSON(t *testing.T) {
	totals := db.SessionUsageTotals{ListCostUSD: "25.000000", InputTokens: 100, OutputTokens: 50}
	usage := sessionUsageJSON(totals, json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"2500","currency":"USD"}}`))
	var parsed map[string]any
	if err := json.Unmarshal(usage, &parsed); err != nil {
		t.Fatalf("usage json invalid: %v", err)
	}
	if _, ok := parsed["cache_creation_input_tokens"]; ok {
		t.Fatal("cache_creation_input_tokens belongs to model requests, not session usage")
	}
	listCost, ok := parsed["list_cost"].(map[string]any)
	if !ok || listCost["amount"] != "25.000000" || listCost["currency"] != "USD" {
		t.Fatalf("list_cost = %v, want amount 25.000000 USD", parsed["list_cost"])
	}
	budget, ok := parsed["budget"].(map[string]any)
	if !ok || budget["type"] != "limit" {
		t.Fatalf("budget = %v, want echoed budget object", parsed["budget"])
	}

	usageNoBudget := sessionUsageJSON(totals, nil)
	var parsedNoBudget map[string]any
	if err := json.Unmarshal(usageNoBudget, &parsedNoBudget); err != nil {
		t.Fatalf("usage json invalid: %v", err)
	}
	budgetValue, has := parsedNoBudget["budget"]
	if !has || budgetValue != nil {
		t.Fatalf("budget = %v (present=%v), want explicit null without a configured budget", budgetValue, has)
	}
	if parsedNoBudget["list_cost"].(map[string]any)["amount"] != "25.000000" || parsedNoBudget["model_cost_usd"] != "0.000000" || parsedNoBudget["tool_cost_usd"] != "0.000000" {
		t.Fatalf("cost fields = list %v model %v tool %v", parsedNoBudget["list_cost"], parsedNoBudget["model_cost_usd"], parsedNoBudget["tool_cost_usd"])
	}

	withRuntime := totals
	withRuntime.RuntimeCostUSD = "0.025451"
	usageWithRuntime := sessionUsageJSON(withRuntime, nil)
	var parsedRuntime map[string]any
	if err := json.Unmarshal(usageWithRuntime, &parsedRuntime); err != nil {
		t.Fatalf("usage json invalid: %v", err)
	}
	if parsedRuntime["runtime_cost_usd"] != "0.025451" {
		t.Fatalf("runtime_cost_usd = %v", parsedRuntime["runtime_cost_usd"])
	}
	if parsedRuntime["list_cost"].(map[string]any)["amount"] != "25.000000" {
		t.Fatalf("list_cost.amount = %v, want 25.000000", parsedRuntime["list_cost"])
	}
}

func TestSessionCostReachedUsesSixDecimalDollars(t *testing.T) {
	if sessionCostReached(db.SessionUsageTotals{ListCostUSD: "0.009999"}, 1) {
		t.Fatal("0.009999 reached a 1 cent budget")
	}
	if !sessionCostReached(db.SessionUsageTotals{ListCostUSD: "0.010000"}, 1) {
		t.Fatal("0.010000 did not reach a 1 cent budget")
	}
	if !sessionCostReached(db.SessionUsageTotals{ListCostUSD: "bad"}, 1) {
		t.Fatal("unreadable spend was treated as under budget")
	}
	if sessionCostReached(db.SessionUsageTotals{}, 1) {
		t.Fatal("empty spend reached a budget")
	}
}

type fakeBudgetStore struct {
	session              db.Session
	totals               db.SessionUsageTotals
	failBudgetTransition bool
	usageUpdates         int
	updatedAtBumps       int
	budgetTransitions    int
}

func (f *fakeBudgetStore) GetSessionCore(context.Context, string, string) (db.Session, bool, error) {
	return f.session, true, nil
}

func (f *fakeBudgetStore) SyncSessionUsage(_ context.Context, _, _ string, buildUsage func(db.SessionUsageTotals, json.RawMessage) json.RawMessage) (db.Session, db.SessionUsageTotals, json.RawMessage, bool, error) {
	usage := buildUsage(f.totals, f.session.Budget)
	f.usageUpdates++
	if !bytes.Equal(f.session.Usage, usage) {
		f.session.Usage = bytes.Clone(usage)
		f.session.UpdatedAt = f.session.UpdatedAt.Add(time.Second)
		f.updatedAtBumps++
	}
	return f.session, f.totals, usage, true, nil
}

func (f *fakeBudgetStore) AppendSessionBudgetReachedEvents(_ context.Context, _, _ string, events []db.SessionEvent, transition db.SessionBudgetTransition) (db.SessionEventChanges, error) {
	if f.failBudgetTransition {
		return db.SessionEventChanges{}, errors.New("transient budget write error")
	}
	f.budgetTransitions++
	reached := transition.ReachedAt
	f.session.BudgetReachedAt = &reached
	return db.SessionEventChanges{Events: events}, nil
}

func TestPublishCodeSessionEventsBudgetRetryRecoveryAndSettledReplay(t *testing.T) {
	initialUpdatedAt := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeBudgetStore{
		session: db.Session{
			UUID:             "11111111-1111-4111-8111-111111111111",
			ExternalID:       "sesn_budget_retry",
			OrganizationUUID: "org_1",
			WorkspaceUUID:    "ws_1",
			Status:           "running",
			Budget:           json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"100","currency":"USD"}}`),
			UpdatedAt:        initialUpdatedAt,
		},
		totals:               db.SessionUsageTotals{ListCostUSD: "1.500000", InputTokens: 500, OutputTokens: 200},
		failBudgetTransition: true,
	}
	inserted := false
	h := &Handler{
		eventBus:    &recordingEventBus{},
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		streams:     newStreamHub(),
		budgetStore: store,
		appendCodeEvents: func(_ context.Context, _ db.Session, events []db.SessionEvent, _ *db.CodeSessionClaim) (db.SessionEventChanges, error) {
			if inserted {
				return db.SessionEventChanges{}, nil
			}
			inserted = true
			return db.SessionEventChanges{Events: events}, nil
		},
	}
	route := codesessions.CodeSessionStreamRoute{
		CodeSessionID:     "cse_1",
		WorkspaceUUID:     "ws_1",
		SessionExternalID: "sesn_budget_retry",
	}
	payloads := []json.RawMessage{
		json.RawMessage(`{"type":"span.model_request_end","id":"req_1_end","model_request_start_id":"req_1","model_usage":{"input_tokens":500,"output_tokens":200}}`),
	}

	if err := h.publishCodeSessionEvents(t.Context(), route, payloads, nil, nil); err == nil {
		t.Fatal("first publish succeeded, want transient budget transition error")
	}
	if store.session.BudgetReachedAt != nil || store.budgetTransitions != 0 || store.updatedAtBumps != 1 {
		t.Fatalf("after failed transition: reached=%v transitions=%d bumps=%d", store.session.BudgetReachedAt, store.budgetTransitions, store.updatedAtBumps)
	}
	updatedAfterFirst := store.session.UpdatedAt

	store.failBudgetTransition = false
	if err := h.publishCodeSessionEvents(t.Context(), route, payloads, nil, nil); err != nil {
		t.Fatalf("retry publish error = %v", err)
	}
	if store.session.BudgetReachedAt == nil || store.budgetTransitions != 1 {
		t.Fatalf("retry did not complete budget transition once: reached=%v transitions=%d", store.session.BudgetReachedAt, store.budgetTransitions)
	}
	if !store.session.UpdatedAt.Equal(updatedAfterFirst) || store.updatedAtBumps != 1 {
		t.Fatalf("settled usage replay bumped updated_at: got %v (bumps=%d), want %v", store.session.UpdatedAt, store.updatedAtBumps, updatedAfterFirst)
	}

	if err := h.publishCodeSessionEvents(t.Context(), route, payloads, nil, nil); err != nil {
		t.Fatalf("settled replay error = %v", err)
	}
	if store.budgetTransitions != 1 || store.updatedAtBumps != 1 || !store.session.UpdatedAt.Equal(updatedAfterFirst) {
		t.Fatalf("settled replay re-ran transition or bumped updated_at: transitions=%d bumps=%d updatedAt=%v", store.budgetTransitions, store.updatedAtBumps, store.session.UpdatedAt)
	}
}
