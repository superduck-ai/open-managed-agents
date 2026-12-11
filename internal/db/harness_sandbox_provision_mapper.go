package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessSandboxProvisionMapper -sql ./harness_sandbox_provision_mapper.xml -out ./harness_sandbox_provision_mapper.sqlmap.gen.go -dialect postgres

type harnessProvisionSessionRow struct {
	UUID             string     `db:"uuid"`
	ExternalID       string     `db:"external_id"`
	OrganizationUUID string     `db:"organization_uuid"`
	WorkspaceUUID    string     `db:"workspace_uuid"`
	ExecutionRuntime string     `db:"execution_runtime"`
	Status           string     `db:"status"`
	ArchivedAt       *time.Time `db:"archived_at"`
	DeletedAt        *time.Time `db:"deleted_at"`
}

type harnessSandboxProvisionRow struct {
	UUID             string     `db:"uuid"`
	OrganizationUUID string     `db:"organization_uuid"`
	WorkspaceUUID    string     `db:"workspace_uuid"`
	SessionUUID      string     `db:"session_uuid"`
	CodeSessionUUID  string     `db:"code_session_uuid"`
	Generation       int64      `db:"generation"`
	State            string     `db:"state"`
	Attempt          int        `db:"attempt"`
	MaxAttempts      int        `db:"max_attempts"`
	DeadlineAt       time.Time  `db:"deadline_at"`
	WorkerUUID       *string    `db:"worker_uuid"`
	SandboxUUID      *string    `db:"sandbox_uuid"`
	NextRetryAt      time.Time  `db:"next_retry_at"`
	PublishedAt      *time.Time `db:"published_at"`
	LeaseExpiresAt   *time.Time `db:"lease_expires_at"`
	LastError        string     `db:"last_error"`
	CreatedAt        time.Time  `db:"created_at"`
	UpdatedAt        time.Time  `db:"updated_at"`
}

type harnessFailedWaitingToolRow struct {
	OrganizationUUID  string  `db:"organization_uuid"`
	WorkspaceUUID     string  `db:"workspace_uuid"`
	SessionUUID       string  `db:"session_uuid"`
	ThreadUUID        string  `db:"thread_uuid"`
	ThreadExternalID  *string `db:"thread_external_id"`
	CodeSessionUUID   string  `db:"code_session_uuid"`
	ExecutionTurnUUID string  `db:"execution_turn_uuid"`
	ToolUUID          string  `db:"tool_uuid"`
	CallID            string  `db:"call_id"`
	ToolName          string  `db:"tool_name"`
	Generation        int64   `db:"generation"`
	LastError         string  `db:"last_error"`
}

type harnessSandboxProvisionInsertParams struct {
	UUID             string
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	CodeSessionUUID  string
	Generation       int64
	MaxAttempts      int
	DeadlineAt       time.Time
	NextRetryAt      time.Time
}

type harnessSandboxProvisionRunningParams struct {
	CodeSessionUUID string
	Generation      int64
	Attempt         int
	WorkerUUID      string
	LeaseExpiresAt  time.Time
}

type harnessSandboxProvisionRetryParams struct {
	UUID        string
	Generation  int64
	Attempt     int
	WorkerUUID  string
	NextRetryAt time.Time
	LastError   string
}

type harnessSandboxProvisionFailParams struct {
	UUID       string
	Generation int64
	Attempt    int
	WorkerUUID string
	LastError  string
}

type HarnessSandboxProvisionMapper interface {
	LockSessionByUUID(ctx context.Context, sessionUUID string) (harnessProvisionSessionRow, bool, error)
	LockCodeSessionByUUID(ctx context.Context, codeSessionUUID string) (codeSessionRow, bool, error)
	FindActiveForCodeSession(ctx context.Context, codeSessionUUID string) (harnessSandboxProvisionRow, bool, error)
	LockByCodeSessionAndGeneration(ctx context.Context, codeSessionUUID string, generation int64) (harnessSandboxProvisionRow, bool, error)
	LockByUUID(ctx context.Context, provisionUUID string) (harnessSandboxProvisionRow, bool, error)
	MaxGenerationForCodeSession(ctx context.Context, codeSessionUUID string) (int64, error)
	Insert(ctx context.Context, params harnessSandboxProvisionInsertParams) (harnessSandboxProvisionRow, error)
	ParkToolWaitingSandbox(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int, generation int64) (int64, error)
	MarkPublished(ctx context.Context, codeSessionUUID string, generation int64, attempt int) error
	ListDispatchable(ctx context.Context, limit int) ([]harnessSandboxProvisionRow, error)
	MarkRunning(ctx context.Context, params harnessSandboxProvisionRunningParams) (int64, error)
	BindSandboxUUID(ctx context.Context, provisionUUID string, generation int64, attempt int, workerUUID, sandboxUUID string) (int64, error)
	RenewLease(ctx context.Context, provisionUUID string, generation int64, attempt int, workerUUID string, leaseExpiresAt time.Time) (int64, error)
	MarkReady(ctx context.Context, provisionUUID string, generation int64, attempt int, workerUUID string) (int64, error)
	MarkReadyFromQueued(ctx context.Context, provisionUUID string, generation int64, attempt int) (int64, error)
	ReleaseWaitingToolsForGeneration(ctx context.Context, sessionUUID string, generation int64) (int64, error)
	ReleaseReadyWaitingTools(ctx context.Context, limit int) (int64, error)
	ScheduleRetry(ctx context.Context, params harnessSandboxProvisionRetryParams) (int64, error)
	MarkFailed(ctx context.Context, params harnessSandboxProvisionFailParams) (int64, error)
	CancelByUUID(ctx context.Context, provisionUUID string, generation int64) (int64, error)
	FailQueuedByUUID(ctx context.Context, provisionUUID string, generation int64, attempt int, lastError string) (int64, error)
	ListExpiredRunning(ctx context.Context, limit int) ([]harnessSandboxProvisionRow, error)
	RecoverExpiredToRetry(ctx context.Context, provisionUUID string, generation int64, attempt int, nextRetryAt time.Time, lastError string) (int64, error)
	RecoverExpiredToFailed(ctx context.Context, provisionUUID string, generation int64, attempt int, lastError string) (int64, error)
	ListFailedWaitingToolsForGeneration(ctx context.Context, sessionUUID string, generation int64, limit int) ([]harnessFailedWaitingToolRow, error)
	ListFailedWaitingTools(ctx context.Context, limit int) ([]harnessFailedWaitingToolRow, error)
	CancelActiveBySession(ctx context.Context, sessionUUID string) error
	CancelQueuedWithoutWaitingTools(ctx context.Context, sessionUUID string) error
	DeleteBySession(ctx context.Context, sessionUUID string) error
}
