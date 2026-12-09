package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper CloudHarnessMapper -sql ./cloud_harness_mapper.xml -out ./cloud_harness_mapper.sqlmap.gen.go -dialect postgres

type harnessTurnRow struct {
	UUID                string  `db:"uuid"`
	SessionUUID         string  `db:"session_uuid"`
	ThreadUUID          string  `db:"thread_uuid"`
	InputEventUUID      string  `db:"input_event_uuid"`
	State               string  `db:"state"`
	WorkerEpoch         int64   `db:"worker_epoch"`
	Attempts            int     `db:"attempts"`
	TurnNumber          int     `db:"turn_number"`
	StepNumber          int     `db:"step_number"`
	TaskUUID            *string `db:"task_uuid"`
	ToolUUID            *string `db:"tool_uuid"`
	TaskKind            string  `db:"task_kind"`
	ParentTurnUUID      *string `db:"parent_turn_uuid"`
	DelegationToolUUID  *string `db:"delegation_tool_uuid"`
	ResumeInputUUID     *string `db:"resume_input_uuid"`
	ResumeInputKind     string  `db:"resume_input_kind"`
	WakePending         bool    `db:"wake_pending"`
	CompactAfterTools   bool    `db:"compact_after_tools"`
	PreCompactionTokens int64   `db:"pre_compaction_tokens"`
	Compactions         int     `db:"compactions"`
	CompactContinue     bool    `db:"compact_continue"`
	CompactionReport    string  `db:"compaction_report"`
}

type harnessWakeRow struct {
	UUID             string `db:"uuid"`
	OrganizationUUID string `db:"organization_uuid"`
	WorkspaceUUID    string `db:"workspace_uuid"`
	SessionUUID      string `db:"session_uuid"`
	ThreadUUID       string `db:"thread_uuid"`
	ResumeInputUUID  string `db:"resume_input_uuid"`
	Kind             string `db:"resume_input_kind"`
}

type harnessInterruptParams struct {
	Ref      HarnessTurnRef
	State    string
	TaskUUID *string
	ToolUUID *string
	Kind     string
}

type harnessClaimParams struct {
	Ref             HarnessTurnRef
	CodeSessionUUID string
	TokenHash       string
	LeaseUntil      time.Time
}

type harnessLeaseParams struct {
	Lease      HarnessTurnLease
	LeaseUntil time.Time
}

type harnessFinishParams struct {
	Lease HarnessTurnLease
	State string
}

type harnessToolRow struct {
	UUID               string     `db:"uuid"`
	MessageID          string     `db:"message_id"`
	CallIndex          int        `db:"call_index"`
	CallID             string     `db:"call_id"`
	Name               string     `db:"tool_name"`
	Arguments          []byte     `db:"arguments"`
	ApprovalRequired   bool       `db:"approval_required"`
	Decision           string     `db:"decision"`
	DenyMessage        string     `db:"deny_message"`
	Result             *string    `db:"result_text"`
	ResultMedia        *string    `db:"result_media"`
	Failed             bool       `db:"result_failed"`
	SubagentThreadUUID *string    `db:"subagent_thread_uuid"`
	Pool               string     `db:"pool"`
	DispatchState      string     `db:"dispatch_state"`
	PublishedAt        *time.Time `db:"published_at"`
	DispatchedAt       *time.Time `db:"dispatched_at"`
	SandboxCallUUID    *string    `db:"sandbox_call_uuid"`
}

type harnessTaskParams struct {
	Lease    HarnessTurnLease
	TaskUUID string
	ToolUUID string
	Kind     string
	State    string
}

type harnessToolInsertParams struct {
	Key               harnessThreadKey
	ExecutionTurnUUID string
	TurnUUID          string
	MessageID         string
	CallIndex         int
	ToolUUID          string
	CallID            string
	Name              string
	Arguments         string
	ApprovalRequired  bool
	Pool              string
	DispatchState     string
}

