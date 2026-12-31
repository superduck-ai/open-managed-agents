//go:build integration

package db

import (
	"os"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestWorkspaceOverviewPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is required")
	}
	ctx, database, _ := newIsolatedMigrationTestDatabase(t, address)
	ddl := `CREATE TABLE workspaces(uuid uuid,organization_uuid uuid);
 CREATE TABLE agents(uuid uuid,workspace_uuid uuid,name text,archived_at timestamptz,deleted_at timestamptz);
 CREATE TABLE sessions(uuid uuid,organization_uuid uuid,workspace_uuid uuid,agent_uuid uuid,agent_external_id text,agent_snapshot jsonb,created_at timestamptz,deleted_at timestamptz);
 CREATE TABLE session_events(organization_uuid uuid,workspace_uuid uuid,session_uuid uuid,event_type text,payload jsonb,created_at timestamptz,deleted_at timestamptz);`
	if _, err := database.ExecContext(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	const org = "98000000-0000-0000-0000-000000000001"
	const ws = "98000000-0000-0000-0000-000000000002"
	const agent = "98000000-0000-0000-0000-000000000003"
	const other = "98000000-0000-0000-0000-000000000004"
	if _, err := database.ExecContext(ctx, `INSERT INTO workspaces VALUES($1,$2);`, ws, org); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO agents VALUES($1,$2,'A',NULL,NULL)`, agent, ws); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 5, 16, 30, 0, 0, time.UTC)
	sessions := []struct {
		id        string
		workspace string
		created   time.Time
		deleted   any
	}{
		{"98000000-0000-0000-0000-000000000011", ws, at, nil},
		{"98000000-0000-0000-0000-000000000012", ws, at.Add(time.Hour), nil},
		{"98000000-0000-0000-0000-000000000013", ws, at.Add(2 * time.Hour), nil},
		{"98000000-0000-0000-0000-000000000014", other, at, nil},
		{"98000000-0000-0000-0000-000000000015", ws, at, at},
		{"98000000-0000-0000-0000-000000000016", ws, at.Add(-24 * time.Hour), nil},
	}
	for _, s := range sessions {
		if _, err := database.ExecContext(ctx, `INSERT INTO sessions VALUES($1,$2,$3,$4,'agent_a','{"name":"Snapshot agent"}',$5,$6)`, s.id, org, s.workspace, agent, s.created, s.deleted); err != nil {
			t.Fatal(err)
		}
	}
	events := []struct {
		sid, kind, payload, workspace string
		created                       time.Time
	}{
		{sessions[0].id, "session.status_idle", `{"stop_reason":{"type":"retries_exhausted"}}`, ws, at},
		{sessions[0].id, "session.error", `{"error":{"retry_status":{"type":"exhausted"}}}`, ws, at},
		{sessions[1].id, "session.error", `{"error":{"retry_status":{"type":"retrying"}}}`, ws, at},
		{sessions[1].id, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`, ws, at},
		{sessions[2].id, "session.status_terminated", `{}`, ws, at},
		{sessions[2].id, "session.error", `{"error":{"retry_status":{"type":"terminal"}}}`, other, at},
		{sessions[2].id, "session.error", `{"error":{"retry_status":{"type":"terminal"}}}`, ws, at.Add(48 * time.Hour)},
	}
	for _, e := range events {
		if _, err := database.ExecContext(ctx, `INSERT INTO session_events VALUES($1,$2,$3,$4,$5,$6,NULL)`, org, e.workspace, e.sid, e.kind, e.payload, e.created); err != nil {
			t.Fatal(err)
		}
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	q := WorkspaceOverviewQuery{OrganizationUUID: org, WorkspaceUUID: ws, Start: at.Add(-30 * time.Minute), End: at.Add(24 * time.Hour), Timezone: "Asia/Shanghai"}
	overview, err := store.LoadWorkspaceOverview(ctx, q)
	if err != nil || len(overview.Buckets) != 1 || overview.AgentCount != 1 {
		t.Fatalf("overview=%+v err=%v", overview, err)
	}
	if overview.Buckets[0].Date != "2026-11-06" || overview.Buckets[0].SessionCount != 3 || overview.Buckets[0].FailedSessionCount != 1 || !overview.Buckets[0].LastRunAt.Equal(at.Add(2*time.Hour)) {
		t.Fatalf("unexpected aggregate: %+v", overview.Buckets)
	}
	if _, err := database.ExecContext(ctx, `UPDATE sessions SET agent_uuid=$1 WHERE workspace_uuid=$2`, other, ws); err != nil {
		t.Fatal(err)
	}
	overview, err = store.LoadWorkspaceOverview(ctx, q)
	if err != nil || len(overview.Buckets) != 1 || overview.Buckets[0].AgentName != "Snapshot agent" {
		t.Fatalf("snapshot name missing: %+v %v", overview, err)
	}

	earlier := at.Add(3 * time.Hour)
	later := at.Add(3*time.Hour + time.Second)
	for _, row := range []struct {
		id       string
		snapshot string
		created  time.Time
	}{
		{"98000000-0000-0000-0000-000000000021", `{"name":""}`, earlier},
		{"98000000-0000-0000-0000-000000000022", `{"name":"tracker"}`, later},
	} {
		if _, err := database.ExecContext(ctx, `INSERT INTO sessions VALUES($1,$2,$3,$4,'agent_193',$5,$6,NULL)`, row.id, org, ws, other, row.snapshot, row.created); err != nil {
			t.Fatal(err)
		}
	}
	overview, err = store.LoadWorkspaceOverview(ctx, q)
	if err != nil {
		t.Fatalf("same-day missing-agent overview error: %v", err)
	}
	var missingRows []WorkspaceOverviewBucket
	for _, bucket := range overview.Buckets {
		if bucket.AgentID == "agent_193" {
			missingRows = append(missingRows, bucket)
		}
	}
	if len(missingRows) != 2 ||
		missingRows[0].AgentName != "agent_193" || !missingRows[0].LastRunAt.Equal(earlier) ||
		missingRows[1].AgentName != "tracker" || !missingRows[1].LastRunAt.Equal(later) {
		t.Fatalf("same-day missing-agent bucket order = %+v, want [agent_193@%v, tracker@%v]", missingRows, earlier, later)
	}

	q.OrganizationUUID = other
	overview, err = store.LoadWorkspaceOverview(ctx, q)
	if err != nil || len(overview.Buckets) != 0 || overview.AgentCount != 0 {
		t.Fatalf("organization scope leaked: %+v %v", overview, err)
	}
}
