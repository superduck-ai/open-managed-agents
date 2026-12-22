package sessions

import (
	"encoding/json"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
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

func TestSessionUsageIncrementCacheWrites(t *testing.T) {
	if sessionUsageIncrement(billing.Usage{}).CacheCreationInputTokens != nil {
		t.Fatal("missing cache writes became a measured zero")
	}
	cache := &billing.CacheUsage{FiveMinutes: new(int64(3)), OneHour: new(int64(2))}
	for _, tc := range []struct {
		usage billing.Usage
		want  int64
	}{
		{billing.Usage{CacheWriteTokens: new(int64(0)), CacheCreation: cache}, 0},
		{billing.Usage{CacheWriteTokens: new(int64(1000))}, 1000},
		{billing.Usage{CacheWriteTokens: new(int64(7)), CacheCreation: cache}, 7},
		{billing.Usage{CacheCreation: cache}, 5},
	} {
		got := sessionUsageIncrement(tc.usage).CacheCreationInputTokens
		if got == nil || *got != tc.want {
			t.Fatalf("cache writes = %v, want %d", got, tc.want)
		}
	}
}

func TestSessionUsageIncludesUnclassifiedCacheWrites(t *testing.T) {
	usage := sessionUsageJSON(db.SessionUsageTotals{CacheCreationInputTokens: 1000, CacheWrite5mTokens: 200}, nil)
	var parsed struct {
		Total int64 `json:"cache_creation_input_tokens"`
		Cache struct {
			FiveMinutes int64 `json:"ephemeral_5m_input_tokens"`
			OneHour     int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
	}
	if err := json.Unmarshal(usage, &parsed); err != nil || parsed.Total != 1000 || parsed.Cache.FiveMinutes != 200 || parsed.Cache.OneHour != 0 {
		t.Fatalf("cache writes = %s, error = %v", usage, err)
	}
}

func TestSessionUsageJSON(t *testing.T) {
	totals := db.SessionUsageTotals{ListCostUSD: "25.000000", InputTokens: 100, OutputTokens: 50}
	usage := sessionUsageJSON(totals, json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"2500","currency":"USD"}}`))
	var parsed map[string]any
	if err := json.Unmarshal(usage, &parsed); err != nil {
		t.Fatalf("usage json invalid: %v", err)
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
