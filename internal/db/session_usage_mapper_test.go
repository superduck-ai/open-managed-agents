package db

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestSessionUsageMapperBoundScope(t *testing.T) {
	params := sessionUsageTotalsParams{WorkspaceUUID: "workspace", SessionExternalID: "session", ThreadExternalID: "thread"}
	bound := buildSessionUsageMapperSumUsageTotals(yourbatis.DialectPostgres, params)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperSumUsageTotalsStatement, bound: bound,
		wantID: "SessionUsageMapper.SumUsageTotals", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID", "params.ThreadExternalID", "params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID"},
		wantSQLFragments:  []string{"model_request_end_count", "result.workspace_uuid = $1", "result.session_external_id = $2", "result.thread_external_id = $4", "e.workspace_uuid = $5", "e.session_external_id = $6", "e.thread_external_id = $7", "agent.tool_result", "payload->>'name' = 'web_search'"},
	})
}

func TestSetUsageListCostKeepsRuntime(t *testing.T) {
	raw, err := setUsageCosts([]byte(`{"list_cost":{"amount":"0.003438","currency":"USD"},"runtime_cost_usd":"0.000046","unpriced_model_requests":2}`), usageCosts{listCost: "0.003484", modelCost: "0.002000", toolCost: "0.001438"})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ListCost struct {
			Amount string `json:"amount"`
		} `json:"list_cost"`
		Model   string `json:"model_cost_usd"`
		Tool    string `json:"tool_cost_usd"`
		Runtime string `json:"runtime_cost_usd"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.ListCost.Amount != "0.003484" || payload.Model != "0.002000" || payload.Tool != "0.001438" || payload.Runtime != "0.000046" {
		t.Fatalf("usage = %s", raw)
	}
	if strings.Contains(string(raw), "unpriced_model_requests") {
		t.Fatalf("stale unpriced count kept: %s", raw)
	}
}

func TestSetUsageCostsMarksUnpricedModelRequests(t *testing.T) {
	raw, err := setUsageCosts([]byte(`{}`), usageCosts{listCost: "0.000000", modelCost: "0.000000", toolCost: "0.000000", unpricedModelRequests: 3})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ListCost struct {
			Amount string `json:"amount"`
		} `json:"list_cost"`
		Unpriced int64 `json:"unpriced_model_requests"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.ListCost.Amount != "0.000000" || payload.Unpriced != 3 {
		t.Fatalf("usage = %s", raw)
	}
}

func TestSessionUsageActivityUsesScopedThreadStatusUnion(t *testing.T) {
	params := sessionUsageTotalsParams{WorkspaceUUID: "workspace", SessionExternalID: "session", ThreadExternalID: "thread"}
	bound := buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, params)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperSumActiveSecondsStatement, bound: bound,
		wantID: "SessionUsageMapper.SumActiveSeconds", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.ThreadExternalID", "params.WorkspaceUUID", "params.SessionExternalID"},
		wantSQLFragments:  []string{"oma_session_activity_metrics(", "NULLIF($1, '')", "s.workspace_uuid = $2", "s.external_id = $3", "s.deleted_at IS NULL"},
	})
}
