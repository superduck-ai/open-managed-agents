package db

import (
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessCreateTurnAndOrderBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "input", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	create := buildCloudHarnessMapperCreateForInput(yourbatis.DialectPostgres, ref)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperCreateForInputStatement, bound: create,
		wantID: "CloudHarnessMapper.CreateForInput", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.UUID"},
		wantSQLFragments:  []string{"INSERT INTO harness_thread_state", "FROM harness_inputs", "state = 'queued'", "ON CONFLICT (session_uuid, thread_uuid)", "RETURNING execution_input_uuid AS uuid"},
	})
	current := buildCloudHarnessMapperLockCurrentTurn(yourbatis.DialectPostgres, ref)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockCurrentTurnStatement, bound: current,
		wantID: "CloudHarnessMapper.LockCurrentTurn", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID"},
		wantSQLFragments:  []string{"session_uuid = $1", "thread_uuid = session_uuid", "execution_input_uuid IS NOT NULL", "FOR UPDATE"},
	})
	if !reflect.DeepEqual(create.Values(), []any{"session", "input"}) || !reflect.DeepEqual(current.Values(), []any{"session"}) {
		t.Fatal("input scope parameters are out of order")
	}
}

func TestHarnessModelLeaseBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	until := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 17}
	lock := buildCloudHarnessMapperLockModelLease(yourbatis.DialectPostgres, lease)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockModelLeaseStatement, bound: lock,
		wantID: "CloudHarnessMapper.LockModelLease", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lease.CodeSessionUUID", "lease.Ref.OrganizationUUID", "lease.Ref.WorkspaceUUID", "lease.Ref.SessionUUID", "lease.Epoch"},
		wantSQLFragments:  []string{"workspace_uuid = $3", "current_worker_epoch = $5", "worker_lease_expires_at > NOW()", "FOR UPDATE"},
	})
	if want := []any{"code", "org", "workspace", "session", int64(17)}; !reflect.DeepEqual(lock.Values(), want) {
		t.Fatalf("lock parameters = %#v, want %#v", lock.Values(), want)
	}
	grant := buildCloudHarnessMapperGrantModelLease(yourbatis.DialectPostgres, harnessClaimParams{
		Ref: ref, CodeSessionUUID: "code", TokenHash: "test hash", LeaseUntil: until,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperGrantModelLeaseStatement, bound: grant,
		wantID: "CloudHarnessMapper.GrantModelLease", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.TokenHash", "params.LeaseUntil", "params.CodeSessionUUID", "params.Ref.OrganizationUUID", "params.Ref.WorkspaceUUID", "params.Ref.SessionUUID"},
		wantSensitiveArgumentNames: []string{"params.TokenHash"},
		wantSQLFragments:           []string{"worker_lease_expires_at <= NOW()", "RETURNING current_worker_epoch"},
	})
	if want := []any{"test hash", until, "code", "org", "workspace", "session"}; !reflect.DeepEqual(grant.Values(), want) {
		t.Fatal("grant parameters are out of order")
	}
}

func TestHarnessToolCheckpointBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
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
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperInsertToolStatement,
		bound:     buildCloudHarnessMapperInsertTool(yourbatis.DialectPostgres, insertParams),
		wantID:    "CloudHarnessMapper.InsertTool", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{
			"params.ToolUUID", "params.Key.Scope.SessionUUID", "params.Key.UUID",
			"params.ExecutionTurnUUID", "params.TurnUUID",
			"params.MessageID", "params.CallIndex", "params.CallID", "params.Name", "params.Arguments", "params.ApprovalRequired",
		},
		wantSensitiveArgumentNames: []string{"params.Arguments"},
		wantSQLFragments:           []string{"INSERT INTO harness_tool_calls", "VALUES (", "approval_required"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListToolBatchStatement,
		bound:     buildCloudHarnessMapperListToolBatch(yourbatis.DialectPostgres, ref, "tool"),
		wantID:    "CloudHarnessMapper.ListToolBatch", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.UUID", "toolUUID"},
		wantSQLFragments:  []string{"FROM harness_tool_calls tc", "JOIN harness_tool_calls anchor", "anchor.session_uuid = $1", "ORDER BY tc.call_index"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFinishToolStatement,
		bound:     buildCloudHarnessMapperFinishTool(yourbatis.DialectPostgres, harnessToolResultParams{Ref: ref, ToolUUID: "tool", Text: "output"}),
		wantID:    "CloudHarnessMapper.FinishTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.Text", "params.Failed", "params.Ref.SessionUUID", "params.Ref.UUID", "params.ToolUUID"},
		wantSensitiveArgumentNames: []string{"params.Text"},
		wantSQLFragments:           []string{"UPDATE harness_tool_calls", "result_text = $1", "execution_turn_uuid = $4", "uuid = $5", "result_text IS NULL"},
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
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperLockWaitingChoiceStatement,
		bound:     buildCloudHarnessMapperLockWaitingChoice(yourbatis.DialectPostgres, ref),
		wantID:    "CloudHarnessMapper.LockWaitingChoice", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID"},
		wantSQLFragments:  []string{"FROM harness_thread_state", "session_uuid = $1", "execution->>'state' = 'waiting_choice'", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperFindResumeWorkStatement,
		bound:     buildCloudHarnessMapperFindResumeWork(yourbatis.DialectPostgres, ref, HarnessChoiceResponse),
		wantID:    "CloudHarnessMapper.FindResumeWork", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.UUID", "kind"},
		wantSQLFragments:  []string{"execution->>'resume_input_uuid' = $2", "execution->>'resume_input_kind' = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingToolsStatement,
		bound: buildCloudHarnessMapperResumeWaitingTools(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, TaskUUID: "task", ToolUUID: "tool", Kind: HarnessToolTask, InputUUID: "answer",
		}),
		wantID: "CloudHarnessMapper.ResumeWaitingTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{
			"params.Kind", "params.TaskUUID", "params.ToolUUID", "params.InputUUID",
			"params.Ref.SessionUUID", "params.Ref.UUID",
		},
		wantSQLFragments: []string{"'task_kind', CAST($1 AS text)", "'task_uuid', CAST($2 AS text)", "'tool_uuid', CAST($3 AS text)", "execution->>'state' = 'waiting_choice'"},
	})
}

func TestHarnessApprovalBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	bound := buildCloudHarnessMapperDecideTool(yourbatis.DialectPostgres, harnessToolDecisionParams{
		Ref: ref, ToolUUID: "tool", Decision: "deny", DenyMessage: "reason",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperDecideToolStatement, bound: bound,
		wantSensitiveArgumentNames: []string{"params.DenyMessage"}, wantID: "CloudHarnessMapper.DecideTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.Decision", "params.DenyMessage", "params.Ref.SessionUUID", "params.Ref.UUID", "params.ToolUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls", "decision = $1", "approval_required = true", "decision = ''", "result_text IS NULL"},
	})
}

func TestHarnessExternalWakeBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	params := harnessLeaseParams{Lease: HarnessTurnLease{Ref: ref, Epoch: 17}}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperParkToolStatement, bound: buildCloudHarnessMapperParkTool(yourbatis.DialectPostgres, params, "tool"),
		wantID: "CloudHarnessMapper.ParkTool", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"toolUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch", "toolUUID"},
		wantSQLFragments:  []string{"'state', 'waiting_tool'", "execution->>'tool_uuid' = $5"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperListReadyInputsStatement, bound: buildCloudHarnessMapperListReadyInputs(yourbatis.DialectPostgres, 64),
		wantID: "CloudHarnessMapper.ListReadyInputs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"call.organization_uuid = s.organization_uuid", "call.workspace_uuid = s.workspace_uuid", "LIMIT $1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkInputPublishedStatement, bound: buildCloudHarnessMapperMarkInputPublished(yourbatis.DialectPostgres, ref, "input"),
		wantID: "CloudHarnessMapper.MarkInputPublished", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.UUID", "inputUUID"},
		wantSQLFragments:  []string{"execution - 'wake_pending'", "execution->>'resume_input_uuid' = $3"},
	})
}

func TestHarnessSubagentTaskBindings(t *testing.T) {
	params := harnessTaskParams{
		Lease: HarnessTurnLease{Ref: HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, Epoch: 17},
		State: "pending", TaskUUID: "task", ToolUUID: "tool", Kind: HarnessSubagentTask,
		SubagentThreadUUID: new("child"), DelegationToolUUID: new("delegate"),
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceTaskStatement, bound: buildCloudHarnessMapperAdvanceTask(yourbatis.DialectPostgres, params),
		wantID: "CloudHarnessMapper.AdvanceTask", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.SubagentThreadUUID", "params.DelegationToolUUID",
			"params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments: []string{"'subagent_thread_uuid', CAST($5 AS text)", "'delegation_tool_uuid', CAST($6 AS text)", "CAST(execution->>'worker_epoch' AS bigint) = $9"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperCountExecutionToolsStatement, bound: buildCloudHarnessMapperCountExecutionTools(yourbatis.DialectPostgres, params.Lease.Ref, params.DelegationToolUUID),
		wantID: "CloudHarnessMapper.CountExecutionTools", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.SessionUUID", "ref.UUID", "delegationToolUUID"},
		wantSQLFragments:  []string{"SELECT COUNT(*) FROM harness_tool_calls tc", "tc.turn_uuid = $3"},
	})
}

func TestHarnessInterruptTurnBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperInterruptTurnStatement,
		bound:     buildCloudHarnessMapperInterruptTurn(yourbatis.DialectPostgres, harnessInterruptParams{Ref: ref, State: HarnessInterrupted}),
		wantID:    "CloudHarnessMapper.InterruptTurn", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.State", "params.State", "params.TaskUUID", "params.ToolUUID", "params.Kind", "params.Ref.SessionUUID", "params.Ref.UUID"},
		wantSQLFragments:  []string{"'lease_until', NULL", "'subagent_thread_uuid', NULL", "execution->>'state' IN ('pending', 'running', 'waiting_choice', 'waiting_tool')"},
	})
}

func TestHarnessCompactionBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: "code", Epoch: 9}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkCompactAfterToolsStatement,
		bound:     buildCloudHarnessMapperMarkCompactAfterTools(yourbatis.DialectPostgres, harnessCompactionMarkParams{Lease: lease, Subagent: false, PreCompactionTokens: 90_000}),
		wantID:    "CloudHarnessMapper.MarkCompactAfterTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.PreCompactionTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'compact_after_tools', true", "'pre_compaction_tokens', CAST($1 AS bigint)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperMarkCompactAfterToolsStatement,
		bound:     buildCloudHarnessMapperMarkCompactAfterTools(yourbatis.DialectPostgres, harnessCompactionMarkParams{Lease: lease, Subagent: true, PreCompactionTokens: 80_000}),
		wantID:    "CloudHarnessMapper.MarkCompactAfterTools", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.PreCompactionTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'subagent_compact_after_tools', true", "'subagent_pre_compaction_tokens', CAST($1 AS bigint)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperStartCompactionStatement,
		bound: buildCloudHarnessMapperStartCompaction(yourbatis.DialectPostgres, harnessStartCompactionParams{
			Lease: lease, TaskUUID: "cmp-task", CompactContinue: false, PreCompactionTokens: 100_000, Report: "secret report",
			Subagent: true, SubagentThreadUUID: new("child"), DelegationToolUUID: new("delegate"),
		}),
		wantID:                     "CloudHarnessMapper.StartCompaction",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.TaskUUID", "params.CompactContinue", "params.Report", "params.SubagentThreadUUID", "params.DelegationToolUUID", "params.PreCompactionTokens", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSensitiveArgumentNames: []string{"params.Report"},
		wantSQLFragments:           []string{"'task_kind', 'compaction'", "'tool_uuid', NULL", "'subagent_compact_after_tools', false"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperAdvanceCompactionContinueStatement,
		bound: buildCloudHarnessMapperAdvanceCompactionContinue(yourbatis.DialectPostgres, harnessCompactionContinueParams{
			Lease: lease, TaskUUID: "cont-task", Subagent: false,
		}),
		wantID:            "CloudHarnessMapper.AdvanceCompactionContinue",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.TaskUUID", "params.SubagentThreadUUID", "params.DelegationToolUUID", "params.Lease.Ref.SessionUUID", "params.Lease.Ref.UUID", "params.Lease.Epoch"},
		wantSQLFragments:  []string{"'task_kind', 'compaction_continue'", "'tool_uuid', NULL", "'compactions'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: cloudHarnessMapperResumeWaitingCompactionStatement,
		bound: buildCloudHarnessMapperResumeWaitingCompaction(yourbatis.DialectPostgres, harnessResumeWaitingParams{
			Ref: ref, TaskUUID: "cmp-resume", InputUUID: "answer",
		}),
		wantID:            "CloudHarnessMapper.ResumeWaitingCompaction",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.TaskUUID", "params.InputUUID", "params.Ref.SessionUUID", "params.Ref.UUID"},
		wantSQLFragments:  []string{"'task_kind', 'compaction'", "'tool_uuid', NULL", "'compact_continue', true", "execution->>'state' = 'waiting_choice'"},
	})
}
