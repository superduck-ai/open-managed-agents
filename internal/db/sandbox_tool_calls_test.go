package db

import (
	"errors"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestLostSandboxToolCallPreservesFirstAudit(t *testing.T) {
	size := int64(40000)
	key, digest := "retry", "same"
	for _, tc := range []struct {
		name, audit string
		report      SandboxToolCallReport
		conflict    bool
	}{
		{"different inline", `{"content": []}`, SandboxToolCallReport{Result: []byte(`{"content":[{"type":"text","text":"new"}]}`)}, true},
		{"different object", `{"object_key":"original","bytes":40000,"sha256":"other"}`, SandboxToolCallReport{ResultObjectKey: &key, ResultSHA256: &digest, ResultBytes: &size}, true},
		{"inline after object", `{"object_key":"original","bytes":40000,"sha256":"same"}`, SandboxToolCallReport{Result: []byte(`{"content":[]}`)}, true},
		{"same object uploaded again", `{"object_key":"original","bytes":40000,"sha256":"same"}`, SandboxToolCallReport{ResultObjectKey: &key, ResultSHA256: &digest, ResultBytes: &size}, false},
		{"same inline JSONB", `{"content": [], "isError": false}`, SandboxToolCallReport{Result: []byte(`{"isError":false,"content":[]}`)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := sandboxToolCallRow{State: "lost", LateResult: []byte(tc.audit)}
			report := tc.report
			report.Event = "succeeded"
			err := recordCompletedToolCallReport(&row, report)
			if tc.conflict && !errors.Is(err, ErrToolCallConflict) || !tc.conflict && err != nil || string(row.LateResult) != tc.audit {
				t.Fatalf("audit preserved=%t err=%v", string(row.LateResult) == tc.audit, err)
			}
		})
	}
}

func TestLostSandboxToolCallRejectsNonResultReports(t *testing.T) {
	const audit = `{"object_key":"audit"}`
	for _, event := range []string{"oauth_wait", "oauth_resume", "unknown"} {
		row := sandboxToolCallRow{State: "lost", LateResult: []byte(audit)}
		err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: event}, time.Now())
		if !errors.Is(err, ErrToolCallConflict) || string(row.LateResult) != audit {
			t.Errorf("%s: audit preserved=%t, err=%v", event, string(row.LateResult) == audit, err)
		}
	}
}

func TestSandboxToolCallOAuthWaitKeepsLeaseAndCancellation(t *testing.T) {
	now := time.Now().UTC()
	lease := now.Add(time.Minute)
	row := sandboxToolCallRow{State: "running", DeadlineAt: now.Add(time.Second), LeaseExpiresAt: &lease}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "oauth_wait"}, now); err != nil {
		t.Fatal(err)
	}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "oauth_wait"}, now); err == nil {
		t.Fatal("同一调用不能叠加两个独立授权等待")
	}
	expireSandboxToolCall(&row, now.Add(5*time.Second))
	if row.State != "running" {
		t.Fatal("授权等待不应消耗执行超时")
	}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "oauth_resume"}, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if row.OAuthWaitStartedAt != nil || !row.DeadlineAt.Equal(now.Add(6*time.Second)) {
		t.Fatal("授权完成必须恢复原剩余执行预算")
	}
	row.OAuthWaitStartedAt = &now
	expireSandboxToolCall(&row, lease.Add(sandboxToolCallLeaseGrace+time.Second))
	if row.State != "lost" {
		t.Fatal("授权等待不能掩盖执行器租约丢失")
	}
}

func TestSandboxToolCallRejectCannotUndoRunningAttempt(t *testing.T) {
	now := time.Now().UTC()
	sandbox := "sandbox"
	row := sandboxToolCallRow{State: "running", Attempt: 2, SandboxUUID: &sandbox, DeadlineAt: now.Add(time.Minute)}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "reject"}, now); err != nil || row.State != "running" {
		t.Fatalf("running reject: %+v %v", row, err)
	}
}

