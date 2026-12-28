package db

import (
	"database/sql/driver"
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
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID",
		},
		wantSQLFragments: []string{"INSERT INTO harness_thread_state AS hts", "FROM harness_turns", "thread_uuid = $9", "turn_uuid = $10", "state = 'queued'", "ON CONFLICT (session_uuid, thread_uuid)", "turn_number = hts.turn_number + 1", "execution_state = 'pending'", "RETURNING", "hts.execution_input_uuid AS uuid", "false AS wake_pending"},
	})
	updateSeg := buildCloudHarnessMapperUpdateTurnTraceSegment(yourbatis.DialectPostgres, ref, "22f067aa0ba902b7", 2000)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperUpdateTurnTraceSegmentStatement, bound: updateSeg,
		wantID: "CloudHarnessMapper.UpdateTurnTraceSegment", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"turnSpanID", "segmentStartedAt", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"},
		wantSQLFragments:  []string{"UPDATE harness_thread_state hts", "turn_span_id", "segment_started_at"},
	})
	current := buildCloudHarnessMapperLockCurrentTurn(yourbatis.DialectPostgres, ref)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockCurrentTurnStatement, bound: current,
		wantID: "CloudHarnessMapper.LockCurrentTurn", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID"},
		wantSQLFragments:  []string{"hts.session_uuid = $1", "hts.thread_uuid = $2", "hts.execution_input_uuid IS NOT NULL", "LEFT JOIN harness_thread_leases l", "FOR UPDATE OF hts", "l.expires_at - NOW()", "AS model_lease_ms", "CASE WHEN hts.execution_state = 'running' AND l.expires_at > NOW()", "AS turn_lease_ms"},
	})
	wantCreate := []any{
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
		wantSQLFragments:  []string{"FROM harness_thread_state hts", "INNER JOIN harness_thread_leases l", "hts.thread_uuid = $5", "hts.worker_epoch = $7", "WITH locked AS MATERIALIZED", "FOR UPDATE OF hts, l", "execution_state = 'running'", "lease_token_hash IS NOT NULL AND lease_expires_at IS NULL", "lease_expires_at > clock_timestamp()"},
	})
	if want := []any{"code", "org", "workspace", "session", "thread", "turn", int64(17)}; !reflect.DeepEqual(lock.Values(), want) {
		t.Fatalf("lock parameters = %#v, want %#v", lock.Values(), want)
	}
	start := buildCloudHarnessMapperStartModel(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperStartModelStatement, bound: start,
		wantID: "CloudHarnessMapper.StartModel", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"UPDATE harness_thread_state hts", "WITH locked AS MATERIALIZED", "FOR UPDATE OF hts, l", "lease_expires_at > clock_timestamp()", "hts.model_started_at IS NULL", "hts.task_kind <> 'tool'", "RETURNING hts.execution_input_uuid AS uuid"},
	})
	turn := buildCloudHarnessMapperLockModelTurn(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockModelTurnStatement, bound: turn,
		wantID: "CloudHarnessMapper.LockModelTurn", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"WITH locked AS MATERIALIZED", "FOR UPDATE OF hts, l", "FROM locked hts", "execution_state = 'running'", "lease_token_hash IS NOT NULL AND lease_expires_at IS NULL", "lease_expires_at > clock_timestamp()"},
	})
	retry := buildCloudHarnessMapperLockModelRetry(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockModelRetryStatement, bound: retry,
		wantID: "CloudHarnessMapper.LockModelRetry", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
		wantSQLFragments:  []string{"hts.worker_epoch = $7", "FOR UPDATE OF hts, l", "execution_state = 'running'", "lease_token_hash IS NOT NULL AND lease_expires_at IS NULL", "lease_expires_at > clock_timestamp()", "model_started_at IS NOT NULL", "task_kind <> 'tool'"},
	})
	if !reflect.DeepEqual(lock.Values(), retry.Values()) {
		t.Fatal("retry lease scope mismatch")
	}
	renew := buildCloudHarnessMapperRenewTurn(yourbatis.DialectPostgres, harnessLeaseParams{Lease: lease, LeaseUntil: &until})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperRenewTurnStatement, bound: renew,
		wantID: "CloudHarnessMapper.RenewTurn", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.LeaseUntil", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.Lease.CodeSessionUUID", "params.Lease.Ref.OrganizationUUID", "params.Lease.Ref.WorkspaceUUID", "params.Lease.Ref.SessionUUID"},
		wantSQLFragments:  []string{"UPDATE harness_thread_leases l", "SET expires_at = target.until_at", "CAST($1 AS timestamptz)", "target.until_at > clock_timestamp()", "l.expires_at > clock_timestamp()", "l.worker_epoch = $5", "FROM harness_thread_state hts"},
		wantSQLAbsent:     []string{"jsonb_build_object", "lease_until", "execution->>"},
	})
	if !reflect.DeepEqual(renew.Values(), []any{&until, "session", "thread", "turn", int64(17), "code", "org", "workspace", "session"}) {
		t.Fatal("renew parameters are out of order")
	}
	workerID := "worker-a"
	claim := buildCloudHarnessMapperClaim(yourbatis.DialectPostgres, harnessClaimParams{
		Ref: ref, CodeSessionUUID: "code", TokenHash: "test hash", LeaseUntil: &until, WorkerID: &workerID,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperClaimStatement, bound: claim,
		wantID: "CloudHarnessMapper.Claim", wantKind: yourbatis.StatementSelect,
		wantArgumentNames:          []string{"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.CodeSessionUUID", "params.Ref.OrganizationUUID", "params.Ref.WorkspaceUUID", "params.Ref.SessionUUID", "params.TokenHash", "params.LeaseUntil", "params.WorkerID"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"WITH claimed AS", "UPDATE harness_thread_state hts", "DELETE FROM harness_thread_wakes w", "INSERT INTO harness_thread_leases", "hts.execution_state = 'running'", "l.expires_at <= NOW()", "SELECT c.worker_epoch", "LEFT JOIN harness_thread_hierarchy h"},
	})
	fastClaim := buildCloudHarnessMapperClaimQueuedRootFast(yourbatis.DialectPostgres, harnessFastClaimParams{
		Ref: ref, TokenHash: "test hash", LeaseUntil: &until, WorkerID: &workerID, Trace: HarnessTraceAnchor{TraceID: "t1", TurnSpanID: "s1", Sampled: true},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperClaimQueuedRootFastStatement, bound: fastClaim,
		wantID: "CloudHarnessMapper.ClaimQueuedRootFast", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.Ref.WorkspaceUUID", "params.Ref.SessionUUID", "params.Ref.OrganizationUUID",
			"params.Ref.UUID", "params.Ref.UUID",
			"params.Trace.TraceID", "params.Trace.TurnSpanID", "params.Trace.ParentSpanID", "params.Trace.TraceState", "params.Trace.Sampled", "params.Trace.TurnStartedAt", "params.Trace.SegmentStartedAt",
			"params.TokenHash", "params.LeaseUntil", "params.WorkerID",
		},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"WITH locked_session AS", "UPDATE harness_turns ht", "INSERT INTO harness_thread_state AS hts", "INSERT INTO harness_thread_leases", "INSERT INTO harness_thread_hierarchy", "LEFT JOIN harness_thread_hierarchy h"},
	})
	tokenRecovery := buildCloudHarnessMapperScheduleTurnRecoveryByToken(yourbatis.DialectPostgres, harnessTokenRecoveryParams{
		SessionUUID: "session", ThreadUUID: "thread", TurnUUID: "turn", TokenHash: "tok-hash", InputUUID: "rec-1",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperScheduleTurnRecoveryByTokenStatement, bound: tokenRecovery,
		wantID: "CloudHarnessMapper.ScheduleTurnRecoveryByToken", wantKind: yourbatis.StatementSelect,
		wantArgumentNames:          []string{"params.InputUUID", "params.SessionUUID", "params.ThreadUUID", "params.TurnUUID", "params.TokenHash", "params.NextDispatchAt", "params.NextDispatchAt"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"WITH updated AS", "DELETE FROM harness_thread_leases l", "INSERT INTO harness_thread_wakes", "l.token_hash = $5", "hts.execution_state = 'running'", "id = DEFAULT", "SELECT COUNT(*) FROM updated"},
	})
	clearLease := buildCloudHarnessMapperClearLeaseByToken(yourbatis.DialectPostgres, "session", "thread", "turn", "tok-hash")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperClearLeaseByTokenStatement, bound: clearLease,
		wantID: "CloudHarnessMapper.ClearLeaseByToken", wantKind: yourbatis.StatementDelete,
		wantArgumentNames:          []string{"sessionUUID", "threadUUID", "turnUUID", "tokenHash"},
		wantSensitiveArgumentNames: []string{"tokenHash"},
		wantSQLFragments:           []string{"DELETE FROM harness_thread_leases", "turn_uuid = $3", "token_hash = $4"},
	})
	stale := buildCloudHarnessMapperListStaleRunningRedisLeases(yourbatis.DialectPostgres, until, 32)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListStaleRunningRedisLeasesStatement, bound: stale,
		wantID: "CloudHarnessMapper.ListStaleRunningRedisLeases", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"olderThan", "limit"},
		wantSQLFragments:  []string{"FROM harness_thread_leases l", "l.token_hash IS NOT NULL", "l.expires_at IS NULL", "l.claimed_at <= $1"},
	})
	if want := []any{"session", "thread", "turn", "code", "org", "workspace", "session", "test hash", &until, &workerID}; !reflect.DeepEqual(claim.Values(), want) {
		t.Fatalf("claim parameters = %#v, want %#v", claim.Values(), want)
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
		wantSQLFragments:  []string{"FROM harness_thread_state hts", "hts.session_uuid = $1", "hts.thread_uuid = $2", "hts.execution_state = 'waiting_choice'", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFindResumeWorkStatement,
		bound:     buildCloudHarnessMapperFindResumeWork(yourbatis.DialectPostgres, ref, HarnessChoiceResponse),
		wantID:    "CloudHarnessMapper.FindResumeWork", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "kind"},
		wantSQLFragments:  []string{"hts.thread_uuid = $2", "hts.resume_input_uuid = $3", "hts.resume_input_kind = $4"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingToolsStatement,
		bound: buildCloudHarnessMapperResumeWaitingTools(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingChoice, ResumeKind: HarnessChoiceResponse, TaskUUID: "task", ToolUUID: "tool", Kind: HarnessToolTask, InputUUID: "answer",
		}),
		wantID: "CloudHarnessMapper.ResumeWaitingTools", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.InputUUID", "params.ResumeKind", "params.Kind",
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState",
		},
		wantSQLFragments: []string{"task_kind = $1", "task_uuid = NULLIF(CAST($2 AS text), '')", "tool_uuid = NULLIF(CAST($3 AS text), '')", "resume_input_kind = $5", "attempts = 0", "step_number = hts.step_number +", "hts.execution_state = $10", "INSERT INTO harness_thread_wakes", "id = DEFAULT"},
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
		wantID: "CloudHarnessMapper.ParkTool", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"toolUUID", "toolUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "execution_state = 'waiting_tool'", "tool_uuid = CAST($1 AS text)", "INSERT INTO harness_thread_wakes", "hts.task_kind = 'tool'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListReadyInputsStatement, bound: buildCloudHarnessMapperListReadyInputs(yourbatis.DialectPostgres, 0, nil, nil, 64),
		wantID: "CloudHarnessMapper.ListReadyInputs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"through", "after", "limit"},
		wantSQLFragments:  []string{"FROM harness_thread_wakes w", "COALESCE($1, (SELECT max(id) FROM harness_thread_wakes))", "w.id > $2 AND w.id <= scan.ceiling", "tc.pool = ''", "call.organization_uuid = s.organization_uuid", "call.workspace_uuid = s.workspace_uuid", "ORDER BY w.id LIMIT $3"},
		wantSQLAbsent:     []string{"w.session_uuid = $"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListReadyInputsStatement, bound: buildCloudHarnessMapperListReadyInputs(yourbatis.DialectPostgres, 0, nil, &ref, 64),
		wantID: "CloudHarnessMapper.ListReadyInputs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"through", "after", "scope.SessionUUID", "scope.WorkspaceUUID", "scope.OrganizationUUID", "limit"},
		wantSQLFragments:  []string{"w.session_uuid = $3", "s.workspace_uuid = $4", "s.organization_uuid = $5", "ORDER BY w.id LIMIT $6"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkInputPublishedStatement, bound: buildCloudHarnessMapperMarkInputPublished(yourbatis.DialectPostgres, ref, "input"),
		wantID: "CloudHarnessMapper.MarkInputPublished", wantKind: yourbatis.StatementDelete,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "inputUUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_wakes", "AND turn_uuid = $3", "input_uuid = $4"},
	})
	unscopedRef := ref
	unscopedRef.UUID = ""
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkInputPublishedStatement, bound: buildCloudHarnessMapperMarkInputPublished(yourbatis.DialectPostgres, unscopedRef, "input"),
		wantID: "CloudHarnessMapper.MarkInputPublished", wantKind: yourbatis.StatementDelete,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "inputUUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_wakes", "input_uuid = $3"},
		wantSQLAbsent:     []string{"turn_uuid"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferInputFallbackStatement, bound: buildCloudHarnessMapperDeferInputFallback(yourbatis.DialectPostgres, ref, "input"),
		wantID: "CloudHarnessMapper.DeferInputFallback", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "inputUUID"},
		wantSQLFragments:  []string{"UPDATE harness_thread_wakes", "SET fallback_at = NOW() + interval '2 seconds'", "AND turn_uuid = $3", "input_uuid = $4", "(fallback_at IS NULL OR fallback_at <= NOW())"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferInputFallbackStatement, bound: buildCloudHarnessMapperDeferInputFallback(yourbatis.DialectPostgres, unscopedRef, "input"),
		wantID: "CloudHarnessMapper.DeferInputFallback", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "inputUUID"},
		wantSQLFragments:  []string{"UPDATE harness_thread_wakes", "SET fallback_at = NOW() + interval '2 seconds'", "input_uuid = $3"},
		wantSQLAbsent:     []string{"turn_uuid"},
	})
}

