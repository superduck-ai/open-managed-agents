package db

import "time"

type SandboxToolCall struct {
	UUID               string     `json:"uuid"`
	OrganizationUUID   string     `json:"organization_uuid"`
	WorkspaceUUID      string     `json:"workspace_uuid"`
	CodeSessionUUID    string     `json:"code_session_uuid"`
	ExternalID         string     `json:"external_id"`
	ThreadID           string     `json:"thread_id"`
	WorkerEpoch        int64      `json:"worker_epoch"`
	SandboxUUID        *string    `json:"sandbox_uuid"`
	Attempt            int        `json:"attempt"`
	ToolName           string     `json:"tool_name"`
	Input              []byte     `json:"input"`
	State              string     `json:"state"`
	DeadlineAt         time.Time  `json:"deadline_at"`
	OAuthWaitStartedAt *time.Time `json:"oauth_wait_started_at"`
	TimeoutMS          *int64     `json:"timeout_ms"`
	LeaseExpiresAt     *time.Time `json:"lease_expires_at"`
	CancelRequestedAt  *time.Time `json:"cancel_requested_at"`
	CancelReason       *string    `json:"cancel_reason"`
	StopGraceUntil     *time.Time `json:"stop_grace_until"`
	Result             []byte     `json:"result"`
	ResultObjectKey    *string    `json:"result_object_key"`
	ResultBytes        *int64     `json:"result_bytes"`
	ResultSHA256       *string    `json:"result_sha256"`
	Finalizer          *string    `json:"finalizer"`
	FinalizerState     []byte     `json:"finalizer_state"`
	FinalizeTimeoutMS  int64      `json:"finalize_timeout_ms"`
	FinalizeUntil      *time.Time `json:"finalize_until"`
	ErrorCode          *string    `json:"error_code"`
	LateResult         []byte     `json:"late_result"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	FinishedAt         *time.Time `json:"finished_at"`
}

func (r sandboxToolCallRow) model() SandboxToolCall {
	return SandboxToolCall{
		UUID:               r.UUID,
		OrganizationUUID:   r.OrganizationUUID,
		WorkspaceUUID:      r.WorkspaceUUID,
		CodeSessionUUID:    r.CodeSessionUUID,
		ExternalID:         r.ExternalID,
		ThreadID:           r.ThreadID,
		WorkerEpoch:        r.WorkerEpoch,
		SandboxUUID:        r.SandboxUUID,
		Attempt:            r.Attempt,
		ToolName:           r.ToolName,
		Input:              r.Input,
		State:              r.State,
		DeadlineAt:         r.DeadlineAt,
		OAuthWaitStartedAt: r.OAuthWaitStartedAt,
		TimeoutMS:          r.TimeoutMS,
		LeaseExpiresAt:     r.LeaseExpiresAt,
		CancelRequestedAt:  r.CancelRequestedAt,
		CancelReason:       r.CancelReason,
		StopGraceUntil:     r.StopGraceUntil,
		Result:             r.Result,
		ResultObjectKey:    r.ResultObjectKey,
		ResultBytes:        r.ResultBytes,
		ResultSHA256:       r.ResultSHA256,
		Finalizer:          r.Finalizer,
		FinalizerState:     r.FinalizerState,
		FinalizeTimeoutMS:  r.FinalizeTimeoutMS,
		FinalizeUntil:      r.FinalizeUntil,
		ErrorCode:          r.ErrorCode,
		LateResult:         r.LateResult,
		CreatedAt:          r.CreatedAt,
		UpdatedAt:          r.UpdatedAt,
		FinishedAt:         r.FinishedAt,
	}
}

type SandboxToolCallScope struct {
	OrganizationUUID string
	WorkspaceUUID    string
	CodeSessionID    string
	ThreadID         string
	CallID           string
	SandboxUUID      string
	WorkerEpoch      int64
}
