package db

import (
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestWorkspaceOverviewMapper(t *testing.T) {
	q := WorkspaceOverviewQuery{OrganizationUUID: "org", WorkspaceUUID: "workspace", Timezone: "Asia/Shanghai", Start: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)}
	t.Run("propagates errors", func(t *testing.T) {
		want := errors.New("database failed")
		ex := newMapperTestExecutor(t, mapperTestResponse{queryErr: want})
		if _, err := NewWorkspaceOverviewMapper(ex).LoadOverview(t.Context(), q); !errors.Is(err, want) {
			t.Fatal(err)
		}
	})
	t.Run("binds scope and dates and scans combined overview", func(t *testing.T) {
		ex := newMapperTestExecutor(t, mapperTestResponse{
			columns: []string{"agent_count", "date", "agent_id", "agent_name", "session_count", "failed_session_count", "last_run_at"},
			rows:    [][]driver.Value{{int64(2), "2026-11-06", "agent_a", "A", int64(3), int64(1), q.End}},
		})
		rows, err := NewWorkspaceOverviewMapper(ex).LoadOverview(t.Context(), q)
		if err != nil || len(rows) != 1 || rows[0].AgentCount != 2 || *rows[0].FailedSessionCount != 1 || *rows[0].SessionCount != 3 || !rows[0].LastRunAt.Equal(q.End) {
			t.Fatalf("%+v %v", rows, err)
		}
		assertMapperTestExecution(
			t,
			ex,
			"WorkspaceOverviewMapper.LoadOverview",
			yourbatis.StatementSelect,
			[]any{
				q.OrganizationUUID, q.WorkspaceUUID, q.Start, q.End,
				q.Timezone, q.OrganizationUUID, q.WorkspaceUUID, q.Start, q.End,
				q.Timezone, q.OrganizationUUID, q.WorkspaceUUID, q.Start, q.End,
				q.WorkspaceUUID, q.WorkspaceUUID, q.OrganizationUUID, q.WorkspaceUUID, q.OrganizationUUID,
			},
			"WITH failed_sessions AS",
			"daily_sessions AS",
			"s.organization_uuid = $6",
			"s.workspace_uuid = $7",
			"s.deleted_at IS NULL",
			"'exhausted', 'terminal'",
			"daily_failures AS MATERIALIZED",
			"WHERE s.uuid = fs.session_uuid",
			"daily_joined AS MATERIALIZED",
			"FULL JOIN daily_failures df",
			"missing_agents AS",
			"missing_names AS",
			"LEFT JOIN LATERAL",
			"MAX(NULLIF(s.agent_snapshot->>'name', '')) AS snapshot_name",
			"a.archived_at IS NULL",
			"w.organization_uuid = $19",
			"LEFT JOIN buckets b ON TRUE",
			"ORDER BY b.day, b.agent_id, b.last_run_at, b.agent_name",
		)
	})
	t.Run("handles empty workspace row with null bucket fields", func(t *testing.T) {
		ex := newMapperTestExecutor(t, mapperTestResponse{
			columns: []string{"agent_count", "date", "agent_id", "agent_name", "session_count", "failed_session_count", "last_run_at"},
			rows:    [][]driver.Value{{int64(5), nil, nil, nil, nil, nil, nil}},
		})
		rows, err := NewWorkspaceOverviewMapper(ex).LoadOverview(t.Context(), q)
		if err != nil || len(rows) != 1 || rows[0].AgentCount != 5 || rows[0].Date != nil {
			t.Fatalf("%+v %v", rows, err)
		}
	})
}
