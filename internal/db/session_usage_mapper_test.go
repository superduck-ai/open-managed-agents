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
	budget := json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"1","currency":"USD"}}`)
	raw, err := setUsageCosts([]byte(`{"list_cost":{"amount":"0.003438","currency":"USD"},"runtime_cost_usd":"0.000046"}`), "0.003484", "0.002000", "0.001438", 1250, budget)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ListCost struct {
			Amount string `json:"amount"`
		} `json:"list_cost"`
		Budget struct {
			Type string `json:"type"`
		} `json:"budget"`
		Model   string `json:"model_cost_usd"`
		Tool    string `json:"tool_cost_usd"`
		Runtime string `json:"runtime_cost_usd"`
		ModelMS int64  `json:"model_request_milliseconds"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.ListCost.Amount != "0" || payload.Budget.Type != "limit" || payload.Model != "0.002000" || payload.Tool != "0.001438" || payload.Runtime != "0.000046" || payload.ModelMS != 1250 {
		t.Fatalf("usage = %s", raw)
	}

	rawRounded, err := setUsageCosts([]byte(`{}`), "0.013456", "0.013456", "0.000000", 42, budget)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(rawRounded, &payload) != nil || payload.ListCost.Amount != "1" || payload.Budget.Type != "limit" || payload.ModelMS != 42 {
		t.Fatalf("rounded usage = %s", rawRounded)
	}

	rawNoBudget, err := setUsageCosts([]byte(`{}`), "0.015000", "0.015000", "0.000000", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var noBudget map[string]any
	if json.Unmarshal(rawNoBudget, &noBudget) != nil || noBudget["list_cost"].(map[string]any)["amount"] != "2" || noBudget["budget"] != nil || noBudget["model_request_milliseconds"] != float64(0) {
		t.Fatalf("no-budget usage = %s", rawNoBudget)
	}
}

func TestSessionUsageActivityUsesScopedThreadStatusUnion(t *testing.T) {
	params := sessionUsageTotalsParams{WorkspaceUUID: "workspace", SessionExternalID: "session", ThreadExternalID: "thread"}
	bound := buildSessionUsageMapperSumActiveSeconds(yourbatis.DialectPostgres, params)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperSumActiveSecondsStatement, bound: bound,
		wantID: "SessionUsageMapper.SumActiveSeconds", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.ThreadExternalID",
			"params.WorkspaceUUID",
			"params.SessionExternalID",
			"params.ThreadExternalID",
			"params.WorkspaceUUID",
			"params.SessionExternalID",
			"params.ThreadExternalID",
		},
		wantSQLFragments: []string{
			"WHEN $1 = '' THEN",
			"s.activity_dirty",
			"oma_session_activity_from_threads(s.workspace_uuid, s.uuid, NOW(), s.status, s.deleted_at)",
			"t.activity_dirty OR s.activity_dirty",
			"t.activity_closed_micros",
			"oma_session_activity_metrics(s.workspace_uuid, s.uuid, NULL, NOW())",
			"oma_session_activity_metrics(s.workspace_uuid, s.uuid, $4, NOW())",
			"s.workspace_uuid = $2",
			"s.external_id = $3",
			"t.workspace_uuid = $5",
			"t.session_external_id = $6",
			"t.external_id = $7",
		},
	})
}

func TestSessionUsageRollupBindings(t *testing.T) {
	d := yourbatis.DialectPostgres
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperInsertZeroRollupStatement, bound: buildSessionUsageMapperInsertZeroRollup(d, "w", "s"),
		wantID: "SessionUsageMapper.InsertZeroRollup", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"INSERT INTO session_cost_rollups", "ON CONFLICT (workspace_uuid, session_uuid) DO NOTHING"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperReadRollupStatement, bound: buildSessionUsageMapperReadRollup(d, usageTotalsParams("w", "s", "")),
		wantID: "SessionUsageMapper.ReadRollup", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID"},
		wantSQLFragments:  []string{"r.session_uuid=s.uuid", "s.workspace_uuid=$1", "s.external_id=$2", "r.input_tokens IS NOT NULL", "s.activity_dirty", "oma_session_activity_from_threads", "oma_session_activity_metrics"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionUsageMapperSaveRollupStatement, bound: buildSessionUsageMapperSaveRollup(d, "w", "s", sessionUsageTotalsRow{}, 9),
		wantID: "SessionUsageMapper.SaveRollup", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"row.ListCostMicroCents", "row.InputTokens", "row.OutputTokens", "row.CacheReadInputTokens", "row.CacheCreationInputTokens", "row.CacheWrite5mTokens", "row.CacheWrite1hTokens", "milliseconds", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"model_request_ms=$8", "workspace_uuid=$9", "session_uuid=$10"},
	})
}

func TestSessionEventMapperFindOpenModelRequestStartsBinding(t *testing.T) {
	bound := buildSessionEventMapperFindOpenModelRequestStarts(yourbatis.DialectPostgres, "w", "s", "thread")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindOpenModelRequestStartsStatement, bound: bound,
		wantID: "SessionEventMapper.FindOpenModelRequestStarts", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadExternalID"},
		wantSQLFragments:  []string{"start_event.workspace_uuid = $1", "start_event.session_uuid = $2", "start_event.thread_external_id = $3", "start_event.event_type = 'span.model_request_start'", "end_event.event_type = 'span.model_request_end'", "ORDER BY start_event.id ASC"},
	})
}

func TestSettlementCostBindings(t *testing.T) {
	for _, thread := range []string{"", "thread"} {
		params := usageTotalsParams("workspace", "session", thread)
		names := []string{"params.WorkspaceUUID", "params.SessionExternalID"}
		if thread != "" {
			names = append(names, "params.ThreadExternalID")
		}
		args := append([]string{}, names...)
		args = append(args, "params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID", "params.ThreadExternalID")
		args = append(args, names...)
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionUsageMapperListSettlementCostsStatement, bound: buildSessionUsageMapperListSettlementCosts(yourbatis.DialectPostgres, params),
			wantID: "SessionUsageMapper.ListSettlementCosts", wantKind: yourbatis.StatementSelect, wantArgumentNames: args,
			wantSQLFragments: []string{"UNION ALL", "span.model_request_end", "web_search", "model_request_start_id"},
		})
	}
}
