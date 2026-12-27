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
	scoped.WorkspaceUUID = "ws"
	tests := map[string]mapperBuilderContract{
		"find sync state": {
			statement: sandboxCostMapperFindSyncStateStatement, bound: buildSandboxCostMapperFindSyncState(yourbatis.DialectPostgres),
			wantID: "SandboxCostMapper.FindSyncState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{}, wantSQLAbsent: []string{"FOR UPDATE"},
		},
		"lock sync state": {
			statement: sandboxCostMapperLockSyncStateStatement, bound: buildSandboxCostMapperLockSyncState(yourbatis.DialectPostgres),
			wantID: "SandboxCostMapper.LockSyncState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{}, wantSQLFragments: []string{"FOR UPDATE"},
		},
		"update sync state": {
			statement: sandboxCostMapperUpdateSyncStateStatement, bound: buildSandboxCostMapperUpdateSyncState(yourbatis.DialectPostgres, at, &at),
			wantID: "SandboxCostMapper.UpdateSyncState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"asOf", "fullSyncAt"}, wantSQLFragments: []string{"COALESCE($2, last_full_sync_at)"},
		},
		"delete missing days": {
			statement: sandboxCostMapperDeleteMissingDaysStatement, bound: buildSandboxCostMapperDeleteMissingDays(yourbatis.DialectPostgres, "2026-12-01", "[]"),
			wantID: "SandboxCostMapper.DeleteMissingDays", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"startDate", "days"}, wantSQLFragments: []string{"usage_date >= CAST($1 AS date)", "NOT EXISTS"},
		},
		"upsert days": {
			statement: sandboxCostMapperUpsertDaysStatement, bound: buildSandboxCostMapperUpsertDays(yourbatis.DialectPostgres, "[]"),
			wantID: "SandboxCostMapper.UpsertDays", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{"days"}, wantSQLFragments: []string{"JOIN sessions s ON s.uuid = v.session_uuid", "IS DISTINCT FROM"},
		},
		"sum session": {
			statement: sandboxCostMapperSumSessionStatement, bound: buildSandboxCostMapperSumSession(yourbatis.DialectPostgres, "org", "ws", "s"),
			wantID: "SandboxCostMapper.SumSession", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"d.organization_uuid = $1", "d.workspace_uuid = $2", "d.session_uuid = $3"},
		},
		"sum by day": {
			statement: sandboxCostMapperSumByDayStatement, bound: buildSandboxCostMapperSumByDay(yourbatis.DialectPostgres, report),
			wantID: "SandboxCostMapper.SumByDay", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.StartDate", "params.EndDate"}, wantSQLAbsent: []string{"d.workspace_uuid"},
		},
		"sum by day scoped": {
			statement: sandboxCostMapperSumByDayStatement, bound: buildSandboxCostMapperSumByDay(yourbatis.DialectPostgres, scoped),
			wantID: "SandboxCostMapper.SumByDay", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.StartDate", "params.EndDate", "params.WorkspaceUUID"},
			wantSQLFragments:  []string{"d.workspace_uuid = $4"},
		},
	}
	for name, contract := range tests {
		t.Run(name, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}

func TestSandboxCostMapperExecutionErrors(t *testing.T) {
	ctx := context.Background()
	contracts := []mapperExecutionErrorContract{
		{statementID: "SandboxCostMapper.UpsertDays", kind: yourbatis.StatementInsert, call: func(executor yourbatis.Executor) error {
			_, err := NewSandboxCostMapper(executor).UpsertDays(ctx, "[]")
			return err
		}},
		{statementID: "SandboxCostMapper.SumSession", kind: yourbatis.StatementSelect, query: true, call: func(executor yourbatis.Executor) error {
			_, err := NewSandboxCostMapper(executor).SumSession(ctx, "org", "ws", "s")
			return err
		}},
	}
	for _, contract := range contracts {
		t.Run(contract.statementID, func(t *testing.T) { assertMapperExecutionError(t, contract) })
	}
}
