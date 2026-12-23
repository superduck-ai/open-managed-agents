package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SessionThreadMapper -sql ./session_thread_mapper.xml -out ./session_thread_mapper.sqlmap.gen.go -dialect postgres

type sessionThreadRow struct {
	Activity               sessionActivityProjection `db:"activity"`
	UUID                   string                    `db:"uuid"`
	ExternalID             string                    `db:"external_id"`
	OrganizationUUID       string                    `db:"organization_uuid"`
	WorkspaceUUID          string                    `db:"workspace_uuid"`
	SessionUUID            string                    `db:"session_uuid"`
	SessionExternalID      string                    `db:"session_external_id"`
	ParentThreadUUID       *string                   `db:"parent_thread_uuid"`
	ParentThreadExternalID *string                   `db:"parent_thread_external_id"`
	AgentSnapshot          []byte                    `db:"agent_snapshot"`
	Status                 string                    `db:"status"`
	StatsInitialized       bool                      `db:"stats_initialized"`
	UsageInitialized       bool                      `db:"usage_initialized"`
	Usage                  []byte                    `db:"usage"`
	Stats                  []byte                    `db:"stats"`
	CreatedAt              time.Time                 `db:"created_at"`
	UpdatedAt              time.Time                 `db:"updated_at"`
	ArchivedAt             *time.Time                `db:"archived_at"`
	DeletedAt              *time.Time                `db:"deleted_at"`
}

type sessionEventThreadRow struct {
	UUID          string `db:"uuid"`
	ExternalID    string `db:"external_id"`
	Status        string `db:"status"`
	AgentSnapshot []byte `db:"agent_snapshot"`
}

type primaryThreadIdentity struct {
	UUID       string `db:"uuid"`
	ExternalID string `db:"external_id"`
}

type sessionThreadNameRow struct {
	ExternalID string `db:"external_id"`
	Name       string `db:"name"`
}

type sessionEventStateRow struct {
	UUID                   string `db:"uuid"`
	ExternalID             string `db:"external_id"`
	Status                 string `db:"status"`
	AgentSnapshot          []byte `db:"agent_snapshot"`
	WorkerExternalID       string `db:"worker_external_id"`
	WorkerRecordStatus     string `db:"worker_record_status"`
	WorkerTurnStarted      bool   `db:"worker_turn_started"`
	WorkerStatus           string `db:"worker_status"`
	WorkerExternalMetadata []byte `db:"worker_external_metadata"`
}

func (r sessionEventStateRow) primary(session Session) SessionThread {
	return SessionThread{
		UUID: r.UUID, ExternalID: r.ExternalID, Status: r.Status, AgentSnapshot: r.AgentSnapshot,
		OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID,
		SessionUUID: session.UUID, SessionExternalID: session.ExternalID,
	}
}

func (r sessionEventStateRow) worker() codeSessionInputStateRow {
	return codeSessionInputStateRow{
		ExternalID:             r.WorkerExternalID,
		Status:                 r.WorkerRecordStatus,
		WorkerTurnStarted:      r.WorkerTurnStarted,
		WorkerStatus:           r.WorkerStatus,
		WorkerExternalMetadata: r.WorkerExternalMetadata,
	}
}

type sessionThreadWriteParams struct {
	UUID                   string
	ExternalID             string
	OrganizationUUID       string
	WorkspaceUUID          string
	SessionUUID            string
	SessionExternalID      string
	ParentThreadUUID       *string
	ParentThreadExternalID *string
	AgentSnapshot          []byte
	Status                 string
	StatsInitialized       bool
	UsageInitialized       bool
	Usage                  []byte
	Stats                  []byte
	CreatedAt              time.Time
}

type sessionThreadPageMapperParams struct {
	WorkspaceUUID     string
	SessionExternalID string
	FetchLimit        int
	Cursor            *SessionThreadPageCursor
	Statuses          []string
}

// SessionThreadMapper contains queries whose primary table is session_threads.
type SessionThreadMapper interface {
	ListSubagentNames(ctx context.Context, workspaceUUID string, externalIDs []string) ([]sessionThreadNameRow, error)
	Insert(ctx context.Context, params sessionThreadWriteParams) (sessionThreadRow, error)
	InsertIfAbsent(ctx context.Context, params sessionThreadWriteParams) (sessionThreadRow, bool, error)
	FindEventPrimary(ctx context.Context, workspaceUUID, sessionUUID string) (sessionEventThreadRow, error)
	LockEventPrimaryAndInputState(ctx context.Context, workspaceUUID, sessionUUID string) (sessionEventStateRow, error)
	FindEventThread(ctx context.Context, workspaceUUID, sessionUUID, threadExternalID string) (sessionEventThreadRow, error)
	HasActiveThread(ctx context.Context, workspaceUUID, sessionUUID string) (bool, error)
	HasOtherActiveThread(ctx context.Context, workspaceUUID, sessionUUID, excludeThreadUUID string) (bool, error)
	FindPrimary(ctx context.Context, workspaceUUID, sessionExternalID string) (sessionThreadRow, error)
	FindPrimaryIdentity(ctx context.Context, workspaceUUID, sessionExternalID string) (primaryThreadIdentity, bool, error)
	FindByUUID(ctx context.Context, orgUUID, workspaceUUID, sessionUUID, threadUUID string) (sessionThreadRow, error)
	FindByExternalID(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (sessionThreadRow, error)
	ListPage(ctx context.Context, params sessionThreadPageMapperParams) ([]sessionThreadRow, error)
	List(ctx context.Context, workspaceUUID, sessionExternalID string) ([]sessionThreadRow, error)
	SetStatus(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID, status string) (int64, error)
	SettleIdleState(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string, usage []byte) error
	Archive(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (sessionThreadRow, error)
	SoftDeleteBySession(ctx context.Context, workspaceUUID, sessionExternalID string) (int64, error)
}
