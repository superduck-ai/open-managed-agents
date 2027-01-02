package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestScale5000MapperContracts(t *testing.T) {
	for _, contract := range []mapperBuilderContract{
		{
			statement:         sessionEventMapperFindByExternalIDsStatement,
			bound:             buildSessionEventMapperFindByExternalIDs(yourbatis.DialectPostgres, "ws-1", "ses-uuid-1", []string{"ev-1", "ev-2"}),
			wantID:            "SessionEventMapper.FindByExternalIDs",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "externalID", "externalID"},
			wantSQLFragments:  []string{"workspace_uuid = $1", "session_uuid = $2", "external_id IN ( $3 , $4 )", "deleted_at IS NULL"},
		},
		{
			statement:         sessionEventMapperListSessionEventsForActivationStatement,
			bound:             buildSessionEventMapperListSessionEventsForActivation(yourbatis.DialectPostgres, "org-1", "ws-1", "ses-uuid-1"),
			wantID:            "SessionEventMapper.ListSessionEventsForActivation",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"organization_uuid = $1", "workspace_uuid = $2", "session_uuid = $3", "event_type IN ('user.message', 'user.interrupt', 'user.custom_tool_result', 'user.tool_confirmation', 'user.tool_result')", "ORDER BY created_at ASC, id ASC"},
		},
		{
			statement:         sessionThreadMapperFindPrimaryBySessionUUIDWithoutActivityStatement,
			bound:             buildSessionThreadMapperFindPrimaryBySessionUUIDWithoutActivity(yourbatis.DialectPostgres, "ws-1", "ses-uuid-1"),
			wantID:            "SessionThreadMapper.FindPrimaryBySessionUUIDWithoutActivity",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"CAST(NULL AS jsonb) AS activity", "workspace_uuid = $1", "session_uuid = $2", "parent_thread_uuid IS NULL", "ORDER BY created_at ASC, uuid ASC LIMIT 1"},
		},
		{
			statement:         sessionThreadMapperFindByExternalIDWithoutActivityStatement,
			bound:             buildSessionThreadMapperFindByExternalIDWithoutActivity(yourbatis.DialectPostgres, "ws-1", "ses-uuid-1", "sthr-1"),
			wantID:            "SessionThreadMapper.FindByExternalIDWithoutActivity",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadExternalID"},
			wantSQLFragments:  []string{"CAST(NULL AS jsonb) AS activity", "workspace_uuid = $1", "session_uuid = $2", "external_id = $3"},
		},
		{
			statement:         sessionThreadMapperListStatusBySessionUUIDStatement,
			bound:             buildSessionThreadMapperListStatusBySessionUUID(yourbatis.DialectPostgres, "ws-1", "ses-uuid-1"),
			wantID:            "SessionThreadMapper.ListStatusBySessionUUID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"SELECT uuid, external_id, parent_thread_uuid IS NULL AS is_primary, status", "workspace_uuid = $1", "session_uuid = $2", "ORDER BY created_at ASC, uuid ASC"},
		},
		{
			statement:         sessionUsageMapperSumSessionModelCostSummaryStatement,
			bound:             buildSessionUsageMapperSumSessionModelCostSummary(yourbatis.DialectPostgres, usageTotalsParams("ws-1", "ses-uuid-1", "ses-ext-1", "")),
			wantID:            "SessionUsageMapper.SumSessionModelCostSummary",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionUUID", "params.WorkspaceUUID", "params.SessionUUID"},
			wantSQLFragments:  []string{"exact_decimal_model_cost_usd", "fallback_model_request_count", "has_tool_result", "r.session_uuid = $2", "e.session_uuid = $4"},
		},
		{
			statement:         sessionUsageMapperListFallbackSessionModelPayloadsStatement,
			bound:             buildSessionUsageMapperListFallbackSessionModelPayloads(yourbatis.DialectPostgres, usageTotalsParams("ws-1", "ses-uuid-1", "ses-ext-1", "")),
			wantID:            "SessionUsageMapper.ListFallbackSessionModelPayloads",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionUUID"},
			wantSQLFragments:  []string{"e.workspace_uuid = $1", "e.session_uuid = $2", "e.event_type = 'span.model_request_end'", "NOT COALESCE(", "jsonb_typeof(e.payload->'billing'->'list_cost') = 'string'"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}