func TestHarnessSubagentTaskBindings(t *testing.T) {
	params := harnessTaskParams{
		Lease: HarnessTurnLease{Ref: HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "session"}, Epoch: 17},
		State: HarnessWaitingSubagent, TaskUUID: "task", ToolUUID: "tool", Kind: HarnessSubagentTask,
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceTaskStatement, bound: buildCloudHarnessMapperAdvanceTask(yourbatis.DialectPostgres, params),
		wantID: "CloudHarnessMapper.AdvanceTask", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Kind", "params.State", "params.State",
			"params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments: []string{"DELETE FROM harness_thread_leases l", "DELETE FROM harness_thread_wakes w", "INSERT INTO harness_thread_wakes", "execution_state = $1", "task_kind = $4", "step_number = hts.step_number +", "hts.worker_epoch = $11"},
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
		wantSQLFragments:  []string{"hts.thread_uuid <> hts.session_uuid", "'waiting_subagent'", "ORDER BY hts.thread_uuid", "FOR UPDATE"},
	})
}

func TestHarnessInterruptTurnBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperInterruptTurnStatement,
		bound:     buildCloudHarnessMapperInterruptTurn(yourbatis.DialectPostgres, harnessInterruptParams{Ref: ref, State: HarnessInterrupted}),
		wantID:    "CloudHarnessMapper.InterruptTurn", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "DELETE FROM harness_thread_wakes w", "model_started_at = NULL", "hts.thread_uuid = $6", "hts.execution_state IN ('pending', 'running', 'waiting_choice', 'waiting_tool', 'waiting_subagent', 'waiting_budget')"},
	})
}

func TestHarnessBudgetParkAndResumeBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 4}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkBudgetStatement,
		bound:     buildCloudHarnessMapperParkBudget(yourbatis.DialectPostgres, lease, true),
		wantID:    "CloudHarnessMapper.ParkBudget", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"parked", "parked", "parked", "lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch", "parked", "parked"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "CASE WHEN $1 THEN 'waiting_budget' ELSE 'pending' END", "GREATEST(0, hts.attempts - 1)", "hts.execution_state = 'running'", "hts.worker_epoch", "model_started_at = NULL", "WHERE $8 AND w.session_uuid = u.session_uuid", "WHERE NOT $9 AND u.resume_input_uuid IS NOT NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListWaitingBudgetStatement,
		bound:     buildCloudHarnessMapperListWaitingBudget(yourbatis.DialectPostgres, "session"),
		wantID:    "CloudHarnessMapper.ListWaitingBudget", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"hts.execution_state = 'waiting_budget'", "ORDER BY hts.thread_uuid", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeBudgetStatement,
		bound:     buildCloudHarnessMapperResumeBudget(yourbatis.DialectPostgres, harnessBudgetResumeParams{SessionUUID: "session", ThreadUUID: "thread", TurnUUID: "turn", InputUUID: "resume-1", ResumeKind: HarnessBudgetResumed}),
		wantID:    "CloudHarnessMapper.ResumeBudget", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.InputUUID", "params.ResumeKind", "params.SessionUUID", "params.ThreadUUID", "params.TurnUUID"},
		wantSQLFragments:  []string{"execution_state = 'pending'", "INSERT INTO harness_thread_wakes", "hts.execution_state = 'waiting_budget'"},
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
		wantSQLFragments:  []string{"FROM harness_thread_leases l", "s.workspace_uuid", "t.execution_state = 'running'", "l.expires_at <= clock_timestamp()"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         cloudHarnessMapperScheduleTurnRecoveryStatement,
		bound:             buildCloudHarnessMapperScheduleTurnRecovery(yourbatis.DialectPostgres, params),
		wantID:            "CloudHarnessMapper.ScheduleTurnRecovery",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.InputUUID", "params.SessionUUID", "params.ThreadUUID", "params.TurnUUID", "params.NextDispatchAt", "params.NextDispatchAt"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "INSERT INTO harness_thread_wakes", "CAST($5 AS timestamptz)", "CAST($6 AS timestamptz)", "resume_input_kind = 'turn_recovery'", "l.expires_at <= clock_timestamp()"},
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
			Lease: lease, TaskUUID: "cmp-task", CompactContinue: false, HitMaxTokens: true, PreCompactionTokens: 100_000, HasReport: true,
		}),
		wantID:            "CloudHarnessMapper.StartCompaction",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.TaskUUID", "params.CompactContinue", "params.HasReport", "params.PreCompactionTokens", "params.HitMaxTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "task_kind = 'compaction'", "tool_uuid = NULL", "'has_compaction_report'", "'compact_after_tools', false", "'hit_max_tokens'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceCompactionContinueStatement,
		bound: buildCloudHarnessMapperAdvanceCompactionContinue(yourbatis.DialectPostgres, harnessCompactionContinueParams{
			Lease: lease, TaskUUID: "cont-task",
		}),
		wantID:            "CloudHarnessMapper.AdvanceCompactionContinue",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.TaskUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "task_kind = 'compaction_continue'", "tool_uuid = NULL", "'compactions'", "step_number = hts.step_number + 1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingCompactionStatement,
		bound: buildCloudHarnessMapperResumeWaitingCompaction(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingSubagent, ResumeKind: HarnessSubagentResult, TaskUUID: "cmp-resume", InputUUID: "delegate",
		}),
		wantID:            "CloudHarnessMapper.ResumeWaitingCompaction",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.TaskUUID", "params.InputUUID", "params.ResumeKind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"task_kind = 'compaction'", "tool_uuid = NULL", "'compact_continue', true", "resume_input_kind = $3", "hts.execution_state = $7", "INSERT INTO harness_thread_wakes"},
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
		wantSQLFragments:  []string{"FROM harness_thread_state hts", "hts.session_uuid = $1", "hts.thread_uuid = $2", "hts.resume_input_kind", "AS wake_pending"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkWaitingSubagentStatement,
		bound: buildCloudHarnessMapperParkWaitingSubagent(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingTool, ResumeKind: HarnessToolResult, TaskUUID: "sub-task", ToolUUID: "sub-tool", Kind: HarnessSubagentTask, InputUUID: "tool-1",
		}),
		wantID:   "CloudHarnessMapper.ParkWaitingSubagent",
		wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.InputUUID", "params.ResumeKind",
			"params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState",
		},
		wantSQLFragments: []string{"DELETE FROM harness_thread_leases l", "DELETE FROM harness_thread_wakes w", "execution_state = 'waiting_subagent'", "hts.execution_state = $9"},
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
		wantID: "CloudHarnessMapper.AdvanceRunningTools", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "execution_state = 'pending'", "task_kind = $1", "step_number = hts.step_number +", "hts.execution_state = $8"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceRunningCompactionStatement,
		bound: buildCloudHarnessMapperAdvanceRunningCompaction(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, FromState: "running", TaskUUID: "task",
		}),
		wantID: "CloudHarnessMapper.AdvanceRunningCompaction", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.TaskUUID", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.FromState"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "task_kind = 'compaction'", "'compact_continue', true", "hts.execution_state = $5"},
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
		wantSQLFragments:  []string{"UPDATE harness_thread_state hts", "SET llm_retry = CAST($1 AS jsonb)", "hts.execution_state = 'running'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDeferModelRetryStatement,
		bound: buildCloudHarnessMapperDeferModelRetry(yourbatis.DialectPostgres, harnessLLMRetryParams{
			Lease:     lease,
			RetryJSON: `{"retry_id":"rid-1","retry":1}`,
		}),
		wantID:            "CloudHarnessMapper.DeferModelRetry",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.RetryJSON", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.NextDispatchAt", "params.NextDispatchAt"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "INSERT INTO harness_thread_wakes", "CAST($6 AS timestamptz)", "COALESCE(CAST($7 AS timestamptz)", "execution_state = 'pending'", "attempts = GREATEST(0, hts.attempts - 1)", "llm_retry = CAST($1 AS jsonb)"},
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
		wantKind:                   yourbatis.StatementSelect,
		wantArgumentNames:          []string{"params.TaskUUID", "params.MessagesJSON", "params.HitMaxTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSensitiveArgumentNames: []string{"params.MessagesJSON"},
		wantSQLFragments:           []string{"DELETE FROM harness_thread_leases l", "task_kind = 'turn_continue'", "'continue_messages', CAST($2 AS jsonb)", "'turn_continuations'", "'hit_max_tokens'", "step_number = hts.step_number + 1"},
	})
}

