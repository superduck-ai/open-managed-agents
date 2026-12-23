//go:build integration

package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func pendingSandboxCall(t *testing.T) (*sql.DB, *DB, SandboxToolCallScope, SandboxToolCall) {
	t.Helper()
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 91, "claim", "idle")
	work, sandbox := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_tool_claim',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, work, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state) SELECT $1,'sandbox_tool_claim',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_tool_claim','e2b','test','provider-tool-claim','running' FROM code_sessions WHERE external_id=$3`, sandbox, work, codeID)
	scope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: codeID, WorkerEpoch: 1, ThreadID: "root", CallID: "call", SandboxUUID: sandbox}
	call, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: scope, Tool: "bash", Input: []byte(`{"command":"true"}`), QueueTimeout: time.Minute, Timeout: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return database, store, scope, call
}

func lostOAuthCall(t *testing.T) (*DB, SandboxToolCallReport) {
	t.Helper()
	ctx := t.Context()
	database, store, scope, call := pendingSandboxCall(t)
	calls, err := store.ClaimSandboxToolCalls(ctx, scope, 1)
	if err != nil || len(calls) != 1 {
		t.Fatalf("claim: %v", err)
	}
	report := SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: calls[0].Attempt}
	for _, event := range []string{"started", "oauth_wait"} {
		report.Event = event
		if _, err := store.ReportSandboxToolCall(ctx, report); err != nil {
			t.Fatal(err)
		}
	}
	execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET lease_expires_at=NOW()-INTERVAL '2 minutes' WHERE uuid=$1`, call.UUID)
	changed, err := store.SweepSandboxToolCalls(ctx)
	if err != nil || len(changed) != 1 || changed[0].State != "lost" {
		t.Fatalf("sweep: %v", err)
	}
	return store, report
}

func TestSandboxToolCallLateObjectPostgres(t *testing.T) {
	ctx := t.Context()
	store, base := lostOAuthCall(t)
	size := int64(50000)
	reports := [2]SandboxToolCallReport{base, base}
	results := [2]error{}
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range reports {
		key, digest := uuid.NewString(), uuid.NewString()
		reports[i].Event = "succeeded"
		reports[i].ResultBytes = &size
		reports[i].ResultObjectKey = &key
		reports[i].ResultSHA256 = &digest
		group.Go(func() {
			<-start
			_, results[i] = store.ReportSandboxToolCall(ctx, reports[i])
		})
	}
	close(start)
	group.Wait()
	winner := 0
	if results[0] != nil {
		winner = 1
	}
	if results[winner] != nil || !errors.Is(results[1-winner], ErrToolCallConflict) {
		t.Fatalf("expected one winner: %v", results)
	}
	retry := reports[winner]
	otherKey := uuid.NewString()
	retry.ResultObjectKey = &otherKey
	if _, err := store.ReportSandboxToolCall(ctx, retry); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSandboxToolCall(ctx, base.Scope)
	var audit lateToolCallObject
	if err != nil || got.State != "lost" || got.ResultObjectKey != nil || json.Unmarshal(got.LateResult, &audit) != nil || audit.ObjectKey != *reports[winner].ResultObjectKey {
		t.Fatalf("original audit object not preserved: %v", err)
	}
}

func TestSandboxToolCallLateOAuthPostgres(t *testing.T) {
	ctx := t.Context()
	store, report := lostOAuthCall(t)
	scope := report.Scope
	report.Event = "succeeded"
	report.Result = []byte(`{"content":[]}`)
	if _, err := store.ReportSandboxToolCall(ctx, report); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetSandboxToolCall(ctx, scope)
	if err != nil || len(before.LateResult) == 0 {
		t.Fatalf("missing late result: %v", err)
	}
	report.Result = nil
	for _, event := range []string{"oauth_resume", "oauth_wait"} {
		report.Event = event
		if _, err := store.ReportSandboxToolCall(ctx, report); !errors.Is(err, ErrToolCallConflict) {
			t.Errorf("lost call accepted %s: %v", event, err)
		}
		got, err := store.GetSandboxToolCall(ctx, scope)
		if err != nil || got.State != "lost" || !bytes.Equal(before.LateResult, got.LateResult) {
			t.Fatalf("%s changed lost audit result: before=%d after=%d err=%v", event, len(before.LateResult), len(got.LateResult), err)
		}
	}
}

