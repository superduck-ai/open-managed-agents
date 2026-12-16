package db

import (
	"encoding/json"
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
		wantSQLFragments:  []string{"result.workspace_uuid = $1", "result.session_external_id = $2", "result.thread_external_id = $4", "e.workspace_uuid = $5", "e.session_external_id = $6", "e.thread_external_id = $7", "agent.tool_result", "payload->>'name' = 'web_search'"},
	})
}

func TestSetUsageListCostKeepsRuntime(t *testing.T) {
	raw, err := setUsageCosts([]byte(`{"list_cost":{"amount":"0.003438","currency":"USD"},"runtime_cost_usd":"0.000046"}`), "0.003484", "0.002000", "0.001438")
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

func TestSessionUsageRollupBindings(t *testing.T) {
	d := yourbatis.DialectPostgres
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperReadRollupStatement, bound: buildSessionUsageMapperReadRollup(d, usageTotalsParams("w", "s", "")),
		wantID: "SessionUsageMapper.ReadRollup", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID"},
		wantSQLFragments:  []string{"r.session_uuid=s.uuid", "s.workspace_uuid=$1", "s.external_id=$2", "r.input_tokens IS NOT NULL", "oma_session_activity_metrics"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperSaveRollupStatement, bound: buildSessionUsageMapperSaveRollup(d, "w", "s", sessionUsageTotalsRow{}, 9),
		wantID: "SessionUsageMapper.SaveRollup", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"row.ListCostMicroCents", "row.InputTokens", "row.OutputTokens", "row.CacheReadInputTokens", "row.CacheCreationInputTokens", "row.CacheWrite5mTokens", "row.CacheWrite1hTokens", "milliseconds", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"model_request_ms=$8", "workspace_uuid=$9", "session_uuid=$10"},
	})
}