func TestHarnessFinishBindings(t *testing.T) {
	contract := mapperBuilderContract{
		statement: cloudHarnessMapperFinishStatement,
		wantID:    "CloudHarnessMapper.Finish", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.State", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.AllowUnstarted"},
		wantSQLFragments:  []string{"DELETE FROM harness_thread_leases l", "hts.worker_epoch = $5", "hts.execution_state = 'running'", "AND ($6 OR hts.model_started_at IS NOT NULL)"},
	}
	contract.wantSQLAbsent = []string{"GREATEST", "has_compaction_report"}
	contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, harnessFinishParams{State: "pending"})
	assertMapperBuilderContract(t, contract)
	terminalContract := contract
	terminalContract.wantSQLAbsent = []string{"INSERT INTO harness_thread_wakes", "fallback_at", "GREATEST"}
	terminalContract.wantSQLFragments = append(append([]string(nil), contract.wantSQLFragments...), "ARRAY['compaction_report', 'has_compaction_report']")
	for _, params := range []harnessFinishParams{{State: "completed", AllowUnstarted: true}, {State: "failed", Lease: HarnessTurnLease{DirectDelivery: true}}} {
		terminalContract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, params)
		assertMapperBuilderContract(t, terminalContract)
	}
	contract.wantSQLAbsent = nil
	contract.wantSQLFragments = append(contract.wantSQLFragments, "INSERT INTO harness_thread_wakes", "NOW() + interval '2 seconds'", "resume_input_uuid = CAST(gen_random_uuid() AS text)", "resume_input_kind = 'turn_recovery'")
	contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, harnessFinishParams{State: "pending"})
	assertMapperBuilderContract(t, contract)
	contract.wantSQLAbsent = []string{"llm_retry", "continue_messages"}
	contract.wantSQLFragments = append(contract.wantSQLFragments, "GREATEST(0, hts.attempts - 1)")
	contract.bound = buildCloudHarnessMapperFinish(yourbatis.DialectPostgres, harnessFinishParams{State: "pending", Drained: true, Lease: HarnessTurnLease{DirectDelivery: true}})
	assertMapperBuilderContract(t, contract)
}

