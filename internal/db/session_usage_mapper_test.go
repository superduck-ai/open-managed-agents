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
		wantSQLFragments:  []string{"COALESCE(writes.total, writes.five_minutes + writes.one_hour)", "model_request_end_count", "result.workspace_uuid = $1", "result.session_external_id = $2", "result.thread_external_id = $4", "e.workspace_uuid = $5", "e.session_external_id = $6", "e.thread_external_id = $7", "agent.tool_result", "payload->>'name' = 'web_search'"},
	})
}

func TestSessionMapperAddCacheWrites(t *testing.T) {
	for _, usage := range []SessionUsageIncrement{
		{CacheCreationInputTokens: new(int64(7))},
		{CacheCreationInputTokens: new(int64(7)), CacheCreation5mInputTokens: new(int64(3))},
	} {
		fields := []string{"usage.InputTokens", "usage.OutputTokens", "usage.CacheReadInputTokens", "usage.CacheCreationInputTokens"}
		if usage.CacheCreation5mInputTokens != nil {
			fields = append(fields, "usage.CacheCreation5mInputTokens", "usage.CacheCreation1hInputTokens")
		}
		args := append(fields, "workspaceUUID", "threadUUID", "sessionUUID")
		args = append(args, fields...)
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionMapperAddUsageStatement,
			bound:     buildSessionMapperAddUsage(yourbatis.DialectPostgres, "workspace", "session", "thread", usage),
			wantID:    "SessionMapper.AddUsage", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: append(args, "workspaceUUID", "sessionUUID"),
			wantSQLFragments:  []string{"UPDATE session_threads", "UPDATE sessions", "cache_creation_input_tokens", "ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"},
		})
	}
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