func TestSandboxToolCallInterruptedRequiresKnownReason(t *testing.T) {
	now := time.Now().UTC()
	row := sandboxToolCallRow{State: "running", DeadlineAt: now.Add(time.Minute)}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "interrupted", Reason: "unknown"}, now); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("unknown reason accepted: %+v %v", row, err)
	}
}

func TestSandboxToolCallDeadlineExpiresDispatchBeforeCommit(t *testing.T) {
	now := time.Now().UTC()
	row := sandboxToolCallRow{State: "dispatched", DeadlineAt: now.Add(-time.Second)}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "started"}, now); err != nil || row.State != "expired" {
		t.Fatalf("expired dispatch started: %+v %v", row, err)
	}
	if row.CancelReason == nil || *row.CancelReason != "deadline" {
		t.Fatal("missing deadline stop reason")
	}
}

func TestSandboxToolCallQueueDeadlineDoesNotLimitExecution(t *testing.T) {
	now := time.Now().UTC()
	lease := now.Add(time.Second)
	timeout := int64(600000)
	row := sandboxToolCallRow{State: "dispatched", DeadlineAt: now.Add(time.Second), TimeoutMS: &timeout, LeaseExpiresAt: &lease}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "started"}, now); err != nil || row.State != "running" {
		t.Fatalf("started: %+v %v", row, err)
	}
	if !row.DeadlineAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("execution deadline=%v want start plus timeout", row.DeadlineAt)
	}
	later := now.Add(20 * time.Second)
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "heartbeat"}, later); err != nil || row.State != "running" {
		t.Fatalf("queue deadline stopped execution: %+v %v", row, err)
	}
}

func TestSandboxToolCallWithoutTimeoutKeepsSubmittedDeadline(t *testing.T) {
	now := time.Now().UTC()
	lease := now.Add(time.Second)
	deadline := now.Add(time.Minute)
	row := sandboxToolCallRow{State: "dispatched", DeadlineAt: deadline, LeaseExpiresAt: &lease}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "started"}, now); err != nil || !row.DeadlineAt.Equal(deadline) {
		t.Fatalf("legacy deadline changed: %+v %v", row, err)
	}
}

func TestSandboxToolCallExpiredDispatchLeaseRequeuesAndRejectsLateStart(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-time.Second)
	sandbox := "sandbox"
	row := sandboxToolCallRow{State: "dispatched", Attempt: 1, SandboxUUID: &sandbox, DeadlineAt: now.Add(time.Minute), LeaseExpiresAt: &expired}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "started"}, now); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("late start accepted: %+v %v", row, err)
	}
	if row.State != "pending" || row.SandboxUUID != nil || row.LeaseExpiresAt != nil {
		t.Fatalf("dispatch not requeued: %+v", row)
	}
}

func TestSandboxToolCallRunningLeaseLossIsLost(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	row := sandboxToolCallRow{State: "running", DeadlineAt: now.Add(time.Minute), LeaseExpiresAt: &expired}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "heartbeat"}, now); err != nil || row.State != "lost" {
		t.Fatalf("lost running call: %+v %v", row, err)
	}
	if row.ErrorCode == nil || *row.ErrorCode != "executor_lost" {
		t.Fatalf("missing lost code: %+v", row)
	}
}

func TestSandboxToolCallUserCancelBeforeCommitIsCancelled(t *testing.T) {
	now := time.Now().UTC()
	lease := now.Add(time.Second)
	row := sandboxToolCallRow{State: "dispatched", DeadlineAt: now.Add(time.Minute), LeaseExpiresAt: &lease}
	stopSandboxToolCall(&row, "user", now)
	if row.State != "cancelled" || row.LeaseExpiresAt != nil || row.FinishedAt == nil {
		t.Fatalf("dispatched cancel: %+v", row)
	}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "started"}, now); err != nil || row.State != "cancelled" {
		t.Fatalf("start after cancel: %+v %v", row, err)
	}
}

