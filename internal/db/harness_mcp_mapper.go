package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessMCPMapper -sql ./harness_mcp_mapper.xml -out ./harness_mcp_mapper.sqlmap.gen.go -dialect postgres

type harnessMCPCatalogRow struct {
	SessionUUID         string    `db:"session_uuid"`
	ThreadUUID          string    `db:"thread_uuid"`
	ServerName          string    `db:"server_name"`
	ServerPrefix        string    `db:"server_prefix"`
	ServerURL           string    `db:"server_url"`
	ConfigSHA256        string    `db:"config_sha256"`
	Status              string    `db:"status"`
	ToolsJSON           []byte    `db:"tools_json"`
	Instructions        string    `db:"instructions"`
	LastAttemptTurnUUID *string   `db:"last_attempt_turn_uuid"`
	ErrorCode           string    `db:"error_code"`
	DiscoveredAt        time.Time `db:"discovered_at"`
	UpdatedAt           time.Time `db:"updated_at"`
}

type harnessMCPCatalogUpsertParams struct {
	SessionUUID         string
	ThreadUUID          string
	ServerName          string
	ServerPrefix        string
	ServerURL           string
	ConfigSHA256        string
	Status              string
	ToolsJSON           string
	Instructions        string
	LastAttemptTurnUUID *string
	ErrorCode           string
}

type harnessMCPCallRow struct {
	ToolUUID          string     `db:"tool_uuid"`
	OrganizationUUID  string     `db:"organization_uuid"`
	WorkspaceUUID     string     `db:"workspace_uuid"`
	SessionUUID       string     `db:"session_uuid"`
	ThreadUUID        string     `db:"thread_uuid"`
	CodeSessionUUID   *string    `db:"code_session_uuid"`
	ExecutionTurnUUID string     `db:"execution_turn_uuid"`
	ToolName          string     `db:"tool_name"`
	ServerName        string     `db:"mcp_server_name"`
	WorkerUUID        *string    `db:"mcp_worker_uuid"`
	State             string     `db:"mcp_state"`
	ResultText        *string    `db:"mcp_result_text"`
	ResultMedia       *string    `db:"mcp_result_media"`
	ResultFailed      bool       `db:"mcp_result_failed"`
	FinishedAt        *time.Time `db:"mcp_finished_at"`
}

type harnessMCPStartParams struct {
	Ref            HarnessTurnRef
	ToolUUID       string
	ServerName     string
	WorkerUUID     string
	DeadlineAt     time.Time
	LeaseExpiresAt time.Time
}

type harnessMCPFailQueuedParams struct {
	Ref        HarnessTurnRef
	ToolUUID   string
	ResultText string
}

type harnessMCPCompleteParams struct {
	ToolUUID     string
	State        string
	ResultText   string
	ResultMedia  *string
	ResultFailed bool
}

type harnessMCPUUIDRow struct {
	UUID string `db:"uuid"`
}

type harnessMCPProxyCredentialRow struct {
	OrganizationUUID      string `db:"organization_uuid"`
	WorkspaceUUID         string `db:"workspace_uuid"`
	SessionUUID           string `db:"session_uuid"`
	SessionExternalID     string `db:"session_external_id"`
	ThreadUUID            string `db:"thread_uuid"`
	ThreadExternalID      string `db:"thread_external_id"`
	CodeSessionUUID       string `db:"code_session_uuid"`
	CodeSessionExternalID string `db:"code_session_external_id"`
	ServerName            string `db:"server_name"`
}

type HarnessMCPMapper interface {
	ListCatalogs(ctx context.Context, sessionUUID, threadUUID string) ([]harnessMCPCatalogRow, error)
	UpsertCatalog(ctx context.Context, params harnessMCPCatalogUpsertParams) error
	MarkCatalogFailed(ctx context.Context, sessionUUID, threadUUID, serverName, status, turnUUID, errorCode string) error
	DeleteSessionCatalogs(ctx context.Context, sessionUUID string) error

	StartToolCall(ctx context.Context, params harnessMCPStartParams) (int64, error)
	FailQueuedToolCall(ctx context.Context, params harnessMCPFailQueuedParams) (int64, error)
	RenewWorkerLease(ctx context.Context, workerUUID string, leaseExpiresAt time.Time) ([]harnessMCPUUIDRow, error)
	CompleteToolCall(ctx context.Context, params harnessMCPCompleteParams) (int64, error)
	FindToolCallByUUID(ctx context.Context, organizationUUID, workspaceUUID, toolUUID string) (harnessMCPCallRow, bool, error)
	ExpireToolCalls(ctx context.Context, workerUUID string, limit int) ([]harnessMCPCallRow, error)
	ListUnsettledToolEvents(ctx context.Context, limit int) ([]harnessMCPCallRow, error)
	FindProxyCredentialByToolUUID(ctx context.Context, toolUUID string) (harnessMCPProxyCredentialRow, bool, error)
}
