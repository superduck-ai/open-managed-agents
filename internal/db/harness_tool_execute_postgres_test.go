//go:build integration

package db

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessToolExecuteOutboxRunningBatchAndReplayPostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	callA := harness.ToolCall{ID: "toolu_par_a", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}
	callB := harness.ToolCall{ID: "toolu_par_b", Name: "Grep", Arguments: `{"pattern":"b"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Run both", Message: harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				ToolCallAssistantBlock(callA), harness.ToolCallAssistantBlock(callB)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{callA, callB}},
	}); err != nil {
		t.Fatal(err)
	}

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 2 {
		t.Fatalf("dispatchable = (%+v, %v), want 2", dispatchable, err)
	}
	for _, item := range dispatchable {
		if item.Pool != sessioncontract.HarnessToolPoolSandbox || item.DispatchState != HarnessToolDispatchQueued {
			t.Fatalf("unexpected execution item: %+v", item)
		}
		if err := store.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt); err != nil {
			t.Fatal(err)
		}
	}
	if remaining, err := store.ListDispatchableHarnessToolExecutions(ctx, 16); err != nil || len(remaining) != 0 {
		t.Fatalf("published items remained dispatchable: (%+v, %v)", remaining, err)
	}

	inspection, err := store.InspectHarnessToolExecution(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt)
	if err != nil || inspection.Status != HarnessToolExecutionReady {
		t.Fatalf("inspection = (%+v, %v), want ready", inspection, err)
	}
	submission := SandboxToolCallSubmission{
		Scope: SandboxToolCallScope{
			OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
			CodeSessionID: initial.CodeSession.ExternalID, ThreadID: "root",
			CallID: dispatchable[0].ToolUUID,
		},
		Tool: "read", Input: json.RawMessage(`{"file_path":"/tmp/a"}`),
		QueueTimeout: time.Minute, Timeout: time.Minute,
	}
	dispatch, err := store.DispatchHarnessSandboxToolCall(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt, submission)
	if err != nil || dispatch.Status != HarnessToolExecutionReady || dispatch.Call.UUID == "" {
		t.Fatalf("dispatch = (%+v, %v), want ready", dispatch, err)
	}
	sandboxCall := dispatch.Call
	duplicateDispatch, err := store.DispatchHarnessSandboxToolCall(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt, submission)
	if err != nil || duplicateDispatch.Status != HarnessToolExecutionIgnored {
		t.Fatalf("duplicate dispatch = (%+v, %v), want ignored", duplicateDispatch, err)
	}
	duplicate, err := store.InspectHarnessToolExecution(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt)
	if err != nil || duplicate.Status != HarnessToolExecutionIgnored {
		t.Fatalf("duplicate inspection = (%+v, %v), want ignored", duplicate, err)
	}

	execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET state = 'succeeded', finished_at = NOW() - INTERVAL '5 seconds' WHERE uuid = $1`, sandboxCall.UUID)
	replayEvents, err := store.ListUnsettledHarnessSandboxToolEvents(ctx, 16)
	if err != nil || len(replayEvents) != 1 || replayEvents[0].CallUUID != sandboxCall.UUID || replayEvents[0].ToolUUID != dispatchable[0].ToolUUID {
		t.Fatalf("replay events = (%+v, %v)", replayEvents, err)
	}

	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "short-wait-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	msgID, ready, err := store.HarnessToolBatchReady(ctx, ref, claim.Task.UUID)
	if err != nil || ready || msgID == "" {
		t.Fatalf("batch ready before completion = (%q, %t, %v)", msgID, ready, err)
	}

	firstSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, dispatchable[1].ToolUUID, sessioncontract.HarnessToolResult{Text: "b"}, nil)
	if err != nil || firstSettlement.Status != HarnessToolEventSettled || firstSettlement.BatchReady || firstSettlement.Wake != nil {
		t.Fatalf("first running settlement = (%+v, %v)", firstSettlement, err)
	}
	if _, ready, err := store.HarnessToolBatchReady(ctx, ref, claim.Task.UUID); err != nil || ready {
		t.Fatalf("batch unexpectedly ready after 1/2 tools: ready=%t err=%v", ready, err)
	}

	secondSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, dispatchable[0].ToolUUID, sessioncontract.HarnessToolResult{Text: "a"}, nil)
	if err != nil || secondSettlement.Status != HarnessToolEventSettled || !secondSettlement.BatchReady || secondSettlement.Wake != nil || secondSettlement.MessageID == "" {
		t.Fatalf("second running settlement = (%+v, %v), want BatchReady without Resume wake", secondSettlement, err)
	}
	if _, ready, err := store.HarnessToolBatchReady(ctx, ref, claim.Task.UUID); err != nil || !ready {
		t.Fatalf("batch not ready after 2/2 tools: ready=%t err=%v", ready, err)
	}
	nextTask, state, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || state != "pending" || nextTask.Kind != HarnessModelTask || nextTask.UUID == claim.Task.UUID {
		t.Fatalf("next task after short-wait fan-in = (%+v, %q, %v), want pending model", nextTask, state, err)
	}
	if err := store.ParkHarnessTool(ctx, claim.Lease, claim.Task.ToolUUID); err == nil {
		t.Fatal("stale tool lease parked already-advanced batch")
	}
}