func TestSandboxToolCallsPostgres(t *testing.T) {
	ctx := t.Context()
	database, store, scope, call := pendingSandboxCall(t)
	codeID, sandbox := scope.CodeSessionID, scope.SandboxUUID
	foreign := scope
	foreign.WorkspaceUUID = uuid.NewString()
	if _, err := store.GetSandboxToolCall(ctx, foreign); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("foreign lookup: %v", err)
	}
	var group sync.WaitGroup
	var lock sync.Mutex
	count := 0
	for range 4 {
		group.Add(1)
		go func() {
			defer group.Done()
			calls, err := store.ClaimSandboxToolCalls(ctx, scope, 1)
			lock.Lock()
			defer lock.Unlock()
			if err != nil {
				t.Error(err)
			}
			count += len(calls)
		}()
	}
	group.Wait()
	if count != 1 {
		t.Fatalf("claimed %d times", count)
	}
	got, err := store.GetSandboxToolCall(ctx, scope)
	if err != nil || got.State != "dispatched" || got.Attempt != 1 {
		t.Fatalf("claim: %+v %v", got, err)
	}
	sandboxScope := scope
	sandboxScope.WorkerEpoch = 0
	if current, err := store.GetSandboxToolCall(ctx, sandboxScope); err != nil || current.UUID != call.UUID {
		t.Fatalf("沙箱身份读取原工具：%+v %v", current, err)
	}
	sandboxScope.SandboxUUID = uuid.NewString()
	if _, err := store.GetSandboxToolCall(ctx, sandboxScope); !errors.Is(err, ErrToolCallSandboxRetired) {
		t.Fatalf("其他沙箱读取原工具：%v", err)
	}
	if _, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 2, Event: "started"}); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("wrong attempt accepted: %v", err)
	}

	if _, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 1, Event: "reject"}); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := store.ClaimSandboxToolCalls(ctx, scope, 1)
	if err != nil || len(reclaimed) != 1 || reclaimed[0].Attempt != 2 {
		t.Fatalf("reclaim: %+v %v", reclaimed, err)
	}
	started := time.Now()
	if _, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 2, Event: "started"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSandboxToolCall(ctx, scope); err != nil || got.TimeoutMS == nil || *got.TimeoutMS != 600000 || got.DeadlineAt.Before(started.Add(10*time.Minute-time.Second)) {
		t.Fatalf("execution deadline: %+v %v", got, err)
	}
	paused, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 2, Event: "oauth_wait"})
	if err != nil || paused.OAuthWaitStartedAt == nil || paused.State != "running" {
		t.Fatalf("OAuth 等待绑定错误：%+v %v", paused, err)
	}
	loaded, err := store.GetSandboxToolCall(ctx, scope)
	if err != nil || loaded.OAuthWaitStartedAt == nil || !loaded.OAuthWaitStartedAt.Equal(*paused.OAuthWaitStartedAt) {
		t.Fatalf("OAuth 等待扫描错误：%+v %v", loaded, err)
	}
	resumed, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 2, Event: "oauth_resume"})
	if err != nil || resumed.OAuthWaitStartedAt != nil || !resumed.DeadlineAt.After(paused.DeadlineAt) {
		t.Fatalf("OAuth 等待恢复错误：%+v %v", resumed, err)
	}
	if got, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 1, Event: "reject"}); err != nil || got.State != "running" {
		t.Fatalf("late reject: %+v %v", got, err)
	}
	child := scope
	child.ThreadID = "child"
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: child, Tool: "read", Input: []byte(`{"file_path":"/tmp/a"}`), QueueTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.CancelSandboxToolCall(ctx, child); err != nil || got.State != "cancelled" {
		t.Fatalf("child cancel: %+v %v", got, err)
	}
	tombstone := scope
	tombstone.CallID = "cancel-before-submit"
	if _, err := store.CancelSandboxToolCall(ctx, tombstone); err != nil {
		t.Fatal(err)
	}
	if got, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: tombstone, Tool: "bash", Input: []byte(`{"command":"never"}`), QueueTimeout: time.Minute}); err != nil || got.State != "cancelled" {
		t.Fatalf("late submit: %+v %v", got, err)
	}
	expired := scope
	expired.CallID = "expired"
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: expired, Tool: "bash", Input: []byte(`{}`), QueueTimeout: -time.Second}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.ClaimSandboxToolCalls(ctx, scope, 1); err != nil || len(claimed) != 0 {
		t.Fatalf("expired claimed: %+v %v", claimed, err)
	}
	if _, err := store.SweepSandboxToolCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSandboxToolCall(ctx, expired); err != nil || got.State != "expired" {
		t.Fatalf("expiry: %+v %v", got, err)
	}
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET current_worker_epoch=2 WHERE external_id=$1`, codeID)
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: scope, Tool: "bash", Input: []byte(`{}`), QueueTimeout: time.Minute}); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale owner: %v", err)
	}
	scope.WorkerEpoch = 2
	database.SetMaxOpenConns(1)
	validationScope := scope
	validationScope.CallID = "single-connection-validation"
	validationCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := store.SubmitSandboxToolCall(validationCtx, SandboxToolCallSubmission{Scope: validationScope, Tool: "read", Input: []byte(`{}`), QueueTimeout: time.Minute, Validate: func(ctx context.Context) (SandboxToolCallValidation, error) {
		_, _, err := store.GetMemoryByPath(ctx, claimTestWorkspace, "missing", "/missing")
		return SandboxToolCallValidation{}, err
	}}); err != nil {
		t.Fatalf("validation escaped transaction: %v", err)
	}
	uncommitted := scope
	uncommitted.CallID = "dispatched-at-retirement"
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: uncommitted, Tool: "read", Input: []byte(`{"file_path":"/tmp/a"}`), QueueTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimSandboxToolCalls(ctx, scope, 7)
	if err != nil || !slices.ContainsFunc(claimed, func(call SandboxToolCall) bool { return call.ExternalID == uncommitted.CallID }) {
		t.Fatalf("claim before retirement: %+v %v", claimed, err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping' WHERE uuid=$1`, sandbox)
	got, err = store.GetSandboxToolCall(ctx, scope)
	if err != nil || got.State != "lost" || got.ErrorCode == nil || *got.ErrorCode != "executor_lost" {
		t.Fatalf("retirement: %+v %v", got, err)
	}
	got, err = store.GetSandboxToolCall(ctx, uncommitted)
	if err != nil || got.State != "pending" || got.SandboxUUID != nil || got.LeaseExpiresAt != nil {
		t.Fatalf("uncommitted retirement: %+v %v", got, err)
	}
}

