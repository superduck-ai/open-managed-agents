package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SessionEventMapper -sql ./session_event_mapper.xml -out ./session_event_mapper.sqlmap.gen.go -dialect postgres

type sessionEventRow struct {
	ID                int64      `db:"id"`
	ThreadSeq         int64      `db:"thread_seq"`
	UUID              string     `db:"uuid"`
	ExternalID        string     `db:"external_id"`
	OrganizationUUID  string     `db:"organization_uuid"`
	WorkspaceUUID     string     `db:"workspace_uuid"`
	SessionUUID       string     `db:"session_uuid"`
	SessionExternalID string     `db:"session_external_id"`
	ThreadUUID        *string    `db:"thread_uuid"`
	ThreadExternalID  *string    `db:"thread_external_id"`
	EventType         string     `db:"event_type"`
	Payload           []byte     `db:"payload"`
	PayloadBlobUUID   *string    `db:"payload_blob_uuid"`
	ToolUseID         *string    `db:"tool_use_id"`
	ProcessedAt       *time.Time `db:"processed_at"`
	CreatedAt         time.Time  `db:"created_at"`
	DeletedAt         *time.Time `db:"deleted_at"`
}

type sessionEventWriteParams struct {
	UUID              string
	ExternalID        string
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionUUID       string
	SessionExternalID string
	ThreadUUID        *string
	ThreadExternalID  *string
	EventType         string
	Payload           []byte
	PayloadBlobUUID   *string
	ToolUseID         *string
	ProcessedAt       *time.Time
	CreatedAt         time.Time
	AssignThreadSeq   bool
}

type sessionEventBatchWriteParams struct {
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionUUID       string
	SessionExternalID string
	ThreadUUID        string
	ThreadExternalID  string
	UUIDs             []string
	ExternalIDs       []string
	EventTypes        []string
	Payloads          []string
	ToolUseIDs        []*string
	ProcessedAts      []*time.Time
	CreatedAts        []time.Time
	AssignThreadSeqs  []bool
}

type sessionEventCursorRow struct {
	ID          int64      `db:"id"`
	ProcessedAt *time.Time `db:"processed_at"`
	CreatedAt   time.Time  `db:"created_at"`
}

type sessionEventTimeRow struct {
	ProcessedAt *time.Time `db:"processed_at"`
}

type runtimeUsageQuery struct {
	OrganizationUUID    string
	WorkspaceExternalID string
	StartingAt          time.Time
	EndingBefore        time.Time
}

type adminUsageQuery struct {
	OrganizationUUID string
	StartingAt       time.Time
	EndingBefore     time.Time
}

type adminUsagePointRow struct {
	SessionUUID         string    `db:"session_uuid"`
	ProcessedAt         time.Time `db:"processed_at"`
	EventID             int64     `db:"id"`
	WorkspaceExternalID string    `db:"workspace_external_id"`
	Model               string    `db:"model"`
	InputTokens         string    `db:"input_tokens"`
	OutputTokens        string    `db:"output_tokens"`
	CacheReadTokens     string    `db:"cache_read_input_tokens"`
	Cache5mTokens       string    `db:"cache_5m_input_tokens"`
	Cache1hTokens       string    `db:"cache_1h_input_tokens"`
	ActiveMilliseconds  string    `db:"active_milliseconds"`
	RuntimeCostUSD      string    `db:"runtime_cost_usd"`
}

type runtimeUsagePointRow struct {
	SessionUUID         string    `db:"session_uuid"`
	WorkspaceUUID       string    `db:"workspace_uuid"`
	WorkspaceName       string    `db:"workspace_name"`
	WorkspaceExternalID string    `db:"workspace_external_id"`
	ProcessedAt         time.Time `db:"processed_at"`
	EventID             int64     `db:"id"`
	ActiveMilliseconds  string    `db:"active_milliseconds"`
	RuntimeCostUSD      string    `db:"runtime_cost_usd"`
	Model               string    `db:"model"`
	ServiceAccountID    string    `db:"service_account_id"`
	ServiceAccountName  string    `db:"service_account_name"`
}

