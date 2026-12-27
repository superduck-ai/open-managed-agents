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

func TestSandboxCostSnapshotPostgreSQL(t *testing.T) {
	ctx, database := newSandboxCostPostgresDB(t)
	syncedAt := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	apply := func(t *testing.T, snapshot SandboxCostSnapshot) SandboxCostChanges {
		t.Helper()
		changes, err := database.ApplySandboxCostSnapshot(ctx, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return changes
	}
	costs := func(t *testing.T) map[string][]SandboxCost {
		t.Helper()
		got := map[string][]SandboxCost{}
		for _, session := range []string{sandboxCostSessionA, sandboxCostSessionB} {
			sessionCosts, err := database.SessionSandboxCosts(ctx, sandboxCostOrgUUID, sandboxCostWorkspaceUUID, session)
			if err != nil {
				t.Fatal(err)
			}
			got[session] = sessionCosts
		}
		return got
	}
	full := SandboxCostSnapshot{Start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), AsOf: syncedAt, FullSyncAt: &syncedAt, Days: []SandboxCostDay{
		{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-03", Currency: "CNY", Amount: "1.250000"},
		{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-08", Currency: "CNY", Amount: "1.000000"},
		{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-08", Currency: "CNY", Amount: "0.500000", Provisional: true},
		{SessionUUID: sandboxCostSessionB, UsageDate: "2026-12-08", Currency: "CNY", Amount: "2.000000"},
		{SessionUUID: sandboxCostSessionB, UsageDate: "2026-12-08", Currency: "USD", Amount: "0.300000"},
		{SessionUUID: sandboxCostUnknown, UsageDate: "2026-12-08", Currency: "CNY", Amount: "5.000000"},
	}}
	if changes := apply(t, full); changes.Upserted != 4 || changes.Deleted != 0 || changes.Stale {
		t.Fatalf("changes = %+v", changes)
	}
	t.Run("按会话和币种求和，未知会话丢弃", func(t *testing.T) {
		got := costs(t)
		a, b := got[sandboxCostSessionA], got[sandboxCostSessionB]
		if len(a) != 1 || a[0].Amount != "2.750000" || !a[0].Provisional || !a[0].AsOf.Equal(syncedAt) {
			t.Fatalf("session a = %+v", a)
		}
		if len(b) != 2 || b[0].Currency != "CNY" || b[1].Currency != "USD" || b[0].Provisional {
			t.Fatalf("session b = %+v", b)
		}
	})
	t.Run("其他工作区看不到", func(t *testing.T) {
		got, err := database.SessionSandboxCosts(ctx, sandboxCostOrgUUID, sandboxCostUnknown, sandboxCostSessionA)
		if err != nil || len(got) != 0 {
			t.Fatalf("costs = %+v %v", got, err)
		}
	})
	t.Run("内容不变时不产生写入", func(t *testing.T) {
		if changes := apply(t, full); changes != (SandboxCostChanges{}) {
			t.Fatalf("changes = %+v", changes)
		}
	})
	t.Run("旧快照被忽略", func(t *testing.T) {
		if changes := apply(t, SandboxCostSnapshot{Start: full.Start, AsOf: syncedAt.Add(-time.Minute)}); !changes.Stale {
			t.Fatalf("changes = %+v", changes)
		}
		if got := costs(t); got[sandboxCostSessionA][0].Amount != "2.750000" {
			t.Fatalf("costs = %+v", got)
		}
	})
	t.Run("短窗口只改窗口内的日期并保留全量同步时间", func(t *testing.T) {
		changes := apply(t, SandboxCostSnapshot{Start: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), AsOf: syncedAt.Add(time.Minute), Days: []SandboxCostDay{
			{SessionUUID: sandboxCostSessionA, UsageDate: "2026-12-08", Currency: "CNY", Amount: "1.600000"},
		}})
		if changes.Upserted != 1 || changes.Deleted != 2 {
			t.Fatalf("changes = %+v", changes)
		}
		got := costs(t)
		if got[sandboxCostSessionA][0].Amount != "2.850000" || got[sandboxCostSessionA][0].Provisional || len(got[sandboxCostSessionB]) != 0 {
			t.Fatalf("costs = %+v", got)
		}
		state, err := database.SandboxCostSyncState(ctx)
		if err != nil || !state.LastFullSyncAt.Equal(syncedAt) || !state.LastAsOf.Equal(syncedAt.Add(time.Minute)) {
			t.Fatalf("state = %+v %v", state, err)
		}
	})
	t.Run("报表按天和币种合计并限定工作区", func(t *testing.T) {
		query := SandboxCostQuery{OrganizationUUID: sandboxCostOrgUUID, StartingAt: full.Start, EndingBefore: full.Start.AddDate(0, 0, 9)}
		report, err := database.SandboxCostReport(ctx, query)
		if err != nil || len(report.Totals) != 1 || report.Totals[0].Amount != "2.850000" || len(report.Daily) != 2 ||
			report.Daily[0].Date != "2026-12-03" || report.Daily[1].Amount != "1.600000" {
			t.Fatalf("report = %+v %v", report, err)
		}
		query.WorkspaceUUID = sandboxCostUnknown
		if other, err := database.SandboxCostReport(ctx, query); err != nil || len(other.Totals) != 0 || len(other.Daily) != 0 {
			t.Fatalf("other workspace = %+v %v", other, err)
		}
	})
}