func TestSandboxToolCallClaimsDistinguishPreparingAndRetiredSandboxes(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 92, "claim", "idle")
	work, sandbox := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_tool_ready',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, work, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state) SELECT $1,'sandbox_tool_ready',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_tool_ready','e2b','test','provider-tool-ready','creating' FROM code_sessions WHERE external_id=$3`, sandbox, work, codeID)
	scope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: codeID, SandboxUUID: sandbox}
	if err := store.ValidateCodeSessionSandbox(ctx, claimTestOrganization, claimTestWorkspace, codeID, sandbox); err != nil {
		t.Fatalf("Brain sandbox credential before readiness: %v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET metadata = jsonb_set(metadata, '{config,worker_transport}', '"cloud_harness"') WHERE external_id=$1`, codeID)
	if err := store.ValidateCodeSessionSandbox(ctx, claimTestOrganization, claimTestWorkspace, codeID, sandbox); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Harness transport without matching session runtime: %v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime='cloud_harness' WHERE external_id='sesn_claim_92'`)
	if err := store.ValidateCodeSessionSandbox(ctx, claimTestOrganization, uuid.NewString(), codeID, sandbox); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign workspace received sandbox credential: %v", err)
	}
	if err := store.ValidateCodeSessionSandbox(ctx, claimTestOrganization, claimTestWorkspace, codeID, sandbox); err != nil {
		t.Fatalf("Harness sandbox credential before readiness: %v", err)
	}
	readyAt := func() *time.Time {
		var ready *time.Time
		if err := database.QueryRowContext(ctx, `SELECT tool_call_ready_at FROM environment_sandboxes WHERE uuid=$1`, sandbox).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		return ready
	}

	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='failed' WHERE uuid=$1`, sandbox)
	if err := store.ValidateCodeSessionSandbox(ctx, claimTestOrganization, claimTestWorkspace, codeID, sandbox); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed sandbox retained credential access: %v", err)
	}
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); !errors.Is(err, ErrToolCallSandboxRetired) {
		t.Fatalf("failed sandbox claim: %v", err)
	}
	if readyAt() != nil {
		t.Fatal("retired sandbox was marked ready")
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='creating' WHERE uuid=$1`, sandbox)

	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); !errors.Is(err, ErrToolCallSandboxPreparing) {
		t.Fatalf("preparing claim: %v", err)
	}
	first := readyAt()
	if first == nil {
		t.Fatal("preparing claim did not mark readiness")
	}
	if ready, err := store.IsSandboxToolCallReady(ctx, claimTestOrganization, claimTestWorkspace, sandbox); err != nil || !ready {
		t.Fatalf("runner readiness: %v %v", ready, err)
	}
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); !errors.Is(err, ErrToolCallSandboxPreparing) {
		t.Fatalf("repeated preparing claim: %v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running' WHERE uuid=$1`, sandbox)
	if calls, err := store.ClaimSandboxToolCalls(ctx, scope, 1); err != nil || len(calls) != 0 {
		t.Fatalf("running claim: %+v %v", calls, err)
	}
	if again := readyAt(); again == nil || !again.Equal(*first) {
		t.Fatalf("readiness rewritten: first=%v again=%v", first, again)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_work SET state='queued' WHERE uuid=$1`, work)
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); !errors.Is(err, ErrToolCallSandboxPreparing) {
		t.Fatalf("running sandbox with inactive work: %v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_work SET state='active' WHERE uuid=$1`, work)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping' WHERE uuid=$1`, sandbox)
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); !errors.Is(err, ErrToolCallSandboxRetired) {
		t.Fatalf("retired claim: %v", err)
	}
}

