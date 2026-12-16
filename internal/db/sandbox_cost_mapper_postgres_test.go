//go:build integration

package db

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	sandboxCostOrgUUID       = "74000000-0000-4000-8000-000000000001"
	sandboxCostWorkspaceUUID = "74000000-0000-4000-8000-000000000002"
	sandboxCostSessionA      = "74000000-0000-4000-8000-000000000011"
	sandboxCostSessionB      = "74000000-0000-4000-8000-000000000012"
	sandboxCostUnknown       = "74000000-0000-4000-8000-000000000099"
)

func newSandboxCostPostgresDB(t *testing.T) (context.Context, *DB) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("sandbox cost PostgreSQL test requires TEST_DATABASE_URL")
	}
	ctx, sqlDB, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	database := &DB{mapperDB: yourbatis.NewDB(sqlDB, yourbatis.DialectPostgres)}
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO workspaces (uuid, external_id, name, organization_uuid) VALUES ($1, 'wrkspc_cost', 'Cost WS', $2)`, sandboxCostWorkspaceUUID, sandboxCostOrgUUID)
	for _, session := range []struct{ uuid, externalID, title string }{
		{sandboxCostSessionA, "sesn_cost_a", "Alpha"},
		{sandboxCostSessionB, "sesn_cost_b", ""},
	} {
		execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO sessions (
			uuid, external_id, title, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
			agent_uuid, agent_external_id, agent_version, agent_snapshot
		) VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), 'env_cost', gen_random_uuid(), 'agent_cost', 1, '{}')`,
			session.uuid, session.externalID, session.title, sandboxCostOrgUUID, sandboxCostWorkspaceUUID)
	}
	return ctx, database
}

