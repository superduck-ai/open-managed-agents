package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SandboxCostMapper -sql ./sandbox_cost_mapper.xml -out ./sandbox_cost_mapper.sqlmap.gen.go -dialect postgres

type sandboxCostSyncStateRow struct {
	EnabledSince time.Time  `db:"enabled_since"`
	LastSyncedAt *time.Time `db:"last_synced_at"`
	LastAsOf     *time.Time `db:"last_as_of"`
}

type sandboxCostSyncStateParams struct {
	Name         string
	LastSyncedAt time.Time
	LastAsOf     time.Time
}

type sandboxCostDailyValue struct {
	SessionUUID string
	UsageDate   string
	Currency    string
	Amount      string
	Provisional bool
}

type sandboxCostDailyInsertParams struct {
	SyncedAt time.Time
	Rows     []sandboxCostDailyValue
}

type sessionSandboxCostParams struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUIDs     []string
	CreatedSince     time.Time
}

type sessionSandboxCostRow struct {
	SessionUUID       string     `db:"session_uuid"`
	UUID              string     `db:"uuid"`
	ProviderSandboxID string     `db:"provider_sandbox_id"`
	CostAmount        *string    `db:"cost_amount"`
	CostCurrency      *string    `db:"cost_currency"`
	CostAsOf          *time.Time `db:"cost_as_of"`
	CostStableAfter   *time.Time `db:"cost_stable_after"`
}

type sandboxCostObservationParams struct {
	WorkspaceUUID string
	SandboxUUID   string
	Amount        string
	Currency      string
	AsOf          time.Time
	StableAfter   time.Time
}

type sandboxCostReportParams struct {
	OrganizationUUID    string
	WorkspaceExternalID string
	StartDate           string
	EndDate             string
}

type sandboxCostReportRow struct {
	UsageDate   string `db:"usage_date"`
	Currency    string `db:"currency"`
	GroupID     string `db:"group_id"`
	GroupLabel  string `db:"group_label"`
	Amount      string `db:"amount"`
	Provisional bool   `db:"provisional"`
}

type SandboxCostMapper interface {
	EnsureSyncState(ctx context.Context, name string, enabledSince time.Time) error
	FindSyncState(ctx context.Context, name string) (sandboxCostSyncStateRow, bool, error)
	LockSyncState(ctx context.Context, name string) (sandboxCostSyncStateRow, error)
	UpdateSyncState(ctx context.Context, params sandboxCostSyncStateParams) error
	DeleteDailyWindow(ctx context.Context, startDate, endDate string) (int64, error)
	InsertDailyRows(ctx context.Context, params sandboxCostDailyInsertParams) (int64, error)
	ListSessionSandboxes(ctx context.Context, params sessionSandboxCostParams) ([]sessionSandboxCostRow, error)
	RecordCostObservation(ctx context.Context, params sandboxCostObservationParams) (int64, error)
	ListDailyByWorkspace(ctx context.Context, params sandboxCostReportParams) ([]sandboxCostReportRow, error)
	ListDailyBySession(ctx context.Context, params sandboxCostReportParams) ([]sandboxCostReportRow, error)
}