func TestSandboxToolCallMaintenanceSplitsWorkAcrossInstances(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 93, "claim", "idle")
	scope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: codeID, WorkerEpoch: 1, ThreadID: "root"}
	const expired = 150
	for index := range expired {
		call := scope
		call.CallID = "expired-" + strconv.Itoa(index)
		if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: call, Tool: "bash", Input: []byte(`{}`), QueueTimeout: -time.Second}); err != nil {
			t.Fatal(err)
		}
	}
	finalizing := scope
	finalizing.CallID = "finalizing"
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: finalizing, Tool: "write", Input: []byte(`{}`), QueueTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET state='finalizing', finalizer='memory_version', finalize_until=NOW() - INTERVAL '1 second' WHERE external_id='finalizing'`)

	var group sync.WaitGroup
	var lock sync.Mutex
	swept := map[string]int{}
	finalized := 0
	for range 3 {
		group.Add(1)
		go func() {
			defer group.Done()
			changes, err := store.SweepSandboxToolCalls(ctx)
			calls, finalizeErr := store.ClaimDueSandboxToolCallFinalizations(ctx)
			lock.Lock()
			defer lock.Unlock()
			if err != nil || finalizeErr != nil {
				t.Error(err, finalizeErr)
			}
			for _, change := range changes {
				swept[change.ExternalID]++
			}
			finalized += len(calls)
		}()
	}
	group.Wait()
	if len(swept) != expired {
		t.Fatalf("swept %d distinct calls, want %d", len(swept), expired)
	}
	for id, count := range swept {
		if count != 1 {
			t.Fatalf("call %s swept %d times", id, count)
		}
	}
	if finalized != 1 {
		t.Fatalf("finalization claimed %d times", finalized)
	}
	var pending, extended int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE state <> 'expired' AND external_id LIKE 'expired-%'), count(*) FILTER (WHERE external_id = 'finalizing' AND finalize_until > NOW() + INTERVAL '30 seconds') FROM sandbox_tool_calls`).Scan(&pending, &extended); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || extended != 1 {
		t.Fatalf("unexpired=%d finalize lease extended=%d", pending, extended)
	}
}

func TestSandboxToolCallReclaimAfterInspectPostgres(t *testing.T) {
	ctx := t.Context()
	_, store, scope, call := pendingSandboxCall(t)
	claim := func() int {
		t.Helper()
		calls, err := store.ClaimSandboxToolCalls(ctx, scope, 1)
		if err != nil || len(calls) != 1 {
			t.Fatalf("claim: %v", err)
		}
		return calls[0].Attempt
	}
	report := SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: claim(), Event: "inspect"}
	if _, err := store.ReportSandboxToolCall(ctx, report); err != nil {
		t.Fatal(err)
	}
	report.Event = "reject"
	if _, err := store.ReportSandboxToolCall(ctx, report); err != nil {
		t.Fatal(err)
	}
	if claim() == report.Attempt {
		t.Fatal("attempt unchanged after reclaim")
	}
	report.Event = "succeeded"
	if _, err := store.ReportSandboxToolCall(ctx, report); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("stale result after successful inspection: %v", err)
	}
}

