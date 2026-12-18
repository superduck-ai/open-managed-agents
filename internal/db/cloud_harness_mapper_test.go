package db

import (
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessCreateTurnAndOrderBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "input", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	trace := HarnessTraceAnchor{
		TraceID:          "4bf92f3577b34da6a3ce929d0e0e4736",
		TurnSpanID:       "00f067aa0ba902b7",
		ParentSpanID:     "11f067aa0ba902b7",
		TraceState:       "vendor=1",
		Sampled:          true,
		TurnStartedAt:    1000,
		SegmentStartedAt: 1000,
	}
	create := buildCloudHarnessMapperCreateForInput(yourbatis.DialectPostgres, harnessCreateTurnParams{Ref: ref, Trace: trace})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperCreateForInputStatement, bound: create,
		wantID: "CloudHarnessMapper.CreateForInput", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{
			"params.Trace.TraceID", "params.Trace.TurnSpanID", "params.Trace.ParentSpanID", "params.Trace.TraceState", "params.Trace.Sampled", "params.Trace.TurnStartedAt", "params.Trace.SegmentStartedAt",
			"params.Trace.TraceID", "params.Trace.TurnSpanID", "params.Trace.ParentSpanID", "params.Trace.TraceState", "params.Trace.Sampled", "params.Trace.TurnStartedAt", "params.Trace.SegmentStartedAt",
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID",
		},
		wantSQLFragments: []string{"INSERT INTO harness_thread_state", "FROM harness_turns", "thread_uuid = $16", "turn_uuid = $17", "state = 'queued'", "ON CONFLICT (session_uuid, thread_uuid)", "'turn_number'", "COALESCE(CAST(t.execution->>'turn_number' AS integer), 0) + 1", "AS turn_number", "RETURNING execution_input_uuid AS uuid, session_uuid, thread_uuid"},
	})
	updateSeg := buildCloudHarnessMapperUpdateTurnTraceSegment(yourbatis.DialectPostgres, ref, "22f067aa0ba902b7", 2000)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperUpdateTurnTraceSegmentStatement, bound: updateSeg,
		wantID: "CloudHarnessMapper.UpdateTurnTraceSegment", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"turnSpanID", "segmentStartedAt", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"},
		wantSQLFragments:  []string{"UPDATE harness_thread_state", "turn_span_id", "segment_started_at"},
	})
	current := buildCloudHarnessMapperLockCurrentTurn(yourbatis.DialectPostgres, ref)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockCurrentTurnStatement, bound: current,
		wantID: "CloudHarnessMapper.LockCurrentTurn", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID"},
		wantSQLFragments:  []string{"session_uuid = $1", "thread_uuid = $2", "execution_input_uuid IS NOT NULL", "FOR UPDATE", "lease_expires_at - NOW()", "AS model_lease_ms", "CASE WHEN execution->>'state' = 'running'", "CAST(execution->>'lease_until' AS timestamptz) - NOW()", "AS turn_lease_ms"},
	})
	wantCreate := []any{
		trace.TraceID, trace.TurnSpanID, trace.ParentSpanID, trace.TraceState, trace.Sampled, trace.TurnStartedAt, trace.SegmentStartedAt,
		trace.TraceID, trace.TurnSpanID, trace.ParentSpanID, trace.TraceState, trace.Sampled, trace.TurnStartedAt, trace.SegmentStartedAt,
		"session", "thread", "input",
	}
	if !reflect.DeepEqual(create.Values(), wantCreate) || !reflect.DeepEqual(current.Values(), []any{"session", "thread"}) {
		t.Fatal("input scope parameters are out of order")
	}
}

func TestHarnessModelLeaseBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	until := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 17}
	lock := buildCloudHarnessMapperLockModelLease(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockModelLeaseStatement, bound: lock,
		wantID: "CloudHarnessMapper.LockModelLease", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"FROM harness_thread_state hts", "hts.thread_uuid = $5", "hts.worker_epoch = $7", "WITH locked AS MATERIALIZED", "FOR UPDATE OF hts", "lease_expires_at > clock_timestamp()", "CAST(execution->>'lease_until' AS timestamptz) > clock_timestamp()"},
	})
	if want := []any{"code", "org", "workspace", "session", "thread", "turn", int64(17)}; !reflect.DeepEqual(lock.Values(), want) {
		t.Fatalf("lock parameters = %#v, want %#v", lock.Values(), want)
	}
	retry := buildCloudHarnessMapperLockModelRetry(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockModelRetryStatement, bound: retry,
		wantID: "CloudHarnessMapper.LockModelRetry", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"hts.worker_epoch = $7", "FOR UPDATE OF hts", "lease_expires_at > clock_timestamp()", "CAST(execution->>'lease_until' AS timestamptz) > clock_timestamp()", "CAST(execution->>'worker_epoch' AS bigint) = worker_epoch", "execution->>'state' = 'running'", "execution->>'model_started_at' IS NOT NULL", "execution->>'task_kind' <> 'tool'"},
	})
	if !reflect.DeepEqual(lock.Values(), retry.Values()) {
		t.Fatal("retry lease scope mismatch")
	}
	renew := buildCloudHarnessMapperRenewTurn(yourbatis.DialectPostgres, harnessLeaseParams{Lease: lease, LeaseUntil: until})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperRenewTurnStatement, bound: renew,
		wantID: "CloudHarnessMapper.RenewTurn", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.LeaseUntil", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.Lease.Epoch", "params.Lease.CodeSessionUUID", "params.Lease.Ref.OrganizationUUID", "params.Lease.Ref.WorkspaceUUID", "params.Lease.Ref.SessionUUID"},
		wantSQLFragments:  []string{"SET lease_expires_at = target.until_at", "jsonb_build_object('lease_until', target.until_at)", "CAST($1 AS timestamptz)", "target.until_at > clock_timestamp()", "lease_expires_at > clock_timestamp()", "CAST(execution->>'lease_until' AS timestamptz) > clock_timestamp()", "worker_epoch = $6"},
	})
	if !reflect.DeepEqual(renew.Values(), []any{until, "session", "thread", "turn", int64(17), int64(17), "code", "org", "workspace", "session"}) {
		t.Fatal("renew parameters are out of order")
	}
	grant := buildCloudHarnessMapperGrantModelLease(yourbatis.DialectPostgres, harnessClaimParams{
		Ref: ref, CodeSessionUUID: "code", TokenHash: "test hash", LeaseUntil: until,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperGrantModelLeaseStatement, bound: grant,
		wantID: "CloudHarnessMapper.GrantModelLease", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.TokenHash", "params.LeaseUntil", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.CodeSessionUUID", "params.Ref.OrganizationUUID", "params.Ref.WorkspaceUUID", "params.Ref.SessionUUID"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"UPDATE harness_thread_state", "lease_expires_at <= NOW()", "RETURNING worker_epoch"},
	})
	if want := []any{"test hash", until, "session", "thread", "turn", "code", "org", "workspace", "session"}; !reflect.DeepEqual(grant.Values(), want) {
		t.Fatal("grant parameters are out of order")
	}
}

func TestHarnessToolCheckpointBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	insertParams := harnessToolInsertParams{
		Key:               harnessThreadKey{Scope: ref.conversationScope(), UUID: "thread"},
		ExecutionTurnUUID: ref.UUID,
		TurnUUID:          ref.UUID,
		MessageID:         "assistant",
		CallIndex:         1,
		ToolUUID:          "tool",
		CallID:            "toolu_1",
		Name:              "Read",
		Arguments:         `{"file_path":"/tmp/a"}`,
		ApprovalRequired:  true,
		Pool:              "sandbox",
		ConcurrencySafe:   true,
		DispatchState:     HarnessToolDispatchPendingApproval,
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperInsertToolStatement,
		bound:     buildCloudHarnessMapperInsertTool(yourbatis.DialectPostgres, insertParams),
		wantID:    "CloudHarnessMapper.InsertTool", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{
			"params.ToolUUID", "params.Key.Scope.SessionUUID", "params.Key.UUID",
			"params.ExecutionTurnUUID", "params.TurnUUID",
			"params.MessageID", "params.CallIndex", "params.CallID", "params.Name", "params.Arguments",
			"params.ApprovalRequired", "params.Pool", "params.ConcurrencySafe", "params.DispatchState",
		},
		wantSensitiveArgumentNames: []string{"params.Arguments"},
		wantSQLFragments:           []string{"INSERT INTO harness_tool_calls", "VALUES (", "approval_required", "pool", "concurrency_safe", "dispatch_state"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListToolBatchStatement,
		bound:     buildCloudHarnessMapperListToolBatch(yourbatis.DialectPostgres, ref, "tool"),
		wantID:    "CloudHarnessMapper.ListToolBatch", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID"},
		wantSQLFragments:  []string{"FROM harness_tool_calls tc", "JOIN harness_tool_calls anchor", "anchor.session_uuid = $1", "anchor.thread_uuid = $2", "ORDER BY tc.call_index"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFinishToolStatement,
		bound:     buildCloudHarnessMapperFinishTool(yourbatis.DialectPostgres, harnessToolResultParams{Ref: ref, ToolUUID: "tool", Text: "output"}),
		wantID:    "CloudHarnessMapper.FinishTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.Text", "params.Media", "params.Failed", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.ToolUUID"},
		wantSensitiveArgumentNames: []string{"params.Text", "params.Media"},
		wantSQLFragments:           []string{"UPDATE harness_tool_calls", "result_text = $1", "result_media = $2", "AND dispatch_state <> 'cancelled' THEN 'completed'", "thread_uuid = $5", "execution_turn_uuid = $6", "uuid = $7", "result_text IS NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkToolDelegatedStatement,
		bound:     buildCloudHarnessMapperMarkToolDelegated(yourbatis.DialectPostgres, ref, "tool", "child"),
		wantID:    "CloudHarnessMapper.MarkToolDelegated", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"subagentThreadUUID", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls", "subagent_thread_uuid = $1", "subagent_thread_uuid IS NULL", "result_text IS NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeleteToolCallsStatement,
		bound:     buildCloudHarnessMapperDeleteToolCalls(yourbatis.DialectPostgres, ref.conversationScope()),
		wantID:    "CloudHarnessMapper.DeleteToolCalls", wantKind: yourbatis.StatementDelete,
		wantArgumentNames: []string{"scope.SessionUUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_tool_calls WHERE session_uuid = $1"},
	})
}

func TestHarnessChoiceBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "session"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockWaitingChoiceStatement,
		bound:     buildCloudHarnessMapperLockWaitingChoice(yourbatis.DialectPostgres, ref),
		wantID:    "CloudHarnessMapper.LockWaitingChoice", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID"},
		wantSQLFragments:  []string{"FROM harness_thread_state", "session_uuid = $1", "thread_uuid = $2", "execution->>'state' = 'waiting_choice'", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFindResumeWorkStatement,
		bound:     buildCloudHarnessMapperFindResumeWork(yourbatis.DialectPostgres, ref, HarnessChoiceResponse),
		wantID:    "CloudHarnessMapper.FindResumeWork", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "kind"},
		wantSQLFragments:  []string{"thread_uuid = $2", "execution->>'resume_input_uuid' = $3", "execution->>'resume_input_kind' = $4"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingToolsStatement,
		bound: buildCloudHarnessMapperResumeWaitingTools(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingChoice, ResumeKind: HarnessChoiceResponse, TaskUUID: "task", ToolUUID: "tool", Kind: HarnessToolTask, InputUUID: "answer",
		}),
		wantID: "CloudHarnessMapper.ResumeWaitingTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{
			"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.InputUUID", "params.ResumeKind", "params.Kind",
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState",
		},
		wantSQLFragments: []string{"'task_kind', CAST($1 AS text)", "'task_uuid', CAST($2 AS text)", "'tool_uuid', CAST($3 AS text)", "'resume_input_kind', CAST($5 AS text)", "'step_number'", "execution->>'state' = $10"},
	})
}

func TestHarnessApprovalBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "session"}
	bound := buildCloudHarnessMapperDecideTool(yourbatis.DialectPostgres, harnessToolDecisionParams{
		Ref: ref, ToolUUID: "tool", Decision: "deny", DenyMessage: "reason",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDecideToolStatement, bound: bound,
		wantSensitiveArgumentNames: []string{"params.DenyMessage"}, wantID: "CloudHarnessMapper.DecideTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.Decision", "params.DenyMessage", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.ToolUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls", "decision = $1", "approval_required = true", "decision = ''", "result_text IS NULL"},
	})
}

func TestHarnessExternalWakeBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	params := harnessLeaseParams{Lease: HarnessTurnLease{Ref: ref, Epoch: 17}}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkToolStatement, bound: buildCloudHarnessMapperParkTool(yourbatis.DialectPostgres, params, "tool"),
		wantID: "CloudHarnessMapper.ParkTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"toolUUID", "toolUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'state', 'waiting_tool'", "'tool_uuid', CAST($1 AS text)", "execution->>'task_kind' = 'tool'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListReadyInputsStatement, bound: buildCloudHarnessMapperListReadyInputs(yourbatis.DialectPostgres, 0, nil, nil, 64),
		wantID: "CloudHarnessMapper.ListReadyInputs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"through", "after", "limit"},
		wantSQLFragments:  []string{"COALESCE($1, (SELECT max(id) FROM harness_thread_state))", "t.id > $2 AND t.id <= scan.ceiling", "tc.pool = ''", "call.organization_uuid = s.organization_uuid", "call.workspace_uuid = s.workspace_uuid", "ORDER BY t.id LIMIT $3"},
		wantSQLAbsent:     []string{"t.session_uuid = $"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListReadyInputsStatement, bound: buildCloudHarnessMapperListReadyInputs(yourbatis.DialectPostgres, 0, nil, &ref, 64),
		wantID: "CloudHarnessMapper.ListReadyInputs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"through", "after", "scope.SessionUUID", "scope.WorkspaceUUID", "scope.OrganizationUUID", "limit"},
		wantSQLFragments:  []string{"t.session_uuid = $3", "s.workspace_uuid = $4", "s.organization_uuid = $5", "ORDER BY t.id LIMIT $6"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkInputPublishedStatement, bound: buildCloudHarnessMapperMarkInputPublished(yourbatis.DialectPostgres, ref, "input"),
		wantID: "CloudHarnessMapper.MarkInputPublished", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "inputUUID"},
		wantSQLFragments:  []string{"execution - 'wake_pending'", "AND execution_input_uuid = $3", "execution->>'resume_input_uuid' = $4"},
	})
	unscopedRef := ref
	unscopedRef.UUID = ""
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkInputPublishedStatement, bound: buildCloudHarnessMapperMarkInputPublished(yourbatis.DialectPostgres, unscopedRef, "input"),
		wantID: "CloudHarnessMapper.MarkInputPublished", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "inputUUID"},
		wantSQLFragments:  []string{"execution - 'wake_pending'", "execution->>'resume_input_uuid' = $3"},
		wantSQLAbsent:     []string{"execution_input_uuid"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferInputFallbackStatement, bound: buildCloudHarnessMapperDeferInputFallback(yourbatis.DialectPostgres, ref, "input"),
		wantID: "CloudHarnessMapper.DeferInputFallback", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "inputUUID"},
		wantSQLFragments:  []string{"SET fallback_at = NOW() + interval '2 seconds'", "AND execution_input_uuid = $3", "execution->>'resume_input_uuid' = $4", "(fallback_at IS NULL OR fallback_at <= NOW())"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferInputFallbackStatement, bound: buildCloudHarnessMapperDeferInputFallback(yourbatis.DialectPostgres, unscopedRef, "input"),
		wantID: "CloudHarnessMapper.DeferInputFallback", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "inputUUID"},
		wantSQLFragments:  []string{"SET fallback_at = NOW() + interval '2 seconds'", "execution->>'resume_input_uuid' = $3"},
		wantSQLAbsent:     []string{"execution_input_uuid"},
	})
}

func TestHarnessSubagentTaskBindings(t *testing.T) {
	params := harnessTaskParams{
		Lease: HarnessTurnLease{Ref: HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "session"}, Epoch: 17},
		State: HarnessWaitingSubagent, TaskUUID: "task", ToolUUID: "tool", Kind: HarnessSubagentTask,
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceTaskStatement, bound: buildCloudHarnessMapperAdvanceTask(yourbatis.DialectPostgres, params),
		wantID: "CloudHarnessMapper.AdvanceTask", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.State", "params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Kind", "params.State",
			"params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments: []string{"'state', CAST($2 AS text)", "'task_kind', CAST($5 AS text)", "'step_number'", "'wake_pending', true", "CAST(execution->>'worker_epoch' AS bigint) = $11"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperCountExecutionToolsStatement, bound: buildCloudHarnessMapperCountExecutionTools(yourbatis.DialectPostgres, params.Lease.Ref),
		wantID: "CloudHarnessMapper.CountExecutionTools", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"},
		wantSQLFragments:  []string{"SELECT COUNT(*) FROM harness_tool_calls tc", "tc.thread_uuid = $2"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListActiveChildTurnsStatement, bound: buildCloudHarnessMapperListActiveChildTurns(yourbatis.DialectPostgres, "session"),
		wantID: "CloudHarnessMapper.ListActiveChildTurns", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"thread_uuid <> session_uuid", "'waiting_subagent'", "FOR UPDATE"},
	})
}

func TestHarnessInterruptTurnBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperInterruptTurnStatement,
		bound:     buildCloudHarnessMapperInterruptTurn(yourbatis.DialectPostgres, harnessInterruptParams{Ref: ref, State: HarnessInterrupted}),
		wantID:    "CloudHarnessMapper.InterruptTurn", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID"},
		wantSQLFragments:  []string{"lease_token_hash = NULL", "'lease_until', NULL", "thread_uuid = $6", "execution->>'state' IN ('pending', 'running', 'waiting_choice', 'waiting_tool', 'waiting_subagent', 'waiting_budget')"},
	})
}

func TestHarnessBudgetParkAndResumeBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 4}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkBudgetStatement,
		bound:     buildCloudHarnessMapperParkBudget(yourbatis.DialectPostgres, lease, true),
		wantID:    "CloudHarnessMapper.ParkBudget", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"parked", "parked", "parked", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"CASE WHEN $2 THEN 'waiting_budget' ELSE 'pending' END", "'attempts', GREATEST(0", "1) - 1", "execution->>'state' = 'running'", "worker_epoch", "'lease_until', NULL", "'model_started_at', NULL", "'wake_pending', true"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListWaitingBudgetStatement,
		bound:     buildCloudHarnessMapperListWaitingBudget(yourbatis.DialectPostgres, "session"),
		wantID:    "CloudHarnessMapper.ListWaitingBudget", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"execution->>'state' = 'waiting_budget'", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeBudgetStatement,
		bound:     buildCloudHarnessMapperResumeBudget(yourbatis.DialectPostgres, harnessBudgetResumeParams{SessionUUID: "session", ThreadUUID: "thread", TurnUUID: "turn", InputUUID: "resume-1", ResumeKind: HarnessBudgetResumed}),
		wantID:    "CloudHarnessMapper.ResumeBudget", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.InputUUID", "params.ResumeKind", "params.SessionUUID", "params.ThreadUUID", "params.TurnUUID"},
		wantSQLFragments:  []string{"'state', 'pending'", "'wake_pending', true", "execution->>'state' = 'waiting_budget'"},
	})
}

func TestHarnessExecutionRecoveryMapperBindings(t *testing.T) {
	nextAt := time.Now().UTC()
	params := harnessRecoveryScheduleParams{
		SessionUUID:    "session",
		ThreadUUID:     "thread",
		TurnUUID:       "turn",
		InputUUID:      "recovery-1",
		NextDispatchAt: &nextAt,
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperListExpiredRunningTurnsStatement,
		bound:             buildCloudHarnessMapperListExpiredRunningTurns(yourbatis.DialectPostgres, 64),
		wantID:            "CloudHarnessMapper.ListExpiredRunningTurns",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"s.workspace_uuid", "(t.execution->>'state') = 'running'", "t.lease_expires_at <= clock_timestamp()"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperScheduleTurnRecoveryStatement,
		bound:             buildCloudHarnessMapperScheduleTurnRecovery(yourbatis.DialectPostgres, params),
		wantID:            "CloudHarnessMapper.ScheduleTurnRecovery",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.NextDispatchAt", "params.NextDispatchAt", "params.InputUUID", "params.SessionUUID", "params.ThreadUUID", "params.TurnUUID"},
		wantSQLFragments:  []string{"lease_token_hash = NULL", "lease_expires_at = NULL", "fallback_at = $2", "'resume_input_kind', 'turn_recovery'", "'wake_pending', true", "lease_expires_at <= clock_timestamp()"},
	})
}

func TestHarnessCompactionBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 9}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkCompactAfterToolsStatement,
		bound:     buildCloudHarnessMapperMarkCompactAfterTools(yourbatis.DialectPostgres, harnessCompactionMarkParams{Lease: lease, PreCompactionTokens: 90_000}),
		wantID:    "CloudHarnessMapper.MarkCompactAfterTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.PreCompactionTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'compact_after_tools', true", "'pre_compaction_tokens', CAST($1 AS bigint)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperStartCompactionStatement,
		bound: buildCloudHarnessMapperStartCompaction(yourbatis.DialectPostgres, harnessStartCompactionParams{
			Lease: lease, TaskUUID: "cmp-task", CompactContinue: false, HitMaxTokens: true, PreCompactionTokens: 100_000, Report: "secret report",
		}),
		wantID:                     "CloudHarnessMapper.StartCompaction",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.TaskUUID", "params.CompactContinue", "params.Report", "params.HitMaxTokens", "params.PreCompactionTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSensitiveArgumentNames: []string{"params.Report"},
		wantSQLFragments:           []string{"'task_kind', 'compaction'", "'tool_uuid', NULL", "'compact_after_tools', false", "'hit_max_tokens'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceCompactionContinueStatement,
		bound: buildCloudHarnessMapperAdvanceCompactionContinue(yourbatis.DialectPostgres, harnessCompactionContinueParams{
			Lease: lease, TaskUUID: "cont-task",
		}),
		wantID:            "CloudHarnessMapper.AdvanceCompactionContinue",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.TaskUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'task_kind', 'compaction_continue'", "'tool_uuid', NULL", "'compactions'", "'step_number'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingCompactionStatement,
		bound: buildCloudHarnessMapperResumeWaitingCompaction(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingSubagent, ResumeKind: HarnessSubagentResult, TaskUUID: "cmp-resume", InputUUID: "delegate",
		}),
		wantID:            "CloudHarnessMapper.ResumeWaitingCompaction",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.TaskUUID", "params.InputUUID", "params.ResumeKind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"'task_kind', 'compaction'", "'tool_uuid', NULL", "'compact_continue', true", "'resume_input_kind', CAST($3 AS text)", "execution->>'state' = $7"},
	})
}

func TestHarnessToolEventMapperBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperFindCurrentTurnStatement,
		bound:             buildCloudHarnessMapperFindCurrentTurn(yourbatis.DialectPostgres, ref),
		wantID:            "CloudHarnessMapper.FindCurrentTurn",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID"},
		wantSQLFragments:  []string{"FROM harness_thread_state", "session_uuid = $1", "thread_uuid = $2", "resume_input_kind", "wake_pending"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkWaitingSubagentStatement,
		bound: buildCloudHarnessMapperParkWaitingSubagent(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingTool, ResumeKind: HarnessToolResult, TaskUUID: "sub-task", ToolUUID: "sub-tool", Kind: HarnessSubagentTask, InputUUID: "tool-1",
		}),
		wantID:   "CloudHarnessMapper.ParkWaitingSubagent",
		wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{
			"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.InputUUID", "params.ResumeKind",
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState",
		},
		wantSQLFragments: []string{"execution - 'wake_pending'", "'state', 'waiting_subagent'", "execution->>'state' = $9"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperFindToolEventScopeStatement,
		bound:             buildCloudHarnessMapperFindToolEventScope(yourbatis.DialectPostgres, "org", "workspace", "code", "root"),
		wantID:            "CloudHarnessMapper.FindToolEventScope",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"threadID", "threadID", "organizationUUID", "workspaceUUID", "codeSessionUUID", "threadID"},
		wantSQLFragments:  []string{"FROM code_sessions cs", "JOIN sessions s", "s.execution_runtime = 'cloud_harness'", "COALESCE(st.uuid, s.uuid) AS thread_uuid"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxToolCallMapperFindByUUIDStatement,
		bound:             buildSandboxToolCallMapperFindByUUID(yourbatis.DialectPostgres, "org", "workspace", "call"),
		wantID:            "SandboxToolCallMapper.FindByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "callUUID"},
		wantSQLFragments:  []string{"FROM sandbox_tool_calls", "organization_uuid = $1", "workspace_uuid = $2", "uuid = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         codeSessionMapperFindScopedByUUIDStatement,
		bound:             buildCodeSessionMapperFindScopedByUUID(yourbatis.DialectPostgres, "org", "workspace", "code"),
		wantID:            "CodeSessionMapper.FindScopedByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "codeSessionUUID"},
		wantSQLFragments:  []string{"FROM code_sessions", "organization_uuid = $1", "workspace_uuid = $2", "uuid = $3", "deleted_at IS NULL"},
	})
}

func TestHarnessToolExecuteBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperListDispatchableToolExecutionsStatement,
		bound:             buildCloudHarnessMapperListDispatchableToolExecutions(yourbatis.DialectPostgres, 64),
		wantID:            "CloudHarnessMapper.ListDispatchableToolExecutions",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"tc.dispatch_state = 'queued'", "tc.published_at IS NULL", "tc.result_text IS NULL", "LIMIT $1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperFindToolExecutionStatement,
		bound:             buildCloudHarnessMapperFindToolExecution(yourbatis.DialectPostgres, ref, "tool"),
		wantID:            "CloudHarnessMapper.FindToolExecution",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID", "ref.OrganizationUUID", "ref.WorkspaceUUID"},
		wantSQLFragments:  []string{"tc.uuid = $4", "s.organization_uuid = $5", "s.workspace_uuid = $6"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperFindLatestSandboxToolExecutionBySessionExternalIDStatement,
		bound:             buildCloudHarnessMapperFindLatestSandboxToolExecutionBySessionExternalID(yourbatis.DialectPostgres, "sesn_1", "toolu_1"),
		wantID:            "CloudHarnessMapper.FindLatestSandboxToolExecutionBySessionExternalID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionExternalID", "callID"},
		wantSQLFragments:  []string{"s.external_id = $1", "tc.pool = 'sandbox'", "tc.call_id = $2"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperStageBatchToolExecutionsStatement,
		bound:             buildCloudHarnessMapperStageBatchToolExecutions(yourbatis.DialectPostgres, ref, "tool"),
		wantID:            "CloudHarnessMapper.StageBatchToolExecutions",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID"},
		wantSQLFragments:  []string{"SET dispatch_state = 'staged', published_at = NULL", "tc.dispatch_state = 'pending_approval'", "tc.decision <> 'deny'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperPromoteStagedToolExecutionStatement,
		bound:             buildCloudHarnessMapperPromoteStagedToolExecution(yourbatis.DialectPostgres, ref, "tool"),
		wantID:            "CloudHarnessMapper.PromoteStagedToolExecution",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID"},
		wantSQLFragments:  []string{"SET dispatch_state = 'queued', published_at = NULL", "dispatch_state = 'staged'", "decision <> 'deny'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperMarkToolExecutionPublishedStatement,
		bound:             buildCloudHarnessMapperMarkToolExecutionPublished(yourbatis.DialectPostgres, ref, "tool", 1),
		wantID:            "CloudHarnessMapper.MarkToolExecutionPublished",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID", "dispatchAttempt"},
		wantSQLFragments:  []string{"SET published_at = NOW()", "dispatch_state = 'queued'", "dispatch_attempt = $5", "published_at IS NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperMarkToolExecutionDispatchedStatement,
		bound:             buildCloudHarnessMapperMarkToolExecutionDispatched(yourbatis.DialectPostgres, ref, "tool", 1, "call"),
		wantID:            "CloudHarnessMapper.MarkToolExecutionDispatched",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"sandboxCallUUID", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID", "dispatchAttempt"},
		wantSQLFragments:  []string{"SET dispatch_state = 'dispatched'", "sandbox_call_uuid = $1", "dispatch_state = 'queued'", "dispatch_attempt = $6"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperCancelTurnToolExecutionsStatement,
		bound:             buildCloudHarnessMapperCancelTurnToolExecutions(yourbatis.DialectPostgres, ref),
		wantID:            "CloudHarnessMapper.CancelTurnToolExecutions",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"},
		wantSQLFragments:  []string{"SET dispatch_state = 'cancelled'", "dispatch_state IN ('pending_approval', 'staged', 'queued', 'waiting_sandbox', 'dispatched')"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceRunningToolsStatement,
		bound: buildCloudHarnessMapperAdvanceRunningTools(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: "running", TaskUUID: "task", ToolUUID: "tool", Kind: HarnessModelTask,
		}),
		wantID: "CloudHarnessMapper.AdvanceRunningTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"lease_token_hash = NULL", "'state', 'pending'", "'task_kind', CAST($1 AS text)", "'step_number'", "execution->>'state' = $8"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceRunningCompactionStatement,
		bound: buildCloudHarnessMapperAdvanceRunningCompaction(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: "running", TaskUUID: "task",
		}),
		wantID: "CloudHarnessMapper.AdvanceRunningCompaction", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.TaskUUID", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"lease_token_hash = NULL", "'task_kind', 'compaction'", "'compact_continue', true", "execution->>'state' = $5"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperListUnsettledSandboxToolEventsStatement,
		bound:             buildCloudHarnessMapperListUnsettledSandboxToolEvents(yourbatis.DialectPostgres, 64),
		wantID:            "CloudHarnessMapper.ListUnsettledSandboxToolEvents",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"tc.pool = 'sandbox'", "tc.dispatch_state = 'dispatched'", "tc.result_text IS NULL", "LIMIT $1"},
	})
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 12}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperSaveLLMRetryStatement,
		bound: buildCloudHarnessMapperSaveLLMRetry(yourbatis.DialectPostgres, harnessLLMRetryParams{
			Lease:     lease,
			RetryJSON: `{"retry_id":"rid-1","retry":1}`,
		}),
		wantID:            "CloudHarnessMapper.SaveLLMRetry",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.RetryJSON", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"UPDATE harness_thread_state", "'llm_retry', CAST($1 AS jsonb)", "execution->>'state' = 'running'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferModelRetryStatement,
		bound: buildCloudHarnessMapperDeferModelRetry(yourbatis.DialectPostgres, harnessLLMRetryParams{
			Lease:     lease,
			RetryJSON: `{"retry_id":"rid-1","retry":1}`,
		}),
		wantID:            "CloudHarnessMapper.DeferModelRetry",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.NextDispatchAt", "params.NextDispatchAt", "params.RetryJSON", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"next_dispatch_at = $1", "fallback_at = COALESCE(CAST($2 AS timestamptz)", "'state', 'pending'", "'lease_until', NULL", "'wake_pending', true", "'llm_retry', CAST($3 AS jsonb)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceTurnContinueStatement,
		bound: buildCloudHarnessMapperAdvanceTurnContinue(yourbatis.DialectPostgres, harnessTurnContinueParams{
			Lease:        lease,
			TaskUUID:     "task-cont",
			MessagesJSON: `[{"id":"goal:1","text":"check deliverables"}]`,
			HitMaxTokens: true,
		}),
		wantID:                     "CloudHarnessMapper.AdvanceTurnContinue",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.TaskUUID", "params.MessagesJSON", "params.HitMaxTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSensitiveArgumentNames: []string{"params.MessagesJSON"},
		wantSQLFragments:           []string{"'task_kind', 'turn_continue'", "'continue_messages', CAST($2 AS jsonb)", "'turn_continuations'", "'hit_max_tokens'", "'step_number'"},
	})
}