func TestSandboxToolCallInterruptedMapsReasonIndependentOfServerState(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		state, reason, want string
		code                string
	}{
		{"running", "deadline", "cancelled", ""},
		{"running", "stop_requested", "cancelled", ""},
		{"running", "executor_shutdown", "failed", "executor_interrupted"},
		{"dispatched", "executor_shutdown", "failed", "executor_interrupted"},
		{"cancel_requested", "executor_shutdown", "cancelled", ""},
		{"cancel_requested", "stop_requested", "cancelled", ""},
	} {
		lease := now.Add(time.Second)
		row := sandboxToolCallRow{State: tc.state, DeadlineAt: now.Add(time.Minute), LeaseExpiresAt: &lease}
		err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "interrupted", Reason: tc.reason, Result: []byte(`{"content":[]}`)}, now)
		if err != nil || row.State != tc.want || row.FinishedAt == nil || string(row.Result) != `{"content":[]}` {
			t.Fatalf("%s/%s: %+v %v", tc.state, tc.reason, row, err)
		}
		code := ""
		if row.ErrorCode != nil {
			code = *row.ErrorCode
		}
		if code != tc.code {
			t.Fatalf("%s/%s code=%q", tc.state, tc.reason, code)
		}
	}
}

func TestSandboxToolCallResultConflictAndReplay(t *testing.T) {
	now := time.Now().UTC()
	digest := "digest"
	size := int64(4)
	row := sandboxToolCallRow{State: "succeeded", ResultSHA256: &digest, ResultBytes: &size}
	other := "different"
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "succeeded", ResultSHA256: &other, ResultBytes: &size}, now); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("changed result: %v", err)
	}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "succeeded", ResultSHA256: &digest, ResultBytes: &size}, now); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxToolCallCompletedResultWinsPendingStop(t *testing.T) {
	now := time.Now().UTC()
	row := sandboxToolCallRow{State: "cancel_requested", DeadlineAt: now.Add(time.Minute)}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "succeeded", Result: []byte(`{"content":[]}`)}, now); err != nil || row.State != "succeeded" {
		t.Fatalf("result lost: %+v %v", row, err)
	}
	stopSandboxToolCall(&row, "user", now)
	if row.State != "succeeded" {
		t.Fatal("cancel replaced completed result")
	}
}

func TestSandboxToolCallFinalizerPreservesAcceptedResult(t *testing.T) {
	now := time.Now().UTC()
	name := "memory_version"
	row := sandboxToolCallRow{State: "running", DeadlineAt: now.Add(time.Minute), Finalizer: &name, FinalizeTimeoutMS: 30000}
	if err := applySandboxToolCallReport(&row, SandboxToolCallReport{Event: "succeeded", Result: []byte(`{"content":[]}`)}, now); err != nil || row.State != "finalizing" || row.FinalizeUntil == nil {
		t.Fatalf("finalizer skipped: %+v %v", row, err)
	}
	stopSandboxToolCall(&row, "user", now)
	if row.State != "finalizing" {
		t.Fatal("cancel discarded accepted result")
	}
}