func TestHarnessAbandonUnstartedClaimBindings(t *testing.T) {
	lease := HarnessTurnLease{Ref: HarnessTurnRef{SessionUUID: "session", ThreadUUID: "thread", UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace"}, CodeSessionUUID: "code", Epoch: 3}
	bound := buildCloudHarnessMapperAbandonUnstartedClaim(yourbatis.DialectPostgres, harnessAbandonParams{Lease: lease, TokenHash: "hash"})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAbandonUnstartedClaimStatement, bound: bound,
		wantID: "CloudHarnessMapper.AbandonUnstartedClaim", wantKind: yourbatis.StatementSelect,
		wantArgumentNames:          []string{"params.Lease.Ref.SessionUUID", "params.Lease.Ref.ThreadUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "params.TokenHash", "params.Lease.CodeSessionUUID", "params.Lease.Ref.OrganizationUUID", "params.Lease.Ref.WorkspaceUUID", "params.Lease.Ref.SessionUUID"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"UPDATE harness_thread_state hts", "DELETE FROM harness_thread_leases l", "INSERT INTO harness_thread_wakes", "hts.execution_state = 'running'", "hts.worker_epoch = $4", "l.token_hash = $5", "attempts = GREATEST(0, hts.attempts - 1)", "hts.model_started_at IS NULL", "cs.organization_uuid = $7", "cs.workspace_uuid = $8"},
	})
	if !reflect.DeepEqual(bound.Values(), []any{"session", "thread", "turn", int64(3), "hash", "code", "org", "workspace", "session"}) {
		t.Fatal("unexpected binding order")
	}
}

func TestHarnessToolBatchStatusBindings(t *testing.T) {
	ref := HarnessTurnRef{SessionUUID: "session", ThreadUUID: "thread", UUID: "turn"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperToolBatchStatusStatement,
		bound:     buildCloudHarnessMapperToolBatchStatus(yourbatis.DialectPostgres, ref, "task"),
		wantID:    "CloudHarnessMapper.ToolBatchStatus", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "taskUUID"},
		wantSQLFragments:  []string{"hts.session_uuid = $1 AND hts.thread_uuid = $2", "hts.execution_input_uuid = $3", "hts.task_uuid = $4", "tc.message_id = anchor.message_id", "BOOL_AND(tc.result_text IS NOT NULL OR tc.subagent_thread_uuid IS NOT NULL)"},
		wantSQLAbsent:     []string{"tc.arguments", "tc.result_media", "FOR UPDATE"},
	})
}

