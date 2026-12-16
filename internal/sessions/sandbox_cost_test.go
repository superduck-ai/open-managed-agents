package sessions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

type fakeSandboxCostReader struct {
	cost  sandboxcost.Amount
	found bool
	calls int
	page  map[string]sandboxcost.Amount
	pages [][]db.Session
}

func (f *fakeSandboxCostReader) SessionCosts(_ context.Context, sessions []db.Session) map[string]sandboxcost.Amount {
	f.pages = append(f.pages, sessions)
	return f.page
}

func (f *fakeSandboxCostReader) SessionCost(context.Context, db.Session) (sandboxcost.Amount, bool) {
	f.calls++
	return f.cost, f.found
}

func TestAddSandboxCost(t *testing.T) {
	session := db.Session{UUID: "s", ExternalID: "sesn_1"}
	t.Run("未启用时不改 usage", func(t *testing.T) {
		payload := sessionUsagePayload(db.SessionUsageTotals{ListCostUSD: "1.000000"}, nil)
		(&Handler{}).addSandboxCost(context.Background(), session, payload)
		if _, ok := payload["sandbox_cost"]; ok {
			t.Fatal("sandbox_cost added without reader")
		}
	})
	t.Run("读取失败或无沙箱时省略字段", func(t *testing.T) {
		reader := &fakeSandboxCostReader{}
		payload := sessionUsagePayload(db.SessionUsageTotals{}, nil)
		(&Handler{}).WithSandboxCosts(reader).addSandboxCost(context.Background(), session, payload)
		if _, ok := payload["sandbox_cost"]; ok || reader.calls != 1 {
			t.Fatalf("payload = %#v calls = %d", payload, reader.calls)
		}
	})
	t.Run("成功时单独输出且不影响 list_cost", func(t *testing.T) {
		reader := &fakeSandboxCostReader{found: true, cost: sandboxcost.Amount{Amount: "1.250000", Currency: "CNY", Provisional: true, AsOf: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)}}
		payload := sessionUsagePayload(db.SessionUsageTotals{ListCostUSD: "0.500000"}, nil)
		(&Handler{}).WithSandboxCosts(reader).addSandboxCost(context.Background(), session, payload)
		var usage struct {
			ListCost    map[string]string `json:"list_cost"`
			SandboxCost map[string]any    `json:"sandbox_cost"`
		}
		if err := json.Unmarshal(marshalSessionUsage(payload), &usage); err != nil {
			t.Fatal(err)
		}
		if usage.ListCost["amount"] != "0.500000" || usage.ListCost["currency"] != "USD" {
			t.Fatalf("list_cost = %#v", usage.ListCost)
		}
		want := map[string]any{"amount": "1.250000", "currency": "CNY", "provisional": true, "as_of": "2026-12-09T08:00:00Z"}
		for key, value := range want {
			if usage.SandboxCost[key] != value {
				t.Fatalf("sandbox_cost = %#v", usage.SandboxCost)
			}
		}
	})
	t.Run("持久化的 usage 投影不含 sandbox_cost", func(t *testing.T) {
		if strings.Contains(string(sessionUsageJSON(db.SessionUsageTotals{}, nil)), "sandbox_cost") {
			t.Fatal("stored usage contains sandbox_cost")
		}
	})
}

func TestAddPageSandboxCosts(t *testing.T) {
	sessions := []db.Session{{UUID: "s1", ExternalID: "sesn_1"}, {UUID: "s2", ExternalID: "sesn_2"}}
	listResponses := func() []sessionResponse {
		return []sessionResponse{
			{ID: "sesn_1", Usage: json.RawMessage(`{"list_cost":{"amount":"0.100000","currency":"USD"},"input_tokens":3}`)},
			{ID: "sesn_2", Usage: json.RawMessage(`{"list_cost":{"amount":"0.000000","currency":"USD"}}`)},
		}
	}
	t.Run("未启用时不改列表", func(t *testing.T) {
		responses := listResponses()
		(&Handler{}).addPageSandboxCosts(context.Background(), sessions, responses)
		if strings.Contains(string(responses[0].Usage), "sandbox_cost") {
			t.Fatalf("usage = %s", responses[0].Usage)
		}
	})
	t.Run("整页一次读取并只给有金额的行加字段", func(t *testing.T) {
		reader := &fakeSandboxCostReader{page: map[string]sandboxcost.Amount{
			"s1": {Amount: "0.420000", Currency: "CNY", Provisional: true, AsOf: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)},
		}}
		responses := listResponses()
		(&Handler{}).WithSandboxCosts(reader).addPageSandboxCosts(context.Background(), sessions, responses)
		if len(reader.pages) != 1 || len(reader.pages[0]) != 2 || reader.calls != 0 {
			t.Fatalf("pages = %v calls = %d", reader.pages, reader.calls)
		}
		var usage struct {
			ListCost    map[string]string  `json:"list_cost"`
			InputTokens int                `json:"input_tokens"`
			SandboxCost sandboxCostPayload `json:"sandbox_cost"`
		}
		if err := json.Unmarshal(responses[0].Usage, &usage); err != nil {
			t.Fatal(err)
		}
		want := sandboxCostPayload{Amount: "0.420000", Currency: "CNY", Provisional: true, AsOf: "2026-12-09T08:00:00Z"}
		if usage.SandboxCost != want || usage.ListCost["amount"] != "0.100000" || usage.InputTokens != 3 {
			t.Fatalf("usage = %s", responses[0].Usage)
		}
		if strings.Contains(string(responses[1].Usage), "sandbox_cost") {
			t.Fatalf("row without cost = %s", responses[1].Usage)
		}
	})
}
