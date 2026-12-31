package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper WorkspaceOverviewMapper -sql ./workspace_overview_mapper.xml -out ./workspace_overview_mapper.sqlmap.gen.go -dialect postgres

type workspaceOverviewRow struct {
	AgentCount         int64      `db:"agent_count"`
	Date               *string    `db:"date"`
	AgentID            *string    `db:"agent_id"`
	AgentName          *string    `db:"agent_name"`
	SessionCount       *int64     `db:"session_count"`
	FailedSessionCount *int64     `db:"failed_session_count"`
	LastRunAt          *time.Time `db:"last_run_at"`
}

type WorkspaceOverviewMapper interface {
	LoadOverview(ctx context.Context, query WorkspaceOverviewQuery) ([]workspaceOverviewRow, error)
}