func TestFinishDelegationBindings(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFinishDelegationStatement, bound: buildCloudHarnessMapperFinishDelegation(yourbatis.DialectPostgres, harnessToolResultParams{Ref: HarnessTurnRef{SessionUUID: "session", ThreadUUID: "parent", UUID: "turn"}, ToolUUID: "tool", Text: "result", Failed: true}, "child"),
		wantID: "CloudHarnessMapper.FinishDelegation", wantKind: yourbatis.StatementSelect,
		wantArgumentNames:          []string{"params.Text", "params.Media", "params.Failed", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.ToolUUID", "childUUID"},
		wantSensitiveArgumentNames: []string{"params.Text", "params.Media"},
		wantSQLFragments:           []string{"UPDATE harness_tool_calls", "session_uuid = $4 AND thread_uuid = $5", "execution_turn_uuid = $6", "uuid = $7 AND result_text IS NULL", "subagent_thread_uuid = $8", "RETURNING uuid, call_id, tool_name, subagent_thread_uuid"},
	})
}

func TestRepairPendingWakesBindings(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperRepairPendingWakesStatement, bound: buildCloudHarnessMapperRepairPendingWakes(yourbatis.DialectPostgres, 64),
		wantID: "CloudHarnessMapper.RepairPendingWakes", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"}, wantSQLFragments: []string{"t.execution_state = 'pending'", "FROM harness_thread_leases", "FROM harness_thread_wakes", "next_dispatch_at", "LIMIT $1", "FOR UPDATE OF t SKIP LOCKED", "ON CONFLICT (session_uuid, thread_uuid) DO NOTHING", "interval '10 seconds'"},
	})
}