type harnessToolExecutionRow struct {
	OrganizationUUID      string  `db:"organization_uuid"`
	WorkspaceUUID         string  `db:"workspace_uuid"`
	SessionUUID           string  `db:"session_uuid"`
	SessionExternalID     string  `db:"session_external_id"`
	ThreadUUID            string  `db:"thread_uuid"`
	ThreadExternalID      *string `db:"thread_external_id"`
	CodeSessionUUID       string  `db:"code_session_uuid"`
	CodeSessionExternalID string  `db:"code_session_external_id"`
	ExecutionTurnUUID     string  `db:"execution_turn_uuid"`
	MessageID             string  `db:"message_id"`
	ToolUUID              string  `db:"tool_uuid"`
	CallID                string  `db:"call_id"`
	ToolName              string  `db:"tool_name"`
	Arguments             []byte  `db:"arguments"`
	Decision              string  `db:"decision"`
	Pool                  string  `db:"pool"`
	DispatchState         string  `db:"dispatch_state"`
	Result                *string `db:"result_text"`
	TurnState             string  `db:"turn_state"`
	WorkerEpoch           int64   `db:"worker_epoch"`
}

type harnessUnsettledSandboxEventRow struct {
	OrganizationUUID string     `db:"organization_uuid"`
	WorkspaceUUID    string     `db:"workspace_uuid"`
	SessionUUID      string     `db:"session_uuid"`
	ThreadUUID       string     `db:"thread_uuid"`
	CodeSessionUUID  string     `db:"code_session_uuid"`
	CallUUID         string     `db:"call_uuid"`
	ToolUUID         string     `db:"tool_uuid"`
	ToolName         string     `db:"tool_name"`
	Attempt          int        `db:"attempt"`
	State            string     `db:"state"`
	ResultBytes      *int64     `db:"result_bytes"`
	ResultSHA256     *string    `db:"result_sha256"`
	FinishedAt       *time.Time `db:"finished_at"`
	UpdatedAt        time.Time  `db:"updated_at"`
}

type harnessToolDecisionParams struct {
	Ref         HarnessTurnRef
	ToolUUID    string
	Decision    string
	DenyMessage string
}

type harnessResumeWaitingParams struct {
	Ref        HarnessTurnRef
	FromState  string
	ResumeKind string
	TaskUUID   string
	ToolUUID   string
	Kind       string
	InputUUID  string
}

type harnessToolResultParams struct {
	Ref      HarnessTurnRef
	ToolUUID string
	Text     string
	Media    *string
	Failed   bool
}

type harnessCompactionMarkParams struct {
	Lease               HarnessTurnLease
	PreCompactionTokens int64
}

type harnessStartCompactionParams struct {
	Lease               HarnessTurnLease
	TaskUUID            string
	CompactContinue     bool
	PreCompactionTokens int64
	Report              string
}

type harnessCompactionContinueParams struct {
	Lease    HarnessTurnLease
	TaskUUID string
}

type harnessToolEventScopeRow struct {
	SessionUUID           string `db:"session_uuid"`
	SessionExternalID     string `db:"session_external_id"`
	CodeSessionExternalID string `db:"code_session_external_id"`
	ThreadUUID            string `db:"thread_uuid"`
}