func TestHarnessToolExecuteInterruptCancelsQueuedToolPostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_int", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 10"}`)})

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", dispatchable, err)
	}
	now := time.Now().UTC()
	interrupt := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_int_exec", EventType: "user.interrupt",
		Payload: json.RawMessage(`{"type":"user.interrupt"}`), CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	inspection, err := store.InspectHarnessToolExecution(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt)
	if err != nil || inspection.Status != HarnessToolExecutionIgnored {
		t.Fatalf("interrupted tool execution inspection = (%+v, %v), want ignored", inspection, err)
	}
	dispatch, err := store.DispatchHarnessSandboxToolCall(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt, SandboxToolCallSubmission{
		Scope: SandboxToolCallScope{
			OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
			CodeSessionID: initial.CodeSession.ExternalID, ThreadID: "root",
			CallID: dispatchable[0].ToolUUID,
		},
		Tool: "bash", Input: json.RawMessage(`{"command":"sleep 10"}`),
		QueueTimeout: time.Minute, Timeout: time.Minute,
	})
	if err != nil || dispatch.Status != HarnessToolExecutionIgnored {
		t.Fatalf("interrupted dispatch = (%+v, %v), want ignored", dispatch, err)
	}
	var activeCount int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandbox_tool_calls WHERE external_id = $1 AND state <> 'cancelled'`, dispatchable[0].ToolUUID).Scan(&activeCount); err != nil || activeCount != 0 {
		t.Fatalf("interrupted dispatch left active sandbox_tool_calls: count=%d err=%v", activeCount, err)
	}
	if remaining, err := store.ListDispatchableHarnessToolExecutions(ctx, 16); err != nil || len(remaining) != 0 {
		t.Fatalf("interrupted tool remained dispatchable: (%+v, %v)", remaining, err)
	}
}