func TestHarnessFinishBindings(t *testing.T) {
	contract := mapperBuilderContract{
		statement: cloudHarnessMapperFinishStatement,
		wantID:    "CloudHarnessMapper.Finish", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.State", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.Lease.Epoch", "params.Rejected"},
		wantSQLFragments:  []string{"lease_token_hash = NULL, lease_expires_at = NULL", "worker_epoch = $6", "execution->>'state' = 'running'", "AND ($7 OR execution->>'model_started_at' IS NOT NULL)"},
	}
	contract.wantSQLAbsent = []string{"wake_pending", "fallback_at", "GREATEST"}
	for _, params := range []harnessFinishParams{{State: "pending"}, {State: "completed", Rejected: true}, {State: "failed", Lease: HarnessTurnLease{DirectDelivery: true}}} {
		contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, params)
		assertMapperBuilderContract(t, contract)
	}
	contract.wantSQLAbsent = nil
	contract.wantSQLFragments = append(contract.wantSQLFragments, "fallback_at = NOW() + interval '2 seconds'", "'resume_input_uuid', CAST(gen_random_uuid() AS text)", "'resume_input_kind', 'turn_recovery'", "'wake_pending', true")
	contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, harnessFinishParams{State: "pending", Lease: HarnessTurnLease{DirectDelivery: true}})
	assertMapperBuilderContract(t, contract)
	contract.wantSQLAbsent = []string{"llm_retry", "continue_messages"}
	contract.wantSQLFragments = append(contract.wantSQLFragments, "GREATEST(0, CAST(execution->>'attempts' AS integer) - 1)")
	contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, harnessFinishParams{State: "pending", Drained: true, Lease: HarnessTurnLease{DirectDelivery: true}})
	assertMapperBuilderContract(t, contract)
}

func TestHarnessAbandonUnstartedClaimBindings(t *testing.T) {
	lease := HarnessTurnLease{Ref: HarnessTurnRef{SessionUUID: "session", ThreadUUID: "thread", UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace"}, CodeSessionUUID: "code", Epoch: 3}
	bound := buildCloudHarnessMapperAbandonUnstartedClaim(yourbatis.DialectPostgres, harnessAbandonParams{Lease: lease, TokenHash: "hash"})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAbandonUnstartedClaimStatement, bound: bound,
		wantID: "CloudHarnessMapper.AbandonUnstartedClaim", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.Lease.Epoch", "params.TokenHash", "params.Lease.CodeSessionUUID", "params.Lease.Ref.OrganizationUUID", "params.Lease.Ref.WorkspaceUUID", "params.Lease.Ref.SessionUUID"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"UPDATE harness_thread_state", "lease_token_hash = NULL", "execution->>'state' = 'running'", "worker_epoch = $5", "lease_token_hash = $6", "'attempts', GREATEST(0", "1) - 1", "execution->>'model_started_at' IS NULL", "cs.organization_uuid = $8", "cs.workspace_uuid = $9"},
	})
	if !reflect.DeepEqual(bound.Values(), []any{"session", "thread", "turn", int64(3), int64(3), "hash", "code", "org", "workspace", "session"}) {
		t.Fatal("unexpected binding order")
	}
}