func TestSandboxToolCallClaimSQLAndBindings(t *testing.T) {
	scope := SandboxToolCallScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", CodeSessionID: "cs_1"}
	now := time.Date(2026, time.November, 13, 0, 0, 0, 0, time.UTC)
	assertMapperBuilderContract(t, mapperBuilderContract{statement: sandboxToolCallMapperLockHarnessSessionStatement, bound: buildSandboxToolCallMapperLockHarnessSession(yourbatis.DialectPostgres, scope, "session-uuid"), wantID: "SandboxToolCallMapper.LockHarnessSession", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.CodeSessionID", "sessionUUID"}, wantSQLFragments: []string{"cs.organization_uuid = $1", "cs.workspace_uuid = $2", "cs.external_id = $3", "s.uuid = $4", "s.execution_runtime = 'cloud_harness'", "s.archived_at IS NULL", "FOR SHARE OF cs"}})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxToolCallMapperStopsStatement,
		bound:     buildSandboxToolCallMapperStops(yourbatis.DialectPostgres, scope, "session", []SandboxCallAttempt{{UUID: "a", Attempt: 1}, {UUID: "b", Attempt: 2}}),
		wantID:    "SandboxToolCallMapper.Stops", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "codeSessionUUID", "scope.SandboxUUID", "watch.UUID", "watch.Attempt", "watch.UUID", "watch.Attempt"},
		wantSQLFragments:  []string{"organization_uuid = $1", "workspace_uuid = $2", "code_session_uuid = $3", "sandbox_uuid = $4", "state = 'cancel_requested'", "uuid = $5 AND attempt = $6", "OR", "uuid = $7 AND attempt = $8"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{statement: sandboxToolCallMapperClaimStatement, bound: buildSandboxToolCallMapperClaim(yourbatis.DialectPostgres, scope, "session", now, 3), wantID: "SandboxToolCallMapper.Claim", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "codeSessionUUID", "now", "limit"}, wantSQLFragments: []string{"organization_uuid = $1", "workspace_uuid = $2", "state = 'pending'", "deadline_at > $4", "ORDER BY id", "FOR UPDATE SKIP LOCKED"}})
	assertMapperBuilderContract(t, mapperBuilderContract{statement: sandboxToolCallMapperClaimDueStatement, bound: buildSandboxToolCallMapperClaimDue(yourbatis.DialectPostgres, now, now.Add(-30*time.Second), 64), wantID: "SandboxToolCallMapper.ClaimDue", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"now", "now", "now", "leaseCutoff", "leaseCutoff", "now", "limit"}, wantSQLFragments: []string{"state IN ('pending','dispatched','running','cancel_requested')", "state = 'cancel_requested' AND (lease_expires_at <= $5 OR stop_grace_until <= $6)", "ORDER BY LEAST(", "FOR UPDATE SKIP LOCKED"}})
	assertMapperBuilderContract(t, mapperBuilderContract{statement: sandboxToolCallMapperClaimDueFinalizationsStatement, bound: buildSandboxToolCallMapperClaimDueFinalizations(yourbatis.DialectPostgres, now, 64), wantID: "SandboxToolCallMapper.ClaimDueFinalizations", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"now", "limit"}, wantSQLFragments: []string{"state = 'finalizing' AND finalize_until <= $1", "FOR UPDATE SKIP LOCKED"}})
}

func TestSandboxToolCallParametersPreserveIntegerPrecision(t *testing.T) {
	row := sandboxToolCallRow{ToolName: "read", Input: []byte(`{"start_line":9007199254740992}`)}
	var result SandboxToolCall
	err := toolCallSubmissionResult(row, SandboxToolCallSubmission{Tool: "read", Input: []byte(`{"start_line":9007199254740993}`)}, &result)
	if !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("different integer inputs collided: %v", err)
	}
}

func TestSandboxToolCallPayloadBindingsAreSensitive(t *testing.T) {
	row := sandboxToolCallRow{Input: []byte(`{"command":"private"}`), Result: []byte(`{"content":[]}`), FinalizerState: []byte(`{}`), LateResult: []byte(`{}`)}
	bound := buildSandboxToolCallMapperInsert(yourbatis.DialectPostgres, row)
	assertMapperBuilderContract(t, mapperBuilderContract{statement: sandboxToolCallMapperInsertStatement, bound: bound, wantID: "SandboxToolCallMapper.Insert", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{"row.UUID", "row.OrganizationUUID", "row.WorkspaceUUID", "row.CodeSessionUUID", "row.ExternalID", "row.ThreadID", "row.WorkerEpoch", "row.SandboxUUID", "row.Attempt", "row.ToolName", "row.Input", "row.State", "row.DeadlineAt", "row.OAuthWaitStartedAt", "row.TimeoutMS", "row.LeaseExpiresAt", "row.CancelRequestedAt", "row.CancelReason", "row.StopGraceUntil", "row.Result", "row.ResultObjectKey", "row.ResultBytes", "row.ResultSHA256", "row.Finalizer", "row.FinalizerState", "row.FinalizeTimeoutMS", "row.FinalizeUntil", "row.ErrorCode", "row.LateResult", "row.CreatedAt", "row.UpdatedAt", "row.FinishedAt"}, wantSensitiveArgumentNames: []string{"row.Input", "row.Result", "row.FinalizerState", "row.LateResult"}, wantSQLFragments: []string{"INSERT INTO sandbox_tool_calls", "ON CONFLICT (code_session_uuid, thread_id, external_id) DO NOTHING"}})
}