func TestDispatchHarnessSandboxToolCallSurvivesWorkerEpochRotationPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_epoch", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 1"}`)})

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", dispatchable, err)
	}
	beforeEpoch := dispatchable[0].WorkerEpoch
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "tool-wait-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Lease.Epoch <= beforeEpoch {
		t.Fatalf("expected worker epoch to advance: before=%d after=%d", beforeEpoch, claim.Lease.Epoch)
	}
	if err := store.ParkHarnessTool(ctx, claim.Lease, claim.Task.ToolUUID); err != nil {
		t.Fatal(err)
	}

	dispatch, err := store.DispatchHarnessSandboxToolCall(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt, SandboxToolCallSubmission{
		Scope: SandboxToolCallScope{
			OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
			CodeSessionID: initial.CodeSession.ExternalID, ThreadID: "root",
			CallID: dispatchable[0].ToolUUID, WorkerEpoch: beforeEpoch,
		},
		Tool: "bash", Input: json.RawMessage(`{"command":"sleep 1"}`),
		QueueTimeout: time.Minute, Timeout: time.Minute,
	})
	if err != nil || dispatch.Status != HarnessToolExecutionReady {
		t.Fatalf("dispatch after epoch rotation = (%+v, %v), want ready", dispatch, err)
	}
	if dispatch.Call.WorkerEpoch != claim.Lease.Epoch {
		t.Fatalf("dispatched worker_epoch = %d, want live epoch %d", dispatch.Call.WorkerEpoch, claim.Lease.Epoch)
	}
	if inspection, err := store.InspectHarnessToolExecution(ctx, dispatchable[0].Turn, dispatchable[0].ToolUUID, dispatchable[0].DispatchAttempt); err != nil || inspection.Status != HarnessToolExecutionIgnored {
		t.Fatalf("post-dispatch inspection = (%+v, %v), want ignored", inspection, err)
	}
}

func TestHarnessToolFrontierBarriersPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	calls := []harness.ToolCall{
		{ID: "toolu_f_r1", Name: "Read", Arguments: `{"file_path":"/tmp/1"}`},
		{ID: "toolu_f_r2", Name: "Grep", Arguments: `{"pattern":"x"}`},
		{ID: "toolu_f_w1", Name: "Write", Arguments: `{"file_path":"/tmp/2","content":"hi"}`},
		{ID: "toolu_f_r3", Name: "Glob", Arguments: `{"pattern":"*"}`},
		{ID: "toolu_f_b1", Name: "Bash", Arguments: `{"command":"echo done"}`},
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Run wave", Message: toolCallAssistantMessage(calls...),
		Pending: harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}

	wave1, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(wave1) != 2 || wave1[0].CallID != "toolu_f_r1" || wave1[1].CallID != "toolu_f_r2" {
		t.Fatalf("wave1 dispatchable = (%+v, %v), want [r1, r2]", wave1, err)
	}
	for _, item := range wave1 {
		if err := store.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt); err != nil {
			t.Fatal(err)
		}
	}

	s1, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, wave1[0].ToolUUID, sessioncontract.HarnessToolResult{Text: "r1"}, nil)
	if err != nil || s1.Status != HarnessToolEventSettled || s1.PromotedExecutions != 0 {
		t.Fatalf("settle r1 = (%+v, %v), want 0 promotions while r2 in flight", s1, err)
	}
	s2, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, wave1[1].ToolUUID, sessioncontract.HarnessToolResult{Text: "r2"}, nil)
	if err != nil || s2.Status != HarnessToolEventSettled || s2.PromotedExecutions != 1 {
		t.Fatalf("settle r2 = (%+v, %v), want 1 promotion for write barrier", s2, err)
	}

	wave2, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(wave2) != 1 || wave2[0].CallID != "toolu_f_w1" {
		t.Fatalf("wave2 dispatchable = (%+v, %v), want [w1]", wave2, err)
	}
	if err := store.MarkHarnessToolExecutionPublished(ctx, wave2[0].Turn, wave2[0].ToolUUID, wave2[0].DispatchAttempt); err != nil {
		t.Fatal(err)
	}

	s3, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, wave2[0].ToolUUID, sessioncontract.HarnessToolResult{Text: "write failed", Failed: true}, nil)
	if err != nil || s3.Status != HarnessToolEventSettled || s3.PromotedExecutions != 1 {
		t.Fatalf("settle failed w1 = (%+v, %v), want 1 promotion for r3", s3, err)
	}

	wave3, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(wave3) != 1 || wave3[0].CallID != "toolu_f_r3" {
		t.Fatalf("wave3 dispatchable = (%+v, %v), want [r3]", wave3, err)
	}
	if err := store.MarkHarnessToolExecutionPublished(ctx, wave3[0].Turn, wave3[0].ToolUUID, wave3[0].DispatchAttempt); err != nil {
		t.Fatal(err)
	}

	s4, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, wave3[0].ToolUUID, sessioncontract.HarnessToolResult{Text: "r3"}, nil)
	if err != nil || s4.Status != HarnessToolEventSettled || s4.PromotedExecutions != 1 {
		t.Fatalf("settle r3 = (%+v, %v), want 1 promotion for b1", s4, err)
	}

	wave4, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(wave4) != 1 || wave4[0].CallID != "toolu_f_b1" {
		t.Fatalf("wave4 dispatchable = (%+v, %v), want [b1]", wave4, err)
	}
	if err := store.MarkHarnessToolExecutionPublished(ctx, wave4[0].Turn, wave4[0].ToolUUID, wave4[0].DispatchAttempt); err != nil {
		t.Fatal(err)
	}

	s5, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, wave4[0].ToolUUID, sessioncontract.HarnessToolResult{Text: "done"}, nil)
	if err != nil || s5.Status != HarnessToolEventSettled || s5.PromotedExecutions != 0 {
		t.Fatalf("settle b1 = (%+v, %v), want settled", s5, err)
	}
	nextTask, state, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || state != "pending" || nextTask.Kind != HarnessModelTask {
		t.Fatalf("next task after final wave = (%+v, %q, %v), want pending model", nextTask, state, err)
	}
}

type ToolExecutionFixture struct {
	Store     *DB
	Item      HarnessToolExecution
	Scope     SandboxToolCallScope
	SessionID string
	Expire    func(string)
}

func NewToolExecutionFixture(t *testing.T, tool string) ToolExecutionFixture {
	t.Helper()
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	input := HarnessTool{CallID: "toolu_trace", Name: "Write", Arguments: json.RawMessage(`{"file_path":"trace","content":"one"}`)}
	if tool == "bash" {
		input.Name = "Bash"
		input.Arguments = json.RawMessage(`{"command":"true"}`)
	}
	completeHarnessControlModel(t, store, initial, input)
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != 1 {
		t.Fatalf("dispatchable count %d: %v", len(items), err)
	}
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "trace", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
		t.Fatal(err)
	}
	sandbox := uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,code_session_uuid,provider,template,provider_sandbox_id,state) SELECT $1,'sandbox_trace',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,uuid,'e2b','test','trace-provider','running' FROM code_sessions WHERE uuid=$2`, sandbox, initial.CodeSession.UUID)
	return ToolExecutionFixture{Store: store, Item: items[0], SessionID: harnessControlSessionID,
		Scope: SandboxToolCallScope{OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: initial.CodeSession.ExternalID, WorkerEpoch: claim.Lease.Epoch, ThreadID: items[0].SandboxThreadID(), CallID: items[0].ToolUUID, SandboxUUID: sandbox},
		Expire: func(call string) {
			execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET lease_expires_at=NOW()-INTERVAL '2 minutes' WHERE uuid=$1`, call)
		}}
}