type sessionEventPageMapperParams struct {
	WorkspaceUUID     string
	SessionExternalID string
	ThreadExternalID  string
	PrimaryOnly       bool
	FetchLimit        int
	CursorID          int64
	CursorProcessedAt *time.Time
	ProcessedOnly     bool
	PendingOnly       bool
	Descending        bool
	Types             []string
	CreatedAtGT       *time.Time
	CreatedAtGTE      *time.Time
	CreatedAtLT       *time.Time
	CreatedAtLTE      *time.Time
}

type SessionEventMapper interface {
	BeginTitleEnqueue(ctx context.Context) error
	RollbackTitleEnqueue(ctx context.Context) error
	ReleaseTitleEnqueue(ctx context.Context) error
	FirstUserMessageUUID(ctx context.Context, workspaceUUID, sessionExternalID string) (string, error)
	FindByUUID(ctx context.Context, workspaceUUID, sessionUUID, eventUUID string) (sessionEventRow, error)
	HasAcceptedToolControl(ctx context.Context, workspaceUUID, sessionExternalID, publicID, historyID string) (bool, error)
	MarkInputProcessed(ctx context.Context, workspaceUUID, sessionExternalID, eventExternalID string, processedAt time.Time) (sessionEventRow, bool, error)
	MarkInputProcessedByUUID(ctx context.Context, workspaceUUID, sessionUUID, eventUUID string, processedAt time.Time) (sessionEventRow, bool, error)
	HasInputBlockingIdle(ctx context.Context, workspaceUUID, sessionExternalID, threadID string, at time.Time) (bool, error)
	FindCursor(ctx context.Context, workspaceUUID, sessionExternalID, eventExternalID string) (sessionEventCursorRow, bool, error)
	FindLatestProcessedAt(ctx context.Context, workspaceUUID, sessionExternalID string) (sessionEventTimeRow, bool, error)
	FindLatestTurnStart(ctx context.Context, workspaceUUID, sessionExternalID, threadID string) (sessionEventRow, bool, error)
	FindLatestStatus(ctx context.Context, workspaceUUID, sessionExternalID, threadID string) (sessionEventRow, bool, error)
	FindLatestSessionRunning(ctx context.Context, workspaceUUID, sessionExternalID string) (sessionEventRow, bool, error)
	Insert(ctx context.Context, params sessionEventWriteParams) (sessionEventRow, error)
	InsertIfAbsent(ctx context.Context, params sessionEventWriteParams) (sessionEventRow, bool, error)
	InsertBatchIfAbsent(ctx context.Context, params sessionEventBatchWriteParams) ([]sessionEventRow, error)
	FindByExternalID(ctx context.Context, workspaceUUID, sessionExternalID, eventExternalID string) (sessionEventRow, error)
	FindOpenModelRequestStarts(ctx context.Context, workspaceUUID, sessionUUID, threadExternalID string) ([]sessionEventRow, error)
	FindAssistantEchoKeys(ctx context.Context, workspaceUUID, sessionExternalID, requestID, source string) ([]string, error)
	ListPage(ctx context.Context, params sessionEventPageMapperParams) ([]sessionEventRow, error)
	ListPageByWriteOrder(ctx context.Context, params sessionEventPageMapperParams) ([]sessionEventRow, error)
	ChildSessionToolUseIDs(ctx context.Context, workspaceUUID, sessionExternalID string, eventTypes, toolUseIDs []string) ([]string, error)
	SoftDeleteBySession(ctx context.Context, workspaceUUID, sessionExternalID string) (int64, error)
	ListSessionEventsForActivation(
		ctx context.Context,
		organizationUUID string,
		workspaceUUID string,
		sessionUUID string,
	) ([]sessionEventRow, error)
	ListRuntimeUsagePoints(ctx context.Context, params runtimeUsageQuery) ([]runtimeUsagePointRow, error)
	ListAdminUsagePoints(ctx context.Context, params adminUsageQuery) ([]adminUsagePointRow, error)
}
