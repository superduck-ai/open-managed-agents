package db

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSandboxCostMapperBuilderContracts(t *testing.T) {
	at := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	report := sandboxCostReportParams{OrganizationUUID: "org", StartDate: "2026-12-01", EndDate: "2026-12-10"}
	scoped := report
	scoped.WorkspaceExternalID = "wrkspc_1"
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{name: "ensure sync state", contract: mapperBuilderContract{
			statement: sandboxCostMapperEnsureSyncStateStatement, bound: buildSandboxCostMapperEnsureSyncState(yourbatis.DialectPostgres, "cost_query", at),
			wantID: "SandboxCostMapper.EnsureSyncState", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{"name", "enabledSince"}, wantSQLFragments: []string{"ON CONFLICT (name) DO NOTHING"},
		}},
		{name: "find sync state", contract: mapperBuilderContract{
			statement: sandboxCostMapperFindSyncStateStatement, bound: buildSandboxCostMapperFindSyncState(yourbatis.DialectPostgres, "cost_query"),
			wantID: "SandboxCostMapper.FindSyncState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"name"}, wantSQLFragments: []string{"FROM sandbox_cost_sync_state"}, wantSQLAbsent: []string{"FOR UPDATE"},
		}},
		{name: "lock sync state", contract: mapperBuilderContract{
			statement: sandboxCostMapperLockSyncStateStatement, bound: buildSandboxCostMapperLockSyncState(yourbatis.DialectPostgres, "cost_query"),
			wantID: "SandboxCostMapper.LockSyncState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"name"}, wantSQLFragments: []string{"FOR UPDATE"},
		}},
		{name: "update sync state", contract: mapperBuilderContract{
			statement: sandboxCostMapperUpdateSyncStateStatement,
			bound:     buildSandboxCostMapperUpdateSyncState(yourbatis.DialectPostgres, sandboxCostSyncStateParams{Name: "cost_query", LastSyncedAt: at, LastAsOf: at}),
			wantID:    "SandboxCostMapper.UpdateSyncState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.LastSyncedAt", "params.LastAsOf", "params.Name"},
		}},
		{name: "delete window", contract: mapperBuilderContract{
			statement: sandboxCostMapperDeleteDailyWindowStatement, bound: buildSandboxCostMapperDeleteDailyWindow(yourbatis.DialectPostgres, "2026-12-01", "2026-12-10"),
			wantID: "SandboxCostMapper.DeleteDailyWindow", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"startDate", "endDate"}, wantSQLFragments: []string{"usage_date >= CAST($1 AS date)", "usage_date < CAST($2 AS date)"},
		}},
		{name: "insert rows", contract: mapperBuilderContract{
			statement: sandboxCostMapperInsertDailyRowsStatement,
			bound: buildSandboxCostMapperInsertDailyRows(yourbatis.DialectPostgres, sandboxCostDailyInsertParams{SyncedAt: at, Rows: []sandboxCostDailyValue{
				{SessionUUID: "s1", UsageDate: "2026-12-08", Currency: "CNY", Amount: "1.000000"},
				{SessionUUID: "s2", UsageDate: "2026-12-09", Currency: "CNY", Amount: "2.000000", Provisional: true},
			}}),
			wantID: "SandboxCostMapper.InsertDailyRows", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{"params.SyncedAt",
				"row.SessionUUID", "row.UsageDate", "row.Currency", "row.Amount", "row.Provisional",
				"row.SessionUUID", "row.UsageDate", "row.Currency", "row.Amount", "row.Provisional"},
			wantSQLFragments: []string{"JOIN sessions s ON s.uuid = v.session_uuid", "CAST($2 AS uuid)", "CAST($7 AS uuid)"},
		}},
		{name: "list session sandboxes", contract: mapperBuilderContract{
			statement: sandboxCostMapperListSessionSandboxesStatement,
			bound: buildSandboxCostMapperListSessionSandboxes(yourbatis.DialectPostgres, sessionSandboxCostParams{
				OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUIDs: []string{"s1", "s2"}, CreatedSince: at,
			}),
			wantID: "SandboxCostMapper.ListSessionSandboxes", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.WorkspaceUUID", "sessionUUID", "sessionUUID", "params.CreatedSince"},
			wantSQLFragments:  []string{"sb.organization_uuid = $1", "sb.workspace_uuid = $2", "w.session_uuid IN", "( $3 , $4 )", "sb.created_at >= $5", "provider_sandbox_id IS NOT NULL"},
		}},
		{name: "record cost observation", contract: mapperBuilderContract{
			statement: sandboxCostMapperRecordCostObservationStatement,
			bound: buildSandboxCostMapperRecordCostObservation(yourbatis.DialectPostgres, sandboxCostObservationParams{
				WorkspaceUUID: "ws", SandboxUUID: "sb", Amount: "1.000000", Currency: "CNY", AsOf: at, StableAfter: at.AddDate(0, 0, 8),
			}),
			wantID: "SandboxCostMapper.RecordCostObservation", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.Amount", "params.Currency", "params.AsOf", "params.StableAfter", "params.WorkspaceUUID", "params.SandboxUUID", "params.AsOf"},
			wantSQLFragments:  []string{"cost_as_of = $3", "cost_stable_after = COALESCE(cost_stable_after, $4)", "workspace_uuid = $5", "uuid = $6", "(cost_stable_after IS NULL OR cost_stable_after > $7)"},
		}},
		{name: "daily by workspace", contract: mapperBuilderContract{
			statement: sandboxCostMapperListDailyByWorkspaceStatement, bound: buildSandboxCostMapperListDailyByWorkspace(yourbatis.DialectPostgres, report),
			wantID: "SandboxCostMapper.ListDailyByWorkspace", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.StartDate", "params.EndDate"},
			wantSQLFragments:  []string{"w.external_id AS group_id", "d.organization_uuid = $1"}, wantSQLAbsent: []string{"w.external_id = $4"},
		}},
		{name: "daily by workspace scoped", contract: mapperBuilderContract{
			statement: sandboxCostMapperListDailyByWorkspaceStatement, bound: buildSandboxCostMapperListDailyByWorkspace(yourbatis.DialectPostgres, scoped),
			wantID: "SandboxCostMapper.ListDailyByWorkspace", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.StartDate", "params.EndDate", "params.WorkspaceExternalID"},
			wantSQLFragments:  []string{"w.external_id = $4"},
		}},
		{name: "daily by session scoped", contract: mapperBuilderContract{
			statement: sandboxCostMapperListDailyBySessionStatement, bound: buildSandboxCostMapperListDailyBySession(yourbatis.DialectPostgres, scoped),
			wantID: "SandboxCostMapper.ListDailyBySession", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.StartDate", "params.EndDate", "params.WorkspaceExternalID"},
			wantSQLFragments:  []string{"LEFT JOIN sessions s", "AS group_label", "w.external_id = $4"},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertMapperBuilderContract(t, tc.contract) })
	}
}

func TestSandboxCostMapperExecutionErrors(t *testing.T) {
	ctx := context.Background()
	contracts := []mapperExecutionErrorContract{
		{statementID: "SandboxCostMapper.DeleteDailyWindow", kind: yourbatis.StatementDelete, call: func(executor yourbatis.Executor) error {
			_, err := NewSandboxCostMapper(executor).DeleteDailyWindow(ctx, "2026-12-01", "2026-12-10")
			return err
		}},
		{statementID: "SandboxCostMapper.ListSessionSandboxes", kind: yourbatis.StatementSelect, query: true, call: func(executor yourbatis.Executor) error {
			_, err := NewSandboxCostMapper(executor).ListSessionSandboxes(ctx, sessionSandboxCostParams{SessionUUIDs: []string{"session"}})
			return err
		}},
	}
	for _, contract := range contracts {
		t.Run(contract.statementID, func(t *testing.T) { assertMapperExecutionError(t, contract) })
	}
}