func TestHarnessRecoveryReleaseBindings(t *testing.T) {
	for _, handoff := range []bool{false, true} {
		contract := mapperBuilderContract{
			statement: cloudHarnessMapperReleaseTurnStatement,
			bound:     buildCloudHarnessMapperReleaseTurn(yourbatis.DialectPostgres, HarnessTurnLease{}, handoff),
			wantID:    "CloudHarnessMapper.ReleaseTurn", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"lease.Ref.SessionUUID", "lease.Ref.ThreadUUID", "lease.Ref.UUID", "lease.Epoch"},
			wantSQLFragments:  []string{"hts.execution_state = 'running'", "hts.worker_epoch = $4", "INSERT INTO harness_thread_wakes"},
		}
		if handoff {
			contract.wantSQLFragments = append(contract.wantSQLFragments, "attempts = GREATEST(0, hts.attempts - 1)")
		} else {
			contract.wantSQLAbsent = []string{"attempts ="}
		}
		assertMapperBuilderContract(t, contract)
	}
}

func TestBatchBudgetCount(t *testing.T) {
	ref := HarnessTurnRef{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread", UUID: "input"}
	const id = "CloudHarnessMapper.CountBatchTools"
	assertMapperExecutionError(t, mapperExecutionErrorContract{statementID: id, kind: yourbatis.StatementSelect, query: true, call: func(executor yourbatis.Executor) error {
		_, err := NewCloudHarnessMapper(executor).CountBatchTools(t.Context(), ref, "tool")
		return err
	}})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperCountBatchToolsStatement, bound: buildCloudHarnessMapperCountBatchTools(yourbatis.DialectPostgres, ref, "tool"),
		wantID: id, wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID", "ref.OrganizationUUID", "ref.WorkspaceUUID"},
		wantSQLFragments:  []string{"SELECT COUNT(*) AS batch_size", "tc.message_id = anchor.message_id", "anchor.session_uuid = $1", "anchor.thread_uuid = $2", "anchor.execution_turn_uuid = $3", "anchor.uuid = $4", "s.organization_uuid = $5", "s.workspace_uuid = $6"},
		wantSQLAbsent:     []string{"result_text", "result_media", "arguments"},
	})
	for _, tc := range []struct {
		value driver.Value
		want  int
		bad   bool
	}{{"bad", 0, true}, {int64(0), 0, false}, {int64(5), 5, false}} {
		e := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"batch_size"}, rows: [][]driver.Value{{tc.value}}})
		got, err := NewCloudHarnessMapper(e).CountBatchTools(t.Context(), ref, "tool")
		if (err != nil) != tc.bad || got != tc.want {
			t.Fatalf("got %d, %v", got, err)
		}
	}
}