func TestSandboxCostWindowPostgreSQL(t *testing.T) {
	ctx, database := newSandboxCostPostgresDB(t)
	enabledSince := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	t.Run("同步状态缺失时拒绝写入", func(t *testing.T) {
		if _, err := database.ReplaceSandboxCostWindow(ctx, SandboxCostWindow{StartDate: enabledSince, EndDate: enabledSince.AddDate(0, 0, 1)}); err == nil {
			t.Fatal("wrote window without sync state")
		}
	})
	if _, err := database.EnsureSandboxCostSyncState(ctx, enabledSince); err != nil {
		t.Fatal(err)
	}
	again, err := database.EnsureSandboxCostSyncState(ctx, enabledSince.AddDate(0, 0, 3))
	if err != nil || !again.EnabledSince.Equal(enabledSince) {
		t.Fatalf("enabled since moved: %+v %v", again, err)
	}
	syncedAt := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	result, err := database.ReplaceSandboxCostWindow(ctx, SandboxCostWindow{
		StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		SyncedAt:  syncedAt,
		AsOf:      syncedAt,
		Days: []SandboxCostDay{
			{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-02", Currency: "CNY", Amount: "9.000000"},
			{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-03", Currency: "CNY", Amount: "1.250000"},
			{SessionUUID: sandboxCostSessionB, UsageDate: "2026-12-04", Currency: "CNY", Amount: "2.000000", Provisional: true},
			{SessionUUID: sandboxCostUnknown, UsageDate: "2026-12-04", Currency: "CNY", Amount: "5.000000"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.StartDate.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) || result.Inserted != 2 || result.Dropped != 1 {
		t.Fatalf("result = %+v", result)
	}
	query := SandboxCostQuery{OrganizationUUID: sandboxCostOrgUUID, GroupBy: SandboxCostGroupSession, StartingAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), EndingBefore: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}
	report, err := database.SandboxCostReport(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Totals) != 1 || report.Totals[0].Amount != "3.250000" || report.SyncedAt == nil || !report.SyncedAt.Equal(syncedAt) {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Groups) != 2 || report.Groups[0].Label != "sesn_cost_b" || report.Groups[1].Label != "Alpha" || !report.Daily[1].Provisional {
		t.Fatalf("groups = %+v daily = %+v", report.Groups, report.Daily)
	}

	t.Run("窗口内远端不再返回的会话日被删除，窗口外冻结", func(t *testing.T) {
		_, err := database.ReplaceSandboxCostWindow(ctx, SandboxCostWindow{
			StartDate: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			EndDate:   time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
			SyncedAt:  syncedAt.AddDate(0, 0, 2),
			AsOf:      syncedAt.AddDate(0, 0, 2),
			Days:      []SandboxCostDay{{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-11", Currency: "CNY", Amount: "0.500000"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		query.GroupBy = SandboxCostGroupWorkspace
		query.EndingBefore = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		report, err := database.SandboxCostReport(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Daily) != 2 || report.Daily[0].Date != "2026-12-03" || report.Daily[0].Amount != "1.250000" || report.Daily[1].Date != "2026-12-11" {
			t.Fatalf("daily = %+v", report.Daily)
		}
		if report.Groups[0].ID != "wrkspc_cost" || report.Groups[0].Label != "Cost WS" {
			t.Fatalf("groups = %+v", report.Groups)
		}
		query.WorkspaceExternalID = "wrkspc_other"
		scoped, err := database.SandboxCostReport(ctx, query)
		if err != nil || len(scoped.Daily) != 0 {
			t.Fatalf("other workspace = %+v %v", scoped, err)
		}
	})
}

func TestSessionSandboxCostsPostgreSQL(t *testing.T) {
	ctx, database := newSandboxCostPostgresDB(t)
	enabledSince := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO environment_work (
		uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid
	) VALUES ('74000000-0000-4000-8000-000000000021', 'work_cost', $1, $2, gen_random_uuid(), 'env_cost', $3)`,
		sandboxCostOrgUUID, sandboxCostWorkspaceUUID, sandboxCostSessionA)
	execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO environment_work (
		uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid
	) VALUES ('74000000-0000-4000-8000-000000000022', 'work_cost_b', $1, $2, gen_random_uuid(), 'env_cost', $3)`,
		sandboxCostOrgUUID, sandboxCostWorkspaceUUID, sandboxCostSessionB)
	for _, sandbox := range []struct {
		uuid, providerID, workUUID, workID string
		createdAt                          time.Time
	}{
		{"74000000-0000-4000-8000-000000000031", "sbx_old", "74000000-0000-4000-8000-000000000021", "work_cost", enabledSince.Add(-time.Hour)},
		{"74000000-0000-4000-8000-000000000032", "sbx_new", "74000000-0000-4000-8000-000000000021", "work_cost", enabledSince.Add(time.Hour)},
		{"74000000-0000-4000-8000-000000000033", "sbx_b", "74000000-0000-4000-8000-000000000022", "work_cost_b", enabledSince.Add(time.Hour)},
	} {
		execMapperFixtureSQL(t, ctx, database.mapperDB, `INSERT INTO environment_sandboxes (
			uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
			work_uuid, work_external_id, provider, template, provider_sandbox_id, state, created_at, updated_at
		) VALUES ($1, $2, $3, $4, gen_random_uuid(), 'env_cost', $5, $6, 'e2b', 'tpl', $7, 'running', $8, $8)`,
			sandbox.uuid, "sbxrec_"+sandbox.providerID, sandboxCostOrgUUID, sandboxCostWorkspaceUUID, sandbox.workUUID, sandbox.workID, sandbox.providerID, sandbox.createdAt)
	}
	query := SessionSandboxCostQuery{OrganizationUUID: sandboxCostOrgUUID, WorkspaceUUID: sandboxCostWorkspaceUUID, SessionUUIDs: []string{sandboxCostSessionA}, CreatedSince: enabledSince}
	t.Run("其他工作区看不到", func(t *testing.T) {
		other := query
		other.WorkspaceUUID = "74000000-0000-4000-8000-000000000003"
		costs, err := database.ListSessionSandboxCosts(ctx, other)
		if err != nil || len(costs) != 0 {
			t.Fatalf("costs = %+v %v", costs, err)
		}
	})
	t.Run("一次查询多个会话", func(t *testing.T) {
		both := query
		both.SessionUUIDs = []string{sandboxCostSessionA, sandboxCostSessionB}
		costs, err := database.ListSessionSandboxCosts(ctx, both)
		if err != nil || len(costs) != 2 || costs[0].SessionUUID != sandboxCostSessionA || costs[1].SessionUUID != sandboxCostSessionB || costs[1].ProviderSandboxID != "sbx_b" {
			t.Fatalf("costs = %+v %v", costs, err)
		}
	})
	costs, err := database.ListSessionSandboxCosts(ctx, query)
	if err != nil || len(costs) != 1 || costs[0].ProviderSandboxID != "sbx_new" || costs[0].Observed {
		t.Fatalf("costs = %+v %v", costs, err)
	}
	firstAt := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	stableAfter := firstAt.AddDate(0, 0, 8)
	record := SandboxCostObservation{WorkspaceUUID: sandboxCostWorkspaceUUID, SandboxUUID: costs[0].SandboxUUID, Amount: "1.234500", Currency: "CNY", AsOf: firstAt, StableAfter: stableAfter}
	if err := database.RecordSandboxCostObservation(ctx, record); err != nil {
		t.Fatal(err)
	}
	corrected := record
	corrected.Amount = "1.500000"
	corrected.AsOf = firstAt.AddDate(0, 0, 3)
	corrected.StableAfter = corrected.AsOf.AddDate(0, 0, 8)
	if err := database.RecordSandboxCostObservation(ctx, corrected); err != nil {
		t.Fatal(err)
	}
	costs, err = database.ListSessionSandboxCosts(ctx, query)
	if err != nil || !costs[0].Observed || costs[0].Amount != "1.500000" || !costs[0].AsOf.Equal(corrected.AsOf) || !costs[0].StableAfter.Equal(stableAfter) {
		t.Fatalf("corrected costs = %+v %v", costs, err)
	}
	late := corrected
	late.Amount = "9.000000"
	late.AsOf = stableAfter.Add(time.Hour)
	if err := database.RecordSandboxCostObservation(ctx, late); err != nil {
		t.Fatal(err)
	}
	costs, err = database.ListSessionSandboxCosts(ctx, query)
	if err != nil || costs[0].Amount != "1.500000" || costs[0].Currency != "CNY" {
		t.Fatalf("frozen costs = %+v %v", costs, err)
	}
}