type CloudHarnessMapper interface {
	CreateForInput(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, error)
	InterruptTurn(ctx context.Context, params harnessInterruptParams) (int64, error)
	Find(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, bool, error)
	FindCurrentTurn(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, bool, error)
	Lock(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, bool, error)
	LockCurrentTurn(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, bool, error)
	ListActiveChildTurns(ctx context.Context, sessionUUID string) ([]harnessTurnRow, error)
	LockWaitingChoice(ctx context.Context, ref HarnessTurnRef) (harnessTurnRow, bool, error)
	FindResumeWork(ctx context.Context, ref HarnessTurnRef, kind string) (harnessTurnRow, bool, error)
	ResumeWaitingTools(ctx context.Context, params harnessResumeWaitingParams) (int64, error)
	AdvanceRunningTools(ctx context.Context, params harnessResumeWaitingParams) (int64, error)
	ParkWaitingSubagent(ctx context.Context, params harnessResumeWaitingParams) (int64, error)
	ResumeWaitingCompaction(ctx context.Context, params harnessResumeWaitingParams) (int64, error)
	AdvanceRunningCompaction(ctx context.Context, params harnessResumeWaitingParams) (int64, error)
	FindToolEventScope(ctx context.Context, organizationUUID, workspaceUUID, codeSessionUUID, threadID string) (harnessToolEventScopeRow, bool, error)
	ListDispatchableToolExecutions(ctx context.Context, limit int) ([]harnessToolExecutionRow, error)
	FindToolExecution(ctx context.Context, ref HarnessTurnRef, toolUUID string) (harnessToolExecutionRow, bool, error)
	QueueBatchToolExecutions(ctx context.Context, ref HarnessTurnRef, toolUUID string) (int64, error)
	MarkToolExecutionPublished(ctx context.Context, ref HarnessTurnRef, toolUUID string) error
	MarkToolExecutionDispatched(ctx context.Context, ref HarnessTurnRef, toolUUID, sandboxCallUUID string) (int64, error)
	CancelTurnToolExecutions(ctx context.Context, ref HarnessTurnRef) error
	ListUnsettledSandboxToolEvents(ctx context.Context, limit int) ([]harnessUnsettledSandboxEventRow, error)
	ParkTool(ctx context.Context, params harnessLeaseParams, toolUUID string) (int64, error)
	ListReadyInputs(ctx context.Context, limit int) ([]harnessWakeRow, error)
	MarkInputPublished(ctx context.Context, ref HarnessTurnRef, inputUUID string) error
	GrantModelLease(ctx context.Context, params harnessClaimParams) (int64, error)
	Claim(ctx context.Context, params harnessLeaseParams) (int64, error)
	RenewTurn(ctx context.Context, params harnessLeaseParams) (int64, error)
	RenewModelLease(ctx context.Context, params harnessLeaseParams) (int64, error)
	RevokeModelLease(ctx context.Context, lease HarnessTurnLease) error
	ReleaseTurn(ctx context.Context, lease HarnessTurnLease) (int64, error)
	StartModel(ctx context.Context, lease HarnessTurnLease) (int64, error)
	LockModelLease(ctx context.Context, lease HarnessTurnLease) (int64, error)
	Finish(ctx context.Context, params harnessFinishParams) (int64, error)
	InsertTool(ctx context.Context, params harnessToolInsertParams) (int64, error)
	FindTool(ctx context.Context, ref HarnessTurnRef, toolUUID string) (harnessToolRow, bool, error)
	ListTools(ctx context.Context, ref HarnessTurnRef) ([]harnessToolRow, error)
	ListToolBatch(ctx context.Context, ref HarnessTurnRef, toolUUID string) ([]harnessToolRow, error)
	CountExecutionTools(ctx context.Context, ref HarnessTurnRef) (int, error)
	DecideTool(ctx context.Context, params harnessToolDecisionParams) (int64, error)
	MarkToolDelegated(ctx context.Context, ref HarnessTurnRef, toolUUID, subagentThreadUUID string) (int64, error)
	FinishTool(ctx context.Context, params harnessToolResultParams) (int64, error)
	AdvanceTask(ctx context.Context, params harnessTaskParams) (int64, error)
	MarkCompactAfterTools(ctx context.Context, params harnessCompactionMarkParams) (int64, error)
	StartCompaction(ctx context.Context, params harnessStartCompactionParams) (int64, error)
	AdvanceCompactionContinue(ctx context.Context, params harnessCompactionContinueParams) (int64, error)
	DeleteToolCalls(ctx context.Context, scope harnessConversationScope) error
}