func TestSandboxToolCallInspectActiveBindings(t *testing.T) {
	scope := SandboxToolCallScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", CodeSessionID: "code", SandboxUUID: "sandbox"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxToolCallMapperInspectActiveStatement,
		bound:     buildSandboxToolCallMapperInspectActive(yourbatis.DialectPostgres, scope, "call", 1),
		wantID:    "SandboxToolCallMapper.InspectActive", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "callUUID", "scope.SandboxUUID", "attempt", "scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.CodeSessionID", "scope.SandboxUUID"},
		wantSQLFragments:  []string{"organization_uuid = $1 AND workspace_uuid = $2 AND uuid = $3", "sandbox_uuid = $4 AND attempt = $5", "cs.external_id = $8 AND sandbox.uuid = $9", "sandbox.state = 'running'", "LEAST(deadline_at, lease_expires_at, stop_grace_until) > NOW()"},
		wantSQLAbsent:     []string{"FOR UPDATE", "FOR SHARE"},
	})
}

func TestSandboxInterruptBindings(t *testing.T) {
	scope := SandboxToolCallScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", CodeSessionID: "code", ThreadID: "root", CallID: "tool", WorkerEpoch: 7}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxToolCallMapperInterruptWorkerCallStatement, bound: buildSandboxToolCallMapperInterruptWorkerCall(yourbatis.DialectPostgres, scope, "session", 30),
		wantID: "SandboxToolCallMapper.InterruptWorkerCall", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.CodeSessionID", "scope.WorkerEpoch", "scope.WorkerEpoch", "scope.ThreadID", "scope.ThreadID", "sessionUUID", "scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.CallID", "scope.ThreadID", "scope.WorkerEpoch", "graceSeconds"},
		wantSQLFragments:  []string{"hts.worker_epoch = $5", "s.uuid = $8", "FOR SHARE OF cs", "ON CONFLICT (code_session_uuid,thread_id,external_id) DO UPDATE", "cancel_requested", "RETURNING c.uuid, c.code_session_uuid, c.sandbox_uuid, c.attempt, c.state, c.cancel_reason"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxToolCallMapperInterruptLinkedCallsStatement, bound: buildSandboxToolCallMapperInterruptLinkedCalls(yourbatis.DialectPostgres, HarnessTurnRef{OrganizationUUID: "org", WorkspaceUUID: "workspace"}, []sandboxInterruptCall{{UUID: "a", ExternalID: "x"}, {UUID: "b", ExternalID: "y"}}, 30),
		wantID: "SandboxToolCallMapper.InterruptLinkedCalls", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"ref.OrganizationUUID", "ref.WorkspaceUUID", "call.UUID", "call.ExternalID", "call.UUID", "call.ExternalID", "graceSeconds"},
		wantSQLFragments:  []string{"uuid = $3 AND external_id = $4", "uuid = $5 AND external_id = $6", "ORDER BY uuid FOR UPDATE", "RETURNING c.uuid, c.state, c.cancel_reason", "FROM locked LEFT JOIN stopped ON stopped.uuid = locked.uuid"},
	})
}
