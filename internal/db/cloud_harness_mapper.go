package db

import (
	"context"
	"encoding/json"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper CloudHarnessMapper -sql ./cloud_harness_mapper.xml -out ./cloud_harness_mapper.sqlmap.gen.go -dialect postgres

type HarnessLLMRetryState struct {
	TurnUUID       string     `json:"turn_uuid"`
	TaskUUID       string     `json:"task_uuid"`
	StepNumber     int        `json:"step_number"`
	Provider       string     `json:"provider"`
	PolicyKey      string     `json:"policy_key"`
	RetryID        string     `json:"retry_id"`
	Retry          int        `json:"retry"`
	NextDispatchAt *time.Time `json:"next_dispatch_at,omitempty"`
}

type HarnessContinuationMessage struct {
	ID     string                     `json:"id"`
	Text   string                     `json:"text"`
	Source *harness.UserMessageSource `json:"source,omitempty"`
}

type HarnessTraceAnchor struct {
	TraceID          string
	TurnSpanID       string
	ParentSpanID     string
	TraceState       string
	Sampled          bool
	TurnStartedAt    int64
	SegmentStartedAt int64
}

type harnessTurnRow struct {
	LeaseTokenHash      *string `db:"lease_token_hash"`
	HasLeaseExpiry      bool    `db:"has_lease_expiry"`
	ModelLeaseMS        int64   `db:"model_lease_ms"`
	TurnLeaseMS         int64   `db:"turn_lease_ms"`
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
	HitMaxTokens        bool    `db:"hit_max_tokens"`
	HasCompactionReport bool    `db:"has_compaction_report"`
	TraceID             string  `db:"trace_id"`
	TurnSpanID          string  `db:"turn_span_id"`
	ParentSpanID        string  `db:"parent_span_id"`
	TraceState          string  `db:"trace_state"`
	TraceSampled        bool    `db:"trace_sampled"`
	TurnStartedAt       int64   `db:"turn_started_at"`
	SegmentStartedAt    int64   `db:"segment_started_at"`
	LLMRetryRaw         *string `db:"llm_retry"`
	TurnContinuations   int     `db:"turn_continuations"`
	ContinueMessagesRaw *string `db:"continue_messages"`
}

func (r harnessTurnRow) canContinueTurn() bool {
	return r.TurnContinuations < HarnessMaxTurnContinuations
}

func (r harnessTurnRow) continueMessages(task HarnessTask) []HarnessContinuationMessage {
	if task.Kind != HarnessTurnContinueTask {
		return nil
	}
	messages, err := r.decodeContinueMessages()
	if err != nil {
		return nil
	}
	return messages
}

func (r harnessTurnRow) decodeContinueMessages() ([]HarnessContinuationMessage, error) {
	if r.ContinueMessagesRaw == nil || *r.ContinueMessagesRaw == "" {
		return nil, nil
	}
	var messages []HarnessContinuationMessage
	if err := json.Unmarshal([]byte(*r.ContinueMessagesRaw), &messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (r harnessTurnRow) llmRetry(task HarnessTask) *HarnessLLMRetryState {
	if r.LLMRetryRaw == nil || *r.LLMRetryRaw == "" {
		return nil
	}
	var state HarnessLLMRetryState
	if err := json.Unmarshal([]byte(*r.LLMRetryRaw), &state); err != nil {
		return nil
	}
	if state.Retry <= 0 || state.TurnUUID != r.UUID || state.TaskUUID != task.UUID || state.StepNumber != r.StepNumber {
		return nil
	}
	return &state
}

func (r harnessTurnRow) traceAnchor() HarnessTraceAnchor {
	return HarnessTraceAnchor{
		TraceID:          r.TraceID,
		TurnSpanID:       r.TurnSpanID,
		ParentSpanID:     r.ParentSpanID,
		TraceState:       r.TraceState,
		Sampled:          r.TraceSampled,
		TurnStartedAt:    r.TurnStartedAt,
		SegmentStartedAt: r.SegmentStartedAt,
	}
}

type harnessCreateTurnParams struct {
	Ref   HarnessTurnRef
	Trace HarnessTraceAnchor
}

type harnessWakeRow struct {
	Position         int64  `db:"position"`
	Ceiling          int64  `db:"ceiling"`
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
	LeaseUntil      *time.Time
	WorkerID        *string
}

type harnessFastClaimParams struct {
	Ref        HarnessTurnRef
	TokenHash  string
	LeaseUntil *time.Time
	WorkerID   *string
	Trace      HarnessTraceAnchor
}

type harnessFastClaimRow struct {
	WorkerEpoch                  int64           `db:"worker_epoch"`
	TurnNumber                   int             `db:"turn_number"`
	StepNumber                   int             `db:"step_number"`
	HasWatermark                 bool            `db:"has_watermark"`
	TailSeq                      int64           `db:"tail_seq"`
	CheckpointSeq                int64           `db:"checkpoint_seq"`
	CompactedThroughSeq          int64           `db:"compacted_through_seq"`
	LatestMessageAt              *time.Time      `db:"latest_message_at"`
	ServerNow                    *time.Time      `db:"server_now"`
	TokenAnchor                  json.RawMessage `db:"token_anchor"`
	SessionActivityActiveThreads int             `db:"s_activity_active_threads"`
	SessionActivityUnionMicros   int64           `db:"s_activity_union_micros"`
	SessionActivitySumMicros     int64           `db:"s_activity_sum_micros"`
	SessionActivityLastAt        *time.Time      `db:"s_activity_last_at"`
	SessionRuntimeRunningSince   *time.Time      `db:"s_runtime_running_since"`
	SessionUUID                  string          `db:"s_uuid"`
	SessionExternalID            string          `db:"s_external_id"`
	SessionOrganizationUUID      string          `db:"s_organization_uuid"`
	SessionWorkspaceUUID         string          `db:"s_workspace_uuid"`
	SessionCreatedByAPIKeyUUID   *string         `db:"s_created_by_api_key_uuid"`
	SessionEnvironmentUUID       string          `db:"s_environment_uuid"`
	SessionEnvironmentExtID      string          `db:"s_environment_external_id"`
	SessionAgentUUID             string          `db:"s_agent_uuid"`
	SessionAgentExtID            string          `db:"s_agent_external_id"`
	SessionAgentVersion          int             `db:"s_agent_version"`
	SessionAgentSnapshot         []byte          `db:"s_agent_snapshot"`
	SessionDeploymentUUID        *string         `db:"s_deployment_uuid"`
	SessionDeploymentID          *string         `db:"s_deployment_external_id"`
	SessionTitle                 *string         `db:"s_title"`
	SessionMetadata              []byte          `db:"s_metadata"`
	SessionRuntimeUserUUID       *string         `db:"s_runtime_user_uuid"`
	SessionExecutionRuntime      string          `db:"s_execution_runtime"`
	SessionVaultIDs              sessionVaultIDs `db:"s_vault_ids"`
	SessionStatus                string          `db:"s_status"`
	SessionBudget                []byte          `db:"s_budget"`
	SessionBudgetReachedAt       *time.Time      `db:"s_budget_reached_at"`
	SessionBudgetRemovedAt       *time.Time      `db:"s_budget_removed_at"`
	SessionUsage                 []byte          `db:"s_usage"`
	SessionStats                 []byte          `db:"s_stats"`
	SessionOutcomeEvaluations    []byte          `db:"s_outcome_evaluations"`
	SessionCreatedAt             time.Time       `db:"s_created_at"`
	SessionUpdatedAt             time.Time       `db:"s_updated_at"`
	SessionArchivedAt            *time.Time      `db:"s_archived_at"`
	SessionDeletedAt             *time.Time      `db:"s_deleted_at"`
	CodeUUID                     string          `db:"cs_uuid"`
	CodeExternalID               string          `db:"cs_external_id"`
	CodeOrganizationUUID         string          `db:"cs_organization_uuid"`
	CodeWorkspaceUUID            string          `db:"cs_workspace_uuid"`
	CodeSessionUUID              string          `db:"cs_session_uuid"`
	CodeSessionExternalID        string          `db:"cs_session_external_id"`
	CodeEnvironmentUUID          string          `db:"cs_environment_uuid"`
	CodeEnvironmentExtID         string          `db:"cs_environment_external_id"`
	CodeWorkDir                  string          `db:"cs_work_dir"`
	CodePermissionMode           string          `db:"cs_permission_mode"`
	CodeModel                    string          `db:"cs_model"`
	CodeStatus                   string          `db:"cs_status"`
	CodeMetadata                 []byte          `db:"cs_metadata"`
	CodeConnectionStatus         string          `db:"cs_connection_status"`
	CodeLastInternalSeq          int64           `db:"cs_last_internal_sequence_num"`
	CodeLastWorkerConnectedAt    *time.Time      `db:"cs_last_worker_connected_at"`
	CodeLastWorkerActivityAt     *time.Time      `db:"cs_last_worker_activity_at"`
	CodeCurrentWorkerEpoch       int64           `db:"cs_current_worker_epoch"`
	CodeWorkerLeaseExpiresAt     *time.Time      `db:"cs_worker_lease_expires_at"`
	CodeWorkerRegisteredAt       *time.Time      `db:"cs_worker_registered_at"`
	CodeWorkerLastHeartbeatAt    *time.Time      `db:"cs_worker_last_heartbeat_at"`
	CodeWorkerTokenSessionID     *string         `db:"cs_worker_token_session_id"`
	CodeWorkerBinding            []byte          `db:"cs_worker_binding"`
	CodeWorkerStatus             string          `db:"cs_worker_status"`
	CodeWorkerTurnStarted        bool            `db:"cs_worker_turn_started"`
	CodeWorkerExternalMetadata   []byte          `db:"cs_worker_external_metadata"`
	CodeWorkerRequiresActionDet  []byte          `db:"cs_worker_requires_action_details"`
	CodeCreatedAt                time.Time       `db:"cs_created_at"`
	CodeUpdatedAt                time.Time       `db:"cs_updated_at"`
	CodeDeletedAt                *time.Time      `db:"cs_deleted_at"`
}

func (r harnessFastClaimRow) toSessionRow() sessionRow {
	return sessionRow{
		ActivityActiveThreads: r.SessionActivityActiveThreads,
		ActivityUnionMicros:   r.SessionActivityUnionMicros,
		ActivitySumMicros:     r.SessionActivitySumMicros,
		ActivityLastAt:        r.SessionActivityLastAt,
		RuntimeRunningSince:   r.SessionRuntimeRunningSince,
		UUID:                  r.SessionUUID,
		ExternalID:            r.SessionExternalID,
		OrganizationUUID:      r.SessionOrganizationUUID,
		WorkspaceUUID:         r.SessionWorkspaceUUID,
		CreatedByAPIKeyUUID:   r.SessionCreatedByAPIKeyUUID,
		EnvironmentUUID:       r.SessionEnvironmentUUID,
		EnvironmentExternalID: r.SessionEnvironmentExtID,
		AgentUUID:             r.SessionAgentUUID,
		AgentExternalID:       r.SessionAgentExtID,
		AgentVersion:          r.SessionAgentVersion,
		AgentSnapshot:         r.SessionAgentSnapshot,
		DeploymentUUID:        r.SessionDeploymentUUID,
		DeploymentID:          r.SessionDeploymentID,
		Title:                 r.SessionTitle,
		Metadata:              r.SessionMetadata,
		RuntimeUserUUID:       r.SessionRuntimeUserUUID,
		ExecutionRuntime:      r.SessionExecutionRuntime,
		VaultIDs:              r.SessionVaultIDs,
		Status:                r.SessionStatus,
		Budget:                r.SessionBudget,
		BudgetReachedAt:       r.SessionBudgetReachedAt,
		BudgetRemovedAt:       r.SessionBudgetRemovedAt,
		Usage:                 r.SessionUsage,
		Stats:                 r.SessionStats,
		OutcomeEvaluations:    r.SessionOutcomeEvaluations,
		CreatedAt:             r.SessionCreatedAt,
		UpdatedAt:             r.SessionUpdatedAt,
		ArchivedAt:            r.SessionArchivedAt,
		DeletedAt:             r.SessionDeletedAt,
	}
}

func (r harnessFastClaimRow) toCodeSessionRow() codeSessionRow {
	return codeSessionRow{
		UUID:                        r.CodeUUID,
		ExternalID:                  r.CodeExternalID,
		OrganizationUUID:            r.CodeOrganizationUUID,
		WorkspaceUUID:               r.CodeWorkspaceUUID,
		SessionUUID:                 r.CodeSessionUUID,
		SessionExternalID:           r.CodeSessionExternalID,
		EnvironmentUUID:             r.CodeEnvironmentUUID,
		EnvironmentExternalID:       r.CodeEnvironmentExtID,
		WorkDir:                     r.CodeWorkDir,
		PermissionMode:              r.CodePermissionMode,
		Model:                       r.CodeModel,
		Status:                      r.CodeStatus,
		Metadata:                    r.CodeMetadata,
		ConnectionStatus:            r.CodeConnectionStatus,
		LastInternalSequenceNum:     r.CodeLastInternalSeq,
		LastWorkerConnectedAt:       r.CodeLastWorkerConnectedAt,
		LastWorkerActivityAt:        r.CodeLastWorkerActivityAt,
		CurrentWorkerEpoch:          r.CodeCurrentWorkerEpoch,
		WorkerLeaseExpiresAt:        r.CodeWorkerLeaseExpiresAt,
		WorkerRegisteredAt:          r.CodeWorkerRegisteredAt,
		WorkerLastHeartbeatAt:       r.CodeWorkerLastHeartbeatAt,
		WorkerTokenSessionID:        r.CodeWorkerTokenSessionID,
		WorkerBinding:               r.CodeWorkerBinding,
		WorkerStatus:                r.CodeWorkerStatus,
		WorkerTurnStarted:           r.CodeWorkerTurnStarted,
		WorkerExternalMetadata:      r.CodeWorkerExternalMetadata,
		WorkerRequiresActionDetails: r.CodeWorkerRequiresActionDet,
		CreatedAt:                   r.CodeCreatedAt,
		UpdatedAt:                   r.CodeUpdatedAt,
		DeletedAt:                   r.CodeDeletedAt,
	}
}

func (r harnessFastClaimRow) watermarkRow() harnessWatermarkRow {
	return harnessWatermarkRow{
		TailSeq:             r.TailSeq,
		CheckpointSeq:       r.CheckpointSeq,
		CompactedThroughSeq: r.CompactedThroughSeq,
		LatestMessageAt:     r.LatestMessageAt,
		ServerNow:           r.ServerNow,
		TokenAnchor:         r.TokenAnchor,
	}
}

type harnessAbandonParams struct {
	Lease     HarnessTurnLease
	TokenHash string
}

type harnessLeaseParams struct {
	Lease      HarnessTurnLease
	LeaseUntil *time.Time
}

type harnessTokenRecoveryParams struct {
	SessionUUID    string
	ThreadUUID     string
	TurnUUID       string
	TokenHash      string
	InputUUID      string
	NextDispatchAt *time.Time
}

type harnessRunningRedisLeaseRow struct {
	WorkspaceUUID string `db:"workspace_uuid"`
	SessionUUID   string `db:"session_uuid"`
	ThreadUUID    string `db:"thread_uuid"`
	TurnUUID      string `db:"turn_uuid"`
	TokenHash     string `db:"lease_token_hash"`
}

type harnessClaimResultRow struct {
	WorkerEpoch         int64           `db:"worker_epoch"`
	HasWatermark        bool            `db:"has_watermark"`
	TailSeq             int64           `db:"tail_seq"`
	CheckpointSeq       int64           `db:"checkpoint_seq"`
	CompactedThroughSeq int64           `db:"compacted_through_seq"`
	LatestMessageAt     *time.Time      `db:"latest_message_at"`
	ServerNow           *time.Time      `db:"server_now"`
	TokenAnchor         json.RawMessage `db:"token_anchor"`
}

func (r harnessClaimResultRow) watermarkRow() harnessWatermarkRow {
	return harnessWatermarkRow{
		TailSeq:             r.TailSeq,
		CheckpointSeq:       r.CheckpointSeq,
		CompactedThroughSeq: r.CompactedThroughSeq,
		LatestMessageAt:     r.LatestMessageAt,
		ServerNow:           r.ServerNow,
		TokenAnchor:         r.TokenAnchor,
	}
}

type harnessFinishParams struct {
	Drained        bool
	AllowUnstarted bool
	Lease          HarnessTurnLease
	State          string
}

type harnessFinishSettleRow struct {
	InputExternalID     string     `db:"input_external_id"`
	InputProcessedAt    *time.Time `db:"input_processed_at"`
	NextPendingTurnUUID *string    `db:"next_pending_turn_uuid"`
}

type harnessLLMRetryParams struct {
	Lease          HarnessTurnLease
	RetryJSON      string
	NextDispatchAt *time.Time
}

type harnessToolRow struct {
	UUID                       string     `db:"uuid"`
	MessageID                  string     `db:"message_id"`
	CallIndex                  int        `db:"call_index"`
	CallID                     string     `db:"call_id"`
	Name                       string     `db:"tool_name"`
	Arguments                  []byte     `db:"arguments"`
	ApprovalRequired           bool       `db:"approval_required"`
	Decision                   string     `db:"decision"`
	DenyMessage                string     `db:"deny_message"`
	Result                     *string    `db:"result_text"`
	ResultMedia                *string    `db:"result_media"`
	Failed                     bool       `db:"result_failed"`
	SubagentThreadUUID         *string    `db:"subagent_thread_uuid"`
	Pool                       string     `db:"pool"`
	ConcurrencySafe            bool       `db:"concurrency_safe"`
	DispatchState              string     `db:"dispatch_state"`
	DispatchAttempt            int        `db:"dispatch_attempt"`
	SandboxProvisionGeneration int64      `db:"sandbox_provision_generation"`
	PublishedAt                *time.Time `db:"published_at"`
	DispatchedAt               *time.Time `db:"dispatched_at"`
	CreatedAt                  time.Time  `db:"created_at"`
	SandboxCallUUID            *string    `db:"sandbox_call_uuid"`
	ExecutionToolCount         int        `db:"execution_tool_count"`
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
	ConcurrencySafe   bool
	DispatchState     string
}

type harnessToolDispatchLockRow struct {
	TurnState       string  `db:"turn_state"`
	WorkerEpoch     int64   `db:"worker_epoch"`
	ToolUUID        *string `db:"tool_uuid"`
	Result          *string `db:"result_text"`
	DispatchState   *string `db:"dispatch_state"`
	DispatchAttempt *int    `db:"dispatch_attempt"`
	Pool            *string `db:"pool"`
}

type harnessToolEventTurnRow struct {
	UUID               string     `db:"uuid"`
	SessionUUID        string     `db:"session_uuid"`
	ThreadUUID         string     `db:"thread_uuid"`
	State              string     `db:"state"`
	TurnNumber         int        `db:"turn_number"`
	StepNumber         int        `db:"step_number"`
	TaskUUID           *string    `db:"task_uuid"`
	ToolUUID           *string    `db:"tool_uuid"`
	TaskKind           string     `db:"task_kind"`
	ResumeInputUUID    *string    `db:"resume_input_uuid"`
	ResumeInputKind    string     `db:"resume_input_kind"`
	WakePending        bool       `db:"wake_pending"`
	TraceID            string     `db:"trace_id"`
	TurnSpanID         string     `db:"turn_span_id"`
	ParentSpanID       string     `db:"parent_span_id"`
	TraceState         string     `db:"trace_state"`
	TraceSampled       bool       `db:"trace_sampled"`
	TurnStartedAt      int64      `db:"turn_started_at"`
	SegmentStartedAt   int64      `db:"segment_started_at"`
	ToolRowUUID        *string    `db:"tool_row_uuid"`
	MessageID          *string    `db:"message_id"`
	CallIndex          *int       `db:"call_index"`
	CallID             *string    `db:"call_id"`
	Name               *string    `db:"tool_name"`
	Arguments          []byte     `db:"arguments"`
	ApprovalRequired   *bool      `db:"approval_required"`
	Decision           *string    `db:"decision"`
	DenyMessage        *string    `db:"deny_message"`
	Result             *string    `db:"result_text"`
	ResultMedia        *string    `db:"result_media"`
	Failed             *bool      `db:"result_failed"`
	SubagentThreadUUID *string    `db:"subagent_thread_uuid"`
	Pool               *string    `db:"pool"`
	ConcurrencySafe    *bool      `db:"concurrency_safe"`
	DispatchState      *string    `db:"dispatch_state"`
	DispatchedAt       *time.Time `db:"dispatched_at"`
	CreatedAt          *time.Time `db:"created_at"`
	SandboxCallUUID    *string    `db:"sandbox_call_uuid"`
}

type harnessToolExecutionRow struct {
	OrganizationUUID                 string  `db:"organization_uuid"`
	WorkspaceUUID                    string  `db:"workspace_uuid"`
	SessionUUID                      string  `db:"session_uuid"`
	SessionExternalID                string  `db:"session_external_id"`
	ThreadUUID                       string  `db:"thread_uuid"`
	ThreadExternalID                 *string `db:"thread_external_id"`
	CodeSessionUUID                  string  `db:"code_session_uuid"`
	CodeSessionExternalID            string  `db:"code_session_external_id"`
	CodeSessionEnvironmentUUID       string  `db:"code_session_environment_uuid"`
	CodeSessionEnvironmentExternalID string  `db:"code_session_environment_external_id"`
	CodeSessionWorkDir               string  `db:"code_session_work_dir"`
	CodeSessionPermissionMode        string  `db:"code_session_permission_mode"`
	CodeSessionModel                 string  `db:"code_session_model"`
	CodeSessionStatus                string  `db:"code_session_status"`
	CodeSessionMetadata              []byte  `db:"code_session_metadata"`
	CodeSessionWorkerEpoch           int64   `db:"code_session_worker_epoch"`
	ExecutionTurnUUID                string  `db:"execution_turn_uuid"`
	MessageID                        string  `db:"message_id"`
	ToolUUID                         string  `db:"tool_uuid"`
	CallID                           string  `db:"call_id"`
	ToolName                         string  `db:"tool_name"`
	Arguments                        []byte  `db:"arguments"`
	Decision                         string  `db:"decision"`
	Pool                             string  `db:"pool"`
	DispatchState                    string  `db:"dispatch_state"`
	DispatchAttempt                  int     `db:"dispatch_attempt"`
	SandboxProvisionGeneration       int64   `db:"sandbox_provision_generation"`
	Result                           *string `db:"result_text"`
	TurnState                        string  `db:"turn_state"`
	WorkerEpoch                      int64   `db:"worker_epoch"`
	TraceID                          string  `db:"trace_id"`
	TurnSpanID                       string  `db:"turn_span_id"`
	ParentSpanID                     string  `db:"parent_span_id"`
	TraceState                       string  `db:"trace_state"`
	TraceSampled                     bool    `db:"trace_sampled"`
	TurnStartedAt                    int64   `db:"turn_started_at"`
	SegmentStartedAt                 int64   `db:"segment_started_at"`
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
	HitMaxTokens        bool
	PreCompactionTokens int64
	HasReport           bool
}

type harnessCompactionContinueParams struct {
	Lease    HarnessTurnLease
	TaskUUID string
}

type harnessTurnContinueParams struct {
	Lease        HarnessTurnLease
	TaskUUID     string
	MessagesJSON string
	HitMaxTokens bool
}

type harnessToolEventScopeRow struct {
	SessionUUID           string `db:"session_uuid"`
	SessionExternalID     string `db:"session_external_id"`
	CodeSessionExternalID string `db:"code_session_external_id"`
	ThreadUUID            string `db:"thread_uuid"`
}

type harnessBudgetResumeParams struct {
	SessionUUID string
	ThreadUUID  string
	TurnUUID    string
	InputUUID   string
	ResumeKind  string
}

type harnessExpiredRunningRow struct {
	WorkspaceUUID string `db:"workspace_uuid"`
	SessionUUID   string `db:"session_uuid"`
	ThreadUUID    string `db:"thread_uuid"`
	TurnUUID      string `db:"turn_uuid"`
}

type harnessRecoveryScheduleParams struct {
	SessionUUID    string
	ThreadUUID     string
	TurnUUID       string
	InputUUID      string
	NextDispatchAt *time.Time
}

type harnessToolBatchStatus struct {
	MessageID string `db:"message_id"`
	Ready     bool   `db:"ready"`
}

type harnessWakeBatchParams struct {
	SessionUUIDs []string
	ThreadUUIDs  []string
	TurnUUIDs    []string
	InputUUIDs   []string
}

type harnessToolBatchInsertParams struct {
	Key               harnessThreadKey
	ExecutionTurnUUID string
	TurnUUID          string
	MessageID         string
	ToolUUIDs         []string
	CallIndices       []int32
	CallIDs           []string
	Names             []string
	Arguments         []string
	ApprovalRequired  []bool
	Pools             []string
	ConcurrencySafe   []bool
	DispatchStates    []string
}

type harnessToolExecutionBatchParams struct {
	SessionUUIDs []string
	ThreadUUIDs  []string
	TurnUUIDs    []string
	ToolUUIDs    []string
	Attempts     []int32
}

type CloudHarnessMapper interface {
	CreateForInput(ctx context.Context, params harnessCreateTurnParams) (harnessTurnRow, error)
	UpdateTurnTraceSegment(ctx context.Context, ref HarnessTurnRef, turnSpanID string, segmentStartedAt int64) (int64, error)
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
	LockTurnForToolDispatch(ctx context.Context, ref HarnessTurnRef, toolUUID string) (harnessToolDispatchLockRow, bool, error)
	FindToolEventTurnAndTool(ctx context.Context, ref HarnessTurnRef, toolUUID string) (harnessToolEventTurnRow, bool, error)
	FindLatestSandboxToolExecutionBySessionExternalID(ctx context.Context, sessionExternalID, callID string) (harnessToolExecutionRow, bool, error)
	StageBatchToolExecutions(ctx context.Context, ref HarnessTurnRef, toolUUID string) (int64, error)
	PromoteStagedToolExecution(ctx context.Context, ref HarnessTurnRef, toolUUID string) (int64, error)
	MarkToolExecutionPublished(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int) error
	MarkToolExecutionsPublishedBatch(ctx context.Context, params harnessToolExecutionBatchParams) error
	MarkToolExecutionDispatched(ctx context.Context, ref HarnessTurnRef, toolUUID string, dispatchAttempt int, sandboxCallUUID string) (int64, error)
	CancelTurnToolExecutions(ctx context.Context, ref HarnessTurnRef) error
	ListUnsettledSandboxToolEvents(ctx context.Context, limit int) ([]harnessUnsettledSandboxEventRow, error)
	ParkTool(ctx context.Context, params harnessLeaseParams, toolUUID string) (int64, error)
	ParkBudget(ctx context.Context, lease HarnessTurnLease, parked bool) (int64, error)
	ListWaitingBudget(ctx context.Context, sessionUUID string) ([]harnessTurnRow, error)
	ResumeBudget(ctx context.Context, params harnessBudgetResumeParams) (int64, error)
	ListReadyInputs(ctx context.Context, after int64, through *int64, scope *HarnessTurnRef, limit int) ([]harnessWakeRow, error)
	MarkInputPublished(ctx context.Context, ref HarnessTurnRef, inputUUID string) error
	MarkInputsPublishedBatch(ctx context.Context, params harnessWakeBatchParams) error
	DeferInputFallback(ctx context.Context, ref HarnessTurnRef, inputUUID string) error
	DeferInputsFallbackBatch(ctx context.Context, params harnessWakeBatchParams) error
	RepairPendingWakes(ctx context.Context, limit int) (int64, error)
	ListExpiredRunningTurns(ctx context.Context, limit int) ([]harnessExpiredRunningRow, error)
	ListStaleRunningRedisLeases(ctx context.Context, olderThan time.Time, limit int) ([]harnessRunningRedisLeaseRow, error)
	ScheduleTurnRecovery(ctx context.Context, params harnessRecoveryScheduleParams) (int64, error)
	ScheduleTurnRecoveryByToken(ctx context.Context, params harnessTokenRecoveryParams) (int64, error)
	ClearLeaseByToken(ctx context.Context, sessionUUID, threadUUID, turnUUID, tokenHash string) (int64, error)
	Claim(ctx context.Context, params harnessClaimParams) (harnessClaimResultRow, error)
	ClaimQueuedRootFast(ctx context.Context, params harnessFastClaimParams) (harnessFastClaimRow, error)
	RenewTurn(ctx context.Context, params harnessLeaseParams) (int64, error)
	AbandonUnstartedClaim(ctx context.Context, params harnessAbandonParams) (int64, error)
	ReleaseTurn(ctx context.Context, lease HarnessTurnLease, handoff bool) (int64, error)
	StartModel(ctx context.Context, lease HarnessTurnLease) (harnessTurnRow, error)
	LockModelTurn(ctx context.Context, lease HarnessTurnLease) (harnessTurnRow, error)
	LockModelLease(ctx context.Context, lease HarnessTurnLease) (int64, error)
	LockModelRetry(ctx context.Context, lease HarnessTurnLease) (int64, error)
	SaveLLMRetry(ctx context.Context, params harnessLLMRetryParams) (int64, error)
	DeferModelRetry(ctx context.Context, params harnessLLMRetryParams) (int64, error)
	Finish(ctx context.Context, params harnessFinishParams) (int64, error)
	FinishAndSettle(ctx context.Context, params harnessFinishParams) (harnessFinishSettleRow, error)
	InsertTool(ctx context.Context, params harnessToolInsertParams) (int64, error)
	InsertToolsBatch(ctx context.Context, params harnessToolBatchInsertParams) (int64, error)
	FindTool(ctx context.Context, ref HarnessTurnRef, toolUUID string) (harnessToolRow, bool, error)
	FindActiveTool(ctx context.Context, ref HarnessTurnRef, taskUUID string, epoch int64) (harnessToolRow, bool, error)
	ListTools(ctx context.Context, ref HarnessTurnRef) ([]harnessToolRow, error)
	ToolBatchStatus(ctx context.Context, ref HarnessTurnRef, taskUUID string) (harnessToolBatchStatus, bool, error)
	ListToolBatch(ctx context.Context, ref HarnessTurnRef, toolUUID string) ([]harnessToolRow, error)
	ListToolBatchWithCount(ctx context.Context, ref HarnessTurnRef, toolUUID string) ([]harnessToolRow, error)
	CountBatchTools(ctx context.Context, ref HarnessTurnRef, toolUUID string) (int, error)
	CountExecutionTools(ctx context.Context, ref HarnessTurnRef) (int, error)
	DecideTool(ctx context.Context, params harnessToolDecisionParams) (int64, error)
	MarkToolDelegated(ctx context.Context, ref HarnessTurnRef, toolUUID, subagentThreadUUID string) (int64, error)
	FinishDelegation(ctx context.Context, params harnessToolResultParams, childUUID string) (harnessToolRow, bool, error)
	FinishTool(ctx context.Context, params harnessToolResultParams) (int64, error)
	AdvanceTask(ctx context.Context, params harnessTaskParams) (int64, error)
	MarkCompactAfterTools(ctx context.Context, params harnessCompactionMarkParams) (int64, error)
	StartCompaction(ctx context.Context, params harnessStartCompactionParams) (int64, error)
	AdvanceCompactionContinue(ctx context.Context, params harnessCompactionContinueParams) (int64, error)
	AdvanceTurnContinue(ctx context.Context, params harnessTurnContinueParams) (int64, error)
	DeleteToolCalls(ctx context.Context, scope harnessConversationScope) error
}