func TestSandboxToolCallInspectPostgres(t *testing.T) {
	ctx := t.Context()
	database, store, scope, call := pendingSandboxCall(t)
	calls, err := store.ClaimSandboxToolCalls(ctx, scope, 1)
	if err != nil || len(calls) != 1 {
		t.Fatalf("claim: %v", err)
	}
	report := SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: calls[0].Attempt + 1, Event: "inspect"}
	if _, err := store.ReportSandboxToolCall(ctx, report); !errors.Is(err, ErrToolCallConflict) {
		t.Fatalf("stale attempt: %v", err)
	}
	report.Attempt--
	version := func() string {
		t.Helper()
		var xmin string
		if err := database.QueryRowContext(ctx, "SELECT xmin::text FROM sandbox_tool_calls WHERE uuid=$1", call.UUID).Scan(&xmin); err != nil {
			t.Fatal(err)
		}
		return xmin
	}
	before := version()
	got, err := store.ReportSandboxToolCall(ctx, report)
	if err != nil || got.State != "dispatched" || version() != before {
		t.Fatalf("inspection must preserve dispatched row: state=%s err=%v", got.State, err)
	}
	execClaimTest(t, ctx, database, "UPDATE sandbox_tool_calls SET deadline_at=NOW()-INTERVAL '1 second' WHERE uuid=$1", call.UUID)
	got, err = store.ReportSandboxToolCall(ctx, report)
	if err != nil || got.State != "expired" {
		t.Fatalf("expired inspection: state=%s err=%v", got.State, err)
	}
	got, err = store.GetSandboxToolCall(ctx, scope)
	if err != nil || got.State != "expired" {
		t.Fatalf("expiry was not persisted: state=%s err=%v", got.State, err)
	}
}

func TestSandboxToolCallCancellationPollPostgres(t *testing.T) {
	ctx := t.Context()
	_, store, scope, call := pendingSandboxCall(t)
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 1, Event: "started"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelSandboxToolCall(ctx, scope); err != nil {
		t.Fatal(err)
	}
	next := scope
	next.CallID = "next"
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: next, Tool: "bash", Input: []byte(`{}`), QueueTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	watch := SandboxCallAttempt{UUID: call.UUID, Attempt: 1}
	stale := SandboxCallAttempt{UUID: call.UUID, Attempt: 2}
	for _, watches := range [][]SandboxCallAttempt{nil, {stale}} {
		if batch, err := store.PollSandboxToolCalls(ctx, scope, 0, watches); err != nil || len(batch.Stops) != 0 || len(batch.Calls) != 0 {
			t.Fatalf("unexpected poll %+v %v", batch, err)
		}
	}
	for _, limit := range []int{0, 1} {
		batch, err := store.PollSandboxToolCalls(ctx, scope, limit, []SandboxCallAttempt{stale, watch})
		if err != nil || len(batch.Calls) != limit || len(batch.Stops) != 1 || batch.Stops[0] != (SandboxCallStop{SandboxCallAttempt: watch, Reason: "user"}) {
			t.Fatalf("poll %+v %v", batch, err)
		}
	}
}

func TestSandboxInterruptRunningPostgres(t *testing.T) {
	ctx := t.Context()
	_, store, scope, call := pendingSandboxCall(t)
	code, found, err := store.GetScopedCodeSession(ctx, scope.OrganizationUUID, scope.WorkspaceUUID, scope.CodeSessionID)
	if err != nil || !found {
		t.Fatalf("code session found=%t err=%v", found, err)
	}
	if _, err := store.ClaimSandboxToolCalls(ctx, scope, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReportSandboxToolCall(ctx, SandboxToolCallReport{Scope: scope, CallUUID: call.UUID, Attempt: 1, Event: "started"}); err != nil {
		t.Fatal(err)
	}
	mapper := NewSandboxToolCallMapper(store.mapperDB)
	ref := HarnessTurnRef{OrganizationUUID: scope.OrganizationUUID, WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: code.SessionUUID}
	var interrupt harnessInterrupt
	batch := []harnessToolRow{{UUID: scope.CallID, SandboxCallUUID: &call.UUID}}
	if err := interrupt.stopHarnessSandboxBatch(ctx, mapper, ref, batch, sandboxInterruptCall{}); err != nil {
		t.Fatal(err)
	}
	want := SandboxCancellation{CodeSessionUUID: code.UUID, SandboxUUID: scope.SandboxUUID, SandboxCallStop: SandboxCallStop{SandboxCallAttempt: SandboxCallAttempt{UUID: call.UUID, Attempt: 1}, Reason: "user"}}
	if len(interrupt.cancellations) != 1 || interrupt.cancellations[0] != want {
		t.Fatalf("linked cancellations %+v", interrupt.cancellations)
	}
	row, found, err := mapper.InterruptWorkerCall(ctx, scope, code.SessionUUID, 30)
	if err != nil || !found {
		t.Fatalf("worker interrupt found=%t err=%v", found, err)
	}
	var worker harnessInterrupt
	worker.recordCancellation(row)
	if len(worker.cancellations) != 1 || worker.cancellations[0] != want {
		t.Fatalf("worker cancellations %+v", worker.cancellations)
	}
}
