package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SandboxCostMapper -sql ./sandbox_cost_mapper.xml -out ./sandbox_cost_mapper.sqlmap.gen.go -dialect postgres

type sandboxCostSyncStateRow struct {
	LastAsOf       *time.Time `db:"last_as_of"`
	LastFullSyncAt *time.Time `db:"last_full_sync_at"`
}

type sessionSandboxCostRow struct {
	Currency    string    `db:"currency"`
	Amount      string    `db:"amount"`
	Provisional bool      `db:"provisional"`
	AsOf        time.Time `db:"as_of"`
}

type sandboxCostReportParams struct {
	OrganizationUUID string
	WorkspaceUUID    string
	StartDate        string
	EndDate          string
}

type sandboxCostReportRow struct {
	UsageDate   *string `db:"usage_date"`
	Currency    string  `db:"currency"`
	Amount      string  `db:"amount"`
	Provisional bool    `db:"provisional"`
}

type SandboxCostMapper interface {
	FindSyncState(ctx context.Context) (sandboxCostSyncStateRow, error)
	LockSyncState(ctx context.Context) (sandboxCostSyncStateRow, error)
	UpdateSyncState(ctx context.Context, asOf time.Time, fullSyncAt *time.Time) error
	DeleteMissingDays(ctx context.Context, startDate, days string) (int64, error)
	UpsertDays(ctx context.Context, days string) (int64, error)
	SumSession(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]sessionSandboxCostRow, error)
	SumByDay(ctx context.Context, params sandboxCostReportParams) ([]sandboxCostReportRow, error)
}
