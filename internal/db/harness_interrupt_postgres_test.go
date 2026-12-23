//go:build integration

package db

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func harnessControlMatches(got, want HarnessControlSignal) bool {
	return got.Action == want.Action &&
		got.Reason == want.Reason &&
		got.SessionUUID == want.SessionUUID &&
		got.ThreadUUID == want.ThreadUUID &&
		got.TurnUUID == want.TurnUUID &&
		got.RootTurnUUID == want.RootTurnUUID
}

func TestHarnessModelReleasedPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	claim := func(delivery HarnessTurnDelivery) HarnessTurnClaim {
		c, err := store.ClaimHarnessTurn(ctx, ref, delivery, "owner", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	owner := claim(HarnessTurnDelivery{})
	check := func(c HarnessTurnClaim, want bool) {
		t.Helper()
		got, err := store.HarnessModelReleased(ctx, c.Lease, c.Task)
		if err != nil || got != want {
			t.Fatalf("released=%v, want %v, err=%v", got, want, err)
		}
	}
	check(owner, false)
	if err := store.ReleaseHarnessTurn(ctx, owner.Lease); err != nil {
		t.Fatal(err)
	}
	changed := owner
	changed.Task.UUID = uuid.NewString()
	check(changed, false)
	changed = owner
	changed.Lease.Ref.UUID = uuid.NewString()
	check(changed, false)
	check(owner, true)
	delivery, err := recoveryTestDelivery(ctx, store, ref)
	if err != nil {
		t.Fatal(err)
	}
	next := claim(delivery)
	if err := store.ReleaseHarnessTurn(ctx, next.Lease); err != nil {
		t.Fatal(err)
	}
	check(owner, false)
	check(next, true)
}

func TestHarnessClaimConflictPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	until := time.Now().Add(time.Minute)
	owner, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "owner", until)
	if err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_thread_leases SET expires_at=NOW()+interval '30 seconds' WHERE session_uuid=$1 AND thread_uuid=$2`, ref.SessionUUID, owner.Lease.Ref.ThreadUUID)
	check := func(reason string) {
		t.Helper()
		_, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "other", until)
		var conflict *HarnessClaimConflict
		if !errors.Is(err, ErrWorkerEpochMismatch) || !errors.As(err, &conflict) || conflict.Reason != reason || conflict.RemainingLease <= 15*time.Second || conflict.RemainingLease > time.Minute {
			t.Fatalf("unexpected claim conflict %#v: %v", conflict, err)
		}
	}
	check("model_lease_held")
	execClaimTest(t, ctx, database, "UPDATE harness_thread_leases SET expires_at = NULL WHERE session_uuid = $1 AND thread_uuid = $2", ref.SessionUUID, owner.Lease.Ref.ThreadUUID)
	if _, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "other", until); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("expected conflict on redis-style held lease: %v", err)
	}
	execClaimTest(t, ctx, database, "UPDATE harness_thread_state SET execution_state = 'pending' WHERE session_uuid = $1 AND thread_uuid = $2", ref.SessionUUID, owner.Lease.Ref.ThreadUUID)
	row, found, err := NewCloudHarnessMapper(store.mapperDB).LockCurrentTurn(ctx, owner.Lease.Ref)
	if err != nil || !found || row.TurnLeaseMS != 0 || row.ModelLeaseMS != 0 {
		t.Fatalf("unexpected pending lease %+v %v", row, err)
	}
}

func TestHarnessInterruptFirstQueuedInputPostgres(t *testing.T) {
	ctx, _, store, first := newHarnessControlInput(t)
	second := appendHarnessTestInput(t, store, first.SessionUUID, harnessControlSessionID, "sevt_harness_queued_second")
	until := time.Now().Add(time.Minute)
	var conflict *HarnessClaimConflict
	if _, err := store.ClaimHarnessTurn(ctx, second, HarnessTurnDelivery{}, "second-hash", until); !errors.Is(err, ErrWorkerEpochMismatch) || !errors.As(err, &conflict) || conflict.Reason != "turn_queued" || conflict.RemainingLease != 0 {
		t.Fatalf("later input bypassed the queue: %v", err)
	}
	interrupt := newHarnessInterruptTestEvent(nil)
	changes, err := store.AppendSessionUserEvents(ctx, first.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireInterruptEndTurn(t, changes.Events, "session.status_idle", "")
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", "sthr_harness")
	requireSessionStatusOrder(t, changes.Events, "session.status_idle", "session.status_running")
	session, found, err := store.GetSessionByUUID(ctx, first.WorkspaceUUID, first.SessionUUID)
	if err != nil || !found || session.Status != "running" {
		t.Fatalf("session status with queued second turn = %q, found=%t, err=%v", session.Status, found, err)
	}
	if turn, found, err := store.FindHarnessTurn(ctx, first); err != nil || found {
		t.Fatalf("first queued turn was not removed on interrupt: %+v, %t, %v", turn, found, err)
	}
	if _, err := store.HarnessTurnState(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("queued cancellation created a turn: %v", err)
	}
	if _, err := store.ClaimHarnessTurn(ctx, second, HarnessTurnDelivery{}, "second-hash", until); err != nil {
		t.Fatalf("second input could not run after interrupt: %v", err)
	}
	if _, err := store.ClaimHarnessTurn(ctx, first, HarnessTurnDelivery{}, "stale-hash", until); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale delivery was not recognized after the next claim: %v", err)
	}
}

func TestHarnessInterruptSubagentResumesParentPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	child := startInterruptTestSubagent(t, store, parent)
	if child.Subagent == nil {
		t.Fatal("subagent checkpoint has no thread")
	}
	if child.ParentTurnUUID != ref.UUID || child.RootTurnUUID() != ref.UUID {
		t.Fatalf("child claim root_turn_uuid = %q/%q, want %q", child.ParentTurnUUID, child.RootTurnUUID(), ref.UUID)
	}
	startID := maevents.HarnessModelRequestID(child.CodeSession.ExternalID, child.Lease.Ref.UUID, child.Lease.Epoch)
	now := time.Now().UTC()
	start := SessionEvent{UUID: uuid.NewString(), ExternalID: startID, EventType: "span.model_request_start",
		CreatedAt: now, ProcessedAt: now, ThreadExternalID: &child.Subagent.ExternalID, Payload: json.RawMessage(`{"model":"model"}`)}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	event := newHarnessInterruptTestEvent(&child.Subagent.ExternalID)
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantChildSignal := HarnessControlSignal{
		Action:      HarnessControlActionCancel,
		Reason:      HarnessControlReasonUserInterrupt,
		SessionUUID: ref.SessionUUID,
		ThreadUUID:  child.Subagent.UUID,
		TurnUUID:    child.Lease.Ref.UUID,
	}
	if len(changes.HarnessControlSignals) != 1 || !harnessControlMatches(changes.HarnessControlSignals[0], wantChildSignal) {
		t.Fatalf("child interrupt control signals = %+v, want [%+v]", changes.HarnessControlSignals, wantChildSignal)
	}
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", child.Subagent.ExternalID)
	requireInterruptedToolResult(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, "delegate", ""))
	requireNoThreadMessageReport(t, changes.Events)
	if !slices.Contains(changes.SettledInputEventIDs, event.ExternalID) || !slices.ContainsFunc(changes.Events, func(event SessionEvent) bool {
		return event.ExternalID == startID+"_end" && event.ThreadExternalID != nil && *event.ThreadExternalID == child.Subagent.ExternalID
	}) {
		t.Fatalf("interruption did not settle the child request: %+v", changes)
	}
	if err := store.RenewHarnessTurn(ctx, child.Lease, time.Now().Add(time.Minute)); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("old child worker could renew after stop: %v", err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{Message: harness.TextAssistantMessage("late")}); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("old child worker could commit after stop: %v", err)
	}
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessInterrupted {
		t.Fatalf("interrupted child state = %q, %v", state, err)
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(&child.Subagent.ExternalID)}, nil, nil, nil); err != nil {
		t.Fatalf("repeated child stop should be a no-op: %v", err)
	}
	next := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if next.Subagent != nil || next.Task.ToolUUID != child.Lease.Ref.UUID {
		t.Fatalf("child stop did not wake parent continuation: %+v", next)
	}
	tool, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, next.Task.ToolUUID)
	if err != nil || !found || !tool.Failed || tool.Result == nil {
		t.Fatalf("parent has no cancelled tool outcome: %+v, %t, %v", tool, found, err)
	}
}

func TestHarnessInterruptRequiresActionSubagentDoesNotResumeParentPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	child := startInterruptTestSubagent(t, store, parent)
	if child.Subagent == nil {
		t.Fatal("subagent checkpoint has no thread")
	}
	now := time.Now().UTC()
	toolUseID := maevents.ToolUseEventID(child.CodeSession.ExternalID, "child-ask-read", child.Subagent.ExternalID)
	asked := SessionEvent{
		UUID:             uuid.NewString(),
		ExternalID:       toolUseID,
		EventType:        "agent.tool_use",
		CreatedAt:        now,
		ProcessedAt:      now,
		ThreadExternalID: &child.Subagent.ExternalID,
		Payload:          json.RawMessage(`{"name":"read","input":{"file_path":"/tmp/ask.txt"},"evaluated_permission":"ask"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, []SessionEvent{asked}, &HarnessModelCompletion{
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "child-ask-read",
				Name: "Read", Arguments: `{"file_path":"/tmp/ask.txt"}`,
			})}),

		Pending: harness.ApprovalWork{Calls: []harness.ToolCall{{ID: "child-ask-read", Name: "Read", Arguments: `{"file_path":"/tmp/ask.txt"}`}}},
	}); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessWaitingChoice {
		t.Fatalf("child state = %q, %v, want %q", state, err, HarnessWaitingChoice)
	}
	event := newHarnessInterruptTestEvent(&child.Subagent.ExternalID)
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", child.Subagent.ExternalID)
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", "sthr_harness")
	requireInterruptEndTurn(t, changes.Events, "session.status_idle", "")
	requireInterruptedToolResult(t, changes.Events, child.Subagent.ExternalID, toolUseID)
	requireInterruptedToolResult(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, "delegate", ""))
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessInterrupted {
		t.Fatalf("child state after interrupt = %q, %v", state, err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessInterrupted {
		t.Fatalf("parent state after requires_action child interrupt = %q, %v, want %q", state, err, HarnessInterrupted)
	}
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
		t.Fatalf("requires_action child interrupt must not wake parent resume: %+v, %v", due, err)
	}
}

func TestHarnessSessionStopCancelsChildSandboxToolPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	child := startInterruptTestSubagent(t, store, parent)
	if child.Subagent == nil {
		t.Fatal("subagent checkpoint has no thread")
	}
	completeHarnessControlModel(t, store, child, HarnessTool{CallID: "child-read", Name: "Read", Arguments: json.RawMessage(`{}`)})
	activeTool := claimHarnessSubagentTask(t, store, child.Lease.Ref, HarnessToolTask)
	scope := SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: activeTool.CodeSession.ExternalID,
		ThreadID: child.Subagent.ExternalID, CallID: activeTool.Task.ToolUUID, WorkerEpoch: activeTool.Lease.Epoch,
	}
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{
		Scope: scope, Tool: "read", Input: []byte(`{}`), QueueTimeout: time.Minute, Timeout: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ParkHarnessTool(ctx, activeTool.Lease, activeTool.Task.ToolUUID); err != nil {
		t.Fatal(err)
	}
	event := newHarnessInterruptTestEvent(nil)
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantPrimarySignal := HarnessControlSignal{
		Action:       HarnessControlActionCancel,
		Reason:       HarnessControlReasonUserInterrupt,
		SessionUUID:  ref.SessionUUID,
		RootTurnUUID: ref.UUID,
	}
	if len(changes.HarnessControlSignals) != 1 || !harnessControlMatches(changes.HarnessControlSignals[0], wantPrimarySignal) {
		t.Fatalf("primary interrupt control signals = %+v, want [%+v]", changes.HarnessControlSignals, wantPrimarySignal)
	}
	requireInterruptEndTurn(t, changes.Events, "session.status_idle", "")
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", "sthr_harness")
	requireInterruptEndTurn(t, changes.Events, "session.thread_status_idle", child.Subagent.ExternalID)
	childToolResultIdx := requireInterruptedToolResult(t, changes.Events, child.Subagent.ExternalID, maevents.ToolUseEventID(activeTool.CodeSession.ExternalID, "child-read", child.Subagent.ExternalID))
	childIdleIdx := slices.IndexFunc(changes.Events, func(event SessionEvent) bool {
		if event.EventType != "session.thread_status_idle" {
			return false
		}
		var status sessionStatusPayload
		return json.Unmarshal(event.Payload, &status) == nil && status.SessionThreadID == child.Subagent.ExternalID
	})
	if childIdleIdx <= childToolResultIdx {
		t.Fatalf("child tool_result (%d) must precede child thread_status_idle (%d)", childToolResultIdx, childIdleIdx)
	}
	requireInterruptedToolResult(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, "delegate", ""))
	requireNoThreadMessageReport(t, changes.Events)
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != HarnessInterrupted {
		t.Fatalf("root stop should settle the whole turn: %q, %v", state, err)
	}
	sandboxTool, err := store.GetSandboxToolCall(ctx, scope)
	if err != nil || sandboxTool.State != "cancelled" {
		t.Fatalf("queued sandbox call was left runnable after stop: %+v, %v", sandboxTool, err)
	}
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
		t.Fatalf("stopped session still has a ready result input: %+v, %v", due, err)
	}
	input, err := NewSessionEventMapper(store.mapperDB).FindByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID, ref.UUID)
	if err != nil || input.ProcessedAt == nil {
		t.Fatalf("interrupted input still blocks later turns: %+v, %v", input, err)
	}
	history, err := store.HarnessConversation(parent.Lease).LoadHistoryUpTo(ctx, harness.ThreadID(ref.SessionUUID), nil, nil)
	if err != nil || len(history) != 3 {
		t.Fatalf("root history must settle the delegated tool call: %+v, %v", history, err)
	}
	if result, ok := history[2].(harness.ToolResult); !ok || !result.Failed {
		t.Fatalf("root conversation has a dangling tool call: %+v", history)
	}
}

func TestHarnessInterruptMidMultiToolBatchPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	firstCall := harness.ToolCall{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/1"}`}
	secondCall := harness.ToolCall{ID: "toolu_2", Name: "Read", Arguments: `{"file_path":"/tmp/2"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Read both",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(firstCall), harness.ToolCallAssistantBlock(secondCall)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{firstCall, secondCall}},
	}); err != nil {
		t.Fatal(err)
	}
	firstClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, firstClaim.Lease, firstClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "first-ok"}, nil); err != nil {
		t.Fatal(err)
	}
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireInterruptedToolResult(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, string(secondCall.ID), ""))
	if slices.ContainsFunc(changes.Events, func(event SessionEvent) bool {
		if event.EventType != "agent.tool_result" {
			return false
		}
		var payload struct {
			ToolUseID string `json:"tool_use_id"`
		}
		return json.Unmarshal(event.Payload, &payload) == nil && payload.ToolUseID == maevents.ToolUseEventID(parent.CodeSession.ExternalID, string(firstCall.ID), "")
	}) {
		t.Fatal("completed first tool must not receive a duplicate interrupted tool_result")
	}
	history, err := store.HarnessConversation(parent.Lease).LoadHistoryUpTo(ctx, harness.ThreadID(ref.SessionUUID), nil, nil)
	if err != nil || len(history) != 4 {
		t.Fatalf("interrupted multi-tool history = %+v, %v", history, err)
	}
	firstRes, ok1 := history[2].(harness.ToolResult)
	secondRes, ok2 := history[3].(harness.ToolResult)
	if !ok1 || !ok2 || firstRes.CallID != firstCall.ID || firstRes.Failed || firstRes.Text != "first-ok" ||
		secondRes.CallID != secondCall.ID || !secondRes.Failed {
		t.Fatalf("unexpected interrupted batch results: %+v, %+v", history[2], history[3])
	}
}

func TestHarnessInterruptToolRecoveryStatesPostgres(t *testing.T) {
	t.Run("mixed batch distinguishes completed dispatched and undispatched in history and public events", func(t *testing.T) {
		ctx, _, store, parent := newHarnessControlTurn(t)
		ref := parent.Lease.Ref
		doneCall := harness.ToolCall{ID: "toolu_done", Name: "Read", Arguments: `{"file_path":"/tmp/done"}`}
		dispatchedCall := harness.ToolCall{ID: "toolu_dispatched", Name: "Write", Arguments: `{"file_path":"/tmp/out"}`}
		queuedCall := harness.ToolCall{ID: "toolu_queued", Name: "Bash", Arguments: `{"command":"echo hi"}`}
		if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			UserText: "Run three tools",
			Message: harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				ToolCallAssistantBlock(doneCall), harness.ToolCallAssistantBlock(dispatchedCall),
				harness.ToolCallAssistantBlock(queuedCall)},
			),

			Pending: harness.ToolWork{Calls: []harness.ToolCall{doneCall, dispatchedCall, queuedCall}},
		}); err != nil {
			t.Fatal(err)
		}
		doneClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
		if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, doneClaim.Lease, doneClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "done-ok"}, nil); err != nil {
			t.Fatal(err)
		}
		dispatchedClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
		if _, err := store.DispatchHarnessSandboxToolCall(ctx, ref, dispatchedClaim.Task.UUID, 0, SandboxToolCallSubmission{
			Scope: SandboxToolCallScope{
				OrganizationUUID: ref.OrganizationUUID,
				WorkspaceUUID:    ref.WorkspaceUUID,
				CodeSessionID:    dispatchedClaim.CodeSession.ExternalID,
				ThreadID:         "root",
				CallID:           dispatchedClaim.Task.UUID,
				WorkerEpoch:      dispatchedClaim.Lease.Epoch,
			},
			Tool:         "write",
			Input:        []byte(`{"file_path":"/tmp/out"}`),
			QueueTimeout: time.Minute,
			Timeout:      time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
		changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		history, err := store.HarnessConversation(parent.Lease).LoadHistoryUpTo(ctx, harness.ThreadID(ref.SessionUUID), nil, nil)
		if err != nil || len(history) != 5 {
			t.Fatalf("interrupted mixed batch history = %+v, %v", history, err)
		}
		doneRes, ok1 := history[2].(harness.ToolResult)
		dispatchedRes, ok2 := history[3].(harness.ToolResult)
		queuedRes, ok3 := history[4].(harness.ToolResult)
		if !ok1 || !ok2 || !ok3 {
			t.Fatalf("unexpected history types: %T %T %T", history[2], history[3], history[4])
		}
		if doneRes.Failed || doneRes.Text != "done-ok" {
			t.Fatalf("completed tool result = %+v, want done-ok", doneRes)
		}
		if !dispatchedRes.Failed || !strings.Contains(dispatchedRes.Text, "TOOL_OUTCOME_UNKNOWN") || strings.Contains(dispatchedRes.Text, "Please retry.") {
			t.Fatalf("dispatched tool history result = %q, want TOOL_OUTCOME_UNKNOWN without blind retry", dispatchedRes.Text)
		}
		if !queuedRes.Failed || !strings.Contains(queuedRes.Text, "ABORTED_BEFORE_DISPATCH") || strings.Contains(queuedRes.Text, "Please retry.") {
			t.Fatalf("undispatched tool history result = %q, want ABORTED_BEFORE_DISPATCH", queuedRes.Text)
		}
		requireInterruptedToolResultContaining(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, string(dispatchedCall.ID), ""), harnessInterruptedToolPublicText)
		requireInterruptedToolResultContaining(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, string(queuedCall.ID), ""), harnessInterruptedToolPublicText)
	})

	t.Run("active subagent interrupt reports TOOL_OUTCOME_UNKNOWN to parent", func(t *testing.T) {
		ctx, _, store, parent := newHarnessControlTurn(t)
		ref := parent.Lease.Ref
		child := startInterruptTestSubagent(t, store, parent)
		event := newHarnessInterruptTestEvent(&child.Subagent.ExternalID)
		changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		tool, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, child.Lease.Ref.UUID)
		if err != nil || !found || !tool.Failed || tool.Result == nil {
			t.Fatalf("parent delegation tool = (%+v, %t, %v)", tool, found, err)
		}
		if !strings.Contains(*tool.Result, "TOOL_OUTCOME_UNKNOWN") || strings.Contains(*tool.Result, "Please retry.") {
			t.Fatalf("active child interrupt parent tool result = %q, want TOOL_OUTCOME_UNKNOWN", *tool.Result)
		}
		requireInterruptedToolResultContaining(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, "delegate", ""), harnessInterruptedToolPublicText)
	})

	t.Run("queued subagent interrupt reports ABORTED_BEFORE_DISPATCH to parent", func(t *testing.T) {
		ctx, _, store, parent := newHarnessControlTurn(t)
		ref := parent.Lease.Ref
		completeHarnessControlModel(t, store, parent, HarnessTool{CallID: "delegate", Name: "subagent", Arguments: json.RawMessage(`{}`)})
		delegated := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
		tool, err := store.ActiveHarnessTool(ctx, ref, delegated.Task.UUID, delegated.Lease.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		started, err := store.StartHarnessSubagent(ctx, delegated.Lease, delegated.CodeSession, tool, HarnessDelegation{
			AgentSnapshot: json.RawMessage(`{"name":"Helper","type":"inline"}`), Prompt: "Help the parent.",
		})
		if err != nil {
			t.Fatal(err)
		}
		var childThreadExternalID string
		for _, ev := range started {
			if ev.ThreadExternalID != nil && *ev.ThreadExternalID != "sthr_harness" {
				childThreadExternalID = *ev.ThreadExternalID
				break
			}
		}
		if childThreadExternalID == "" {
			t.Fatalf("missing child thread external id in start events: %+v", started)
		}
		event := newHarnessInterruptTestEvent(&childThreadExternalID)
		changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		parentTool, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
		if err != nil || !found || !parentTool.Failed || parentTool.Result == nil {
			t.Fatalf("parent delegation tool = (%+v, %t, %v)", parentTool, found, err)
		}
		if !strings.Contains(*parentTool.Result, "ABORTED_BEFORE_DISPATCH") || strings.Contains(*parentTool.Result, "Please retry.") {
			t.Fatalf("queued child interrupt parent tool result = %q, want ABORTED_BEFORE_DISPATCH", *parentTool.Result)
		}
		requireInterruptedToolResultContaining(t, changes.Events, "sthr_harness", maevents.ToolUseEventID(parent.CodeSession.ExternalID, "delegate", ""), harnessInterruptedToolPublicText)
	})
}

func TestHarnessInterruptAndMessageBatchSteeringPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	child := startInterruptTestSubagent(t, store, parent)

	now := time.Now().UTC()
	nextMsgUUID := uuid.NewString()
	nextMsg := SessionEvent{
		UUID:       nextMsgUUID,
		ExternalID: "sevt_steer_running",
		EventType:  "user.message",
		CreatedAt:  now,
		Payload:    json.RawMessage(`{"type":"user.message","content":[{"type":"text","text":"change direction"}]}`),
	}
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil), nextMsg}, nil, nil, nil)
	if err != nil {
		t.Fatalf("interrupt+message while running failed: %v", err)
	}
	requireInterruptEndTurn(t, changes.Events, "session.status_idle", "")
	requireSessionStatusOrder(t, changes.Events, "session.status_idle", "session.status_running")
	requireNonDecreasingProcessedAt(t, changes.Events)
	historyPage, _, err := store.ListSessionEventsPage(ctx, ListSessionEventsPageParams{
		ExcludePending:    true,
		WorkspaceUUID:     ref.WorkspaceUUID,
		SessionExternalID: harnessControlSessionID,
		Limit:             100,
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("list events after steering batch failed: %v", err)
	}
	requireSessionStatusOrder(t, historyPage, "session.status_idle", "session.status_running")
	wantSignal := HarnessControlSignal{
		Action:       HarnessControlActionCancel,
		Reason:       HarnessControlReasonUserInterrupt,
		SessionUUID:  ref.SessionUUID,
		RootTurnUUID: ref.UUID,
	}
	if len(changes.HarnessControlSignals) != 1 || !harnessControlMatches(changes.HarnessControlSignals[0], wantSignal) {
		t.Fatalf("steering control signals = %+v, want [%+v]", changes.HarnessControlSignals, wantSignal)
	}
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessInterrupted {
		t.Fatalf("child state after steering batch = %q, %v", state, err)
	}
	nextRef := ref
	nextRef.UUID = nextMsgUUID
	nextClaim, err := store.ClaimHarnessTurn(ctx, nextRef, HarnessTurnDelivery{}, "steer-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("new turn in steering batch could not be claimed: %v", err)
	}
	if nextClaim.RootTurnUUID() != nextMsgUUID || nextClaim.RootTurnUUID() == ref.UUID {
		t.Fatalf("new turn root_turn_uuid = %q, want %q != %q", nextClaim.RootTurnUUID(), nextMsgUUID, ref.UUID)
	}

	asked := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  maevents.ToolUseEventID(nextClaim.CodeSession.ExternalID, "toolu_custom_pause", ""),
		EventType:   "agent.custom_tool_use",
		CreatedAt:   time.Now().UTC(),
		ProcessedAt: time.Now().UTC(),
		Payload:     json.RawMessage(`{"name":"AskUserQuestion","input":{}}`),
	}
	completeHarnessControlModel(t, store, nextClaim, HarnessTool{
		CallID:    "toolu_custom_pause",
		Name:      sessioncontract.HarnessAskUserQuestion,
		Arguments: json.RawMessage(`{"questions":[{"id":"q1","question":"Pick one","options":[{"label":"A"},{"label":"B"}]}]}`),
	}, asked)

	reversedMsg := SessionEvent{
		UUID:       uuid.NewString(),
		ExternalID: "sevt_reversed_order",
		EventType:  "user.message",
		CreatedAt:  time.Now().UTC(),
		Payload:    json.RawMessage(`{"type":"user.message","content":[{"type":"text","text":"too early"}]}`),
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{reversedMsg, newHarnessInterruptTestEvent(nil)}, nil, nil, nil); !errors.Is(err, ErrSessionInputPaused) {
		t.Fatalf("message before interrupt while requires_action = %v, want ErrSessionInputPaused", err)
	}

	thirdUUID := uuid.NewString()
	thirdMsg := SessionEvent{
		UUID:       thirdUUID,
		ExternalID: "sevt_steer_requires_action",
		EventType:  "user.message",
		CreatedAt:  time.Now().UTC(),
		Payload:    json.RawMessage(`{"type":"user.message","content":[{"type":"text","text":"skip tool and continue"}]}`),
	}
	pausedChanges, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil), thirdMsg}, nil, nil, nil)
	if err != nil {
		t.Fatalf("interrupt+message while requires_action failed: %v", err)
	}
	if len(pausedChanges.HarnessControlSignals) != 1 || pausedChanges.HarnessControlSignals[0].RootTurnUUID != nextMsgUUID {
		t.Fatalf("requires_action steering control signals = %+v, want root_turn_uuid=%q", pausedChanges.HarnessControlSignals, nextMsgUUID)
	}
	thirdRef := ref
	thirdRef.UUID = thirdUUID
	if _, err := store.ClaimHarnessTurn(ctx, thirdRef, HarnessTurnDelivery{}, "third-hash", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("third turn after requires_action interrupt could not be claimed: %v", err)
	}
}

func TestHarnessInterruptActiveWithQueuedTurnLifecyclePostgres(t *testing.T) {
	ctx, _, store, first := newHarnessControlTurn(t)
	ref := first.Lease.Ref
	startID := maevents.HarnessModelRequestID(first.CodeSession.ExternalID, ref.UUID, first.Lease.Epoch)
	now := time.Now().UTC()
	start := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  startID,
		EventType:   "span.model_request_start",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"model":"model"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, first.Lease, first.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	second := appendHarnessTestInput(t, store, ref.SessionUUID, harnessControlSessionID, "sevt_queued_after_active")
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireInterruptEndTurn(t, changes.Events, "session.status_idle", "")
	requireSessionStatusOrder(t, changes.Events, "session.status_idle", "session.status_running")
	requireNonDecreasingProcessedAt(t, changes.Events)
	session, found, err := store.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil || !found || session.Status != "running" {
		t.Fatalf("session status after interrupting active turn with queued turn = %q, found=%t, err=%v", session.Status, found, err)
	}
	secondClaim, err := store.ClaimHarnessTurn(ctx, second, HarnessTurnDelivery{}, "second-active-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("queued turn could not be claimed after interrupt: %v", err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, secondClaim.Lease, secondClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	replyNow := time.Now().UTC()
	reply := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_queued_reply",
		EventType:   "agent.message",
		CreatedAt:   replyNow,
		ProcessedAt: replyNow,
		Payload:     json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"queued turn ok"}]}`),
	}
	finished, err := store.RecordHarnessModelEvents(ctx, secondClaim.Lease, secondClaim.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		UserText: "queued",
		Message:  harness.TextAssistantMessage("queued turn ok"),
	})
	if err != nil {
		t.Fatal(err)
	}
	requireInterruptEndTurn(t, finished, "session.status_idle", "")
	session, found, err = store.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil || !found || session.Status != "idle" {
		t.Fatalf("session status after queued turn completion = %q, found=%t, err=%v", session.Status, found, err)
	}
	historyPage, _, err := store.ListSessionEventsPage(ctx, ListSessionEventsPageParams{
		ExcludePending:    true,
		WorkspaceUUID:     ref.WorkspaceUUID,
		SessionExternalID: harnessControlSessionID,
		Limit:             100,
		Order:             "asc",
	})
	if err != nil {
		t.Fatal(err)
	}
	idleIdx := slices.IndexFunc(historyPage, func(event SessionEvent) bool { return event.EventType == "session.status_idle" })
	runningIdx := -1
	for i := idleIdx + 1; i < len(historyPage); i++ {
		if historyPage[i].EventType == "session.status_running" {
			runningIdx = i
			break
		}
	}
	finalIdleIdx := -1
	for i := runningIdx + 1; i < len(historyPage); i++ {
		if historyPage[i].EventType == "session.status_idle" {
			finalIdleIdx = i
			break
		}
	}
	if idleIdx < 0 || runningIdx < 0 || finalIdleIdx < 0 {
		t.Fatalf("expected idle -> running -> idle in history, got indices %d, %d, %d", idleIdx, runningIdx, finalIdleIdx)
	}
}

func requireSessionStatusOrder(t *testing.T, events []SessionEvent, firstType, secondType string) {
	t.Helper()
	firstIdx := slices.IndexFunc(events, func(event SessionEvent) bool { return event.EventType == firstType })
	if firstIdx < 0 {
		t.Fatalf("missing %s in events", firstType)
	}
	secondOffset := slices.IndexFunc(events[firstIdx+1:], func(event SessionEvent) bool { return event.EventType == secondType })
	if secondOffset < 0 {
		t.Fatalf("missing %s after %s in events", secondType, firstType)
	}
}

func requireInterruptedToolResult(t *testing.T, events []SessionEvent, threadID, toolUseID string) int {
	t.Helper()
	for i, event := range events {
		if event.EventType != "agent.tool_result" {
			continue
		}
		if threadID != "" && (event.ThreadExternalID == nil || *event.ThreadExternalID != threadID) {
			continue
		}
		var payload struct {
			ToolUseID string              `json:"tool_use_id"`
			IsError   bool                `json:"is_error"`
			Content   []harnessThreadText `json:"content"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ToolUseID != toolUseID {
			continue
		}
		if !payload.IsError || len(payload.Content) != 1 || payload.Content[0].Text != harnessInterruptedToolPublicText {
			t.Fatalf("interrupted agent.tool_result for %s = %+v", toolUseID, payload)
		}
		return i
	}
	t.Fatalf("missing interrupted agent.tool_result on thread %q for tool_use_id %q", threadID, toolUseID)
	return -1
}

func requireInterruptedToolResultContaining(t *testing.T, events []SessionEvent, threadID, toolUseID, wantSubstr string) int {
	t.Helper()
	for i, event := range events {
		if event.EventType != "agent.tool_result" {
			continue
		}
		if threadID != "" && (event.ThreadExternalID == nil || *event.ThreadExternalID != threadID) {
			continue
		}
		var payload struct {
			ToolUseID string              `json:"tool_use_id"`
			IsError   bool                `json:"is_error"`
			Content   []harnessThreadText `json:"content"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ToolUseID != toolUseID {
			continue
		}
		if !payload.IsError || len(payload.Content) != 1 || !strings.Contains(payload.Content[0].Text, wantSubstr) {
			t.Fatalf("interrupted agent.tool_result for %s = %+v, want text containing %q", toolUseID, payload, wantSubstr)
		}
		return i
	}
	t.Fatalf("missing interrupted agent.tool_result on thread %q for tool_use_id %q", threadID, toolUseID)
	return -1
}

func requireNoThreadMessageReport(t *testing.T, events []SessionEvent) {
	t.Helper()
	for _, event := range events {
		if event.EventType == "agent.thread_message_sent" || event.EventType == "agent.thread_message_received" {
			t.Fatalf("interrupted subagent must not emit thread message report: %+v", event)
		}
	}
}

func requireNonDecreasingProcessedAt(t *testing.T, events []SessionEvent) {
	t.Helper()
	var prev time.Time
	for _, event := range events {
		if event.ProcessedAt.IsZero() {
			continue
		}
		if !prev.IsZero() && event.ProcessedAt.Before(prev) {
			t.Fatalf("event %s (%s) processed_at %s before previous %s", event.ExternalID, event.EventType, event.ProcessedAt, prev)
		}
		prev = event.ProcessedAt
	}
}

func requireInterruptEndTurn(t *testing.T, events []SessionEvent, eventType, threadID string) {
	t.Helper()
	for _, event := range events {
		if event.EventType != eventType {
			continue
		}
		var status sessionStatusPayload
		if err := json.Unmarshal(event.Payload, &status); err != nil {
			t.Fatal(err)
		}
		if status.SessionThreadID != threadID {
			continue
		}
		if status.StopReason == nil || status.StopReason.Type != "end_turn" {
			t.Fatalf("%s for %q: expected end_turn, got %+v", eventType, threadID, status.StopReason)
		}
		return
	}
	t.Fatalf("missing %s for %q", eventType, threadID)
}

func startInterruptTestSubagent(t *testing.T, store *DB, parent HarnessTurnClaim) HarnessTurnClaim {
	t.Helper()
	ctx := t.Context()
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{CallID: "delegate", Name: "subagent", Arguments: json.RawMessage(`{}`)})
	delegated := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, delegated.Task.UUID, delegated.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, delegated.Lease, delegated.CodeSession, tool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"name":"Helper","type":"inline"}`), Prompt: "Help the parent.",
	}); err != nil {
		t.Fatal(err)
	}
	return claimDispatchedChildTurn(t, store, tool.UUID)
}

func newHarnessInterruptTestEvent(threadID *string) SessionEvent {
	now := time.Now().UTC()
	return SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), CreatedAt: now, ProcessedAt: now,
		ThreadExternalID: threadID, EventType: "user.interrupt", Payload: json.RawMessage(`{"type":"user.interrupt"}`)}
}

func TestHarnessInterruptClampsStaleTimestampAfterModelStartPostgres(t *testing.T) {
	ctx, _, store, turn := newHarnessControlTurn(t)
	ref := turn.Lease.Ref
	startID := maevents.HarnessModelRequestID(turn.CodeSession.ExternalID, ref.UUID, turn.Lease.Epoch)
	startAt := time.Now().UTC().Add(500 * time.Millisecond).Truncate(time.Microsecond)
	start := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  startID,
		EventType:   "span.model_request_start",
		CreatedAt:   startAt,
		ProcessedAt: startAt,
		Payload:     json.RawMessage(`{"model":"model"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, turn.Lease, turn.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
		t.Fatal(err)
	}
	staleAt := startAt.Add(-200 * time.Millisecond)
	interrupt := newHarnessInterruptTestEvent(nil)
	interrupt.CreatedAt = staleAt
	interrupt.ProcessedAt = staleAt
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireNonDecreasingProcessedAt(t, changes.Events)
	historyPage, _, err := store.ListSessionEventsPage(ctx, ListSessionEventsPageParams{
		ExcludePending:    true,
		WorkspaceUUID:     ref.WorkspaceUUID,
		SessionExternalID: harnessControlSessionID,
		Limit:             100,
		Order:             "asc",
	})
	if err != nil {
		t.Fatal(err)
	}
	startIdx := slices.IndexFunc(historyPage, func(event SessionEvent) bool { return event.ExternalID == startID })
	endIdx := slices.IndexFunc(historyPage, func(event SessionEvent) bool { return event.ExternalID == startID+"_end" })
	interruptIdx := slices.IndexFunc(historyPage, func(event SessionEvent) bool { return event.ExternalID == interrupt.ExternalID })
	idleIdx := slices.IndexFunc(historyPage, func(event SessionEvent) bool { return event.EventType == "session.status_idle" })
	if startIdx < 0 || interruptIdx <= startIdx || endIdx <= startIdx || idleIdx <= endIdx {
		t.Fatalf("unexpected history order: start=%d interrupt=%d end=%d idle=%d", startIdx, interruptIdx, endIdx, idleIdx)
	}
}

func TestHarnessClaimCanceledPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err := store.ClaimHarnessTurn(canceled, ref, HarnessTurnDelivery{}, "old", time.Now().Add(time.Minute))
	var failure *HarnessClaimFailure
	if !errors.Is(err, context.Canceled) || !errors.As(err, &failure) || failure.Phase != "begin" || !failure.BeforeCommit() {
		t.Fatalf("unexpected cancellation %v", err)
	}
	next, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "new", time.Now().Add(time.Minute))
	if err != nil || next.Lease.Epoch != 1 {
		t.Fatalf("unexpected next epoch %d, error %v", next.Lease.Epoch, err)
	}
}

func TestHarnessAbandonStartedPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	ok, err := store.AbandonUnstartedHarnessClaim(ctx, harnessControlSessionID, claim.Lease, "initial-hash")
	if err != nil || ok {
		t.Fatalf("started claim compensated: %t %v", ok, err)
	}
	if err := store.RenewHarnessTurn(ctx, claim.Lease, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessAbandonUnstartedPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	claim := func(hash string, delivery HarnessTurnDelivery) HarnessTurnLease {
		t.Helper()
		c, err := store.ClaimHarnessTurn(ctx, ref, delivery, hash, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return c.Lease
	}
	abandon := func(lease HarnessTurnLease, hash string, want bool) {
		t.Helper()
		ok, err := store.AbandonUnstartedHarnessClaim(ctx, harnessControlSessionID, lease, hash)
		if err != nil || ok != want {
			t.Fatalf("abandon=%v want=%v err=%v", ok, want, err)
		}
	}
	first := claim("first", HarnessTurnDelivery{})
	abandon(first, "other", false)
	for _, alter := range []func(*HarnessTurnLease){
		func(l *HarnessTurnLease) { l.Ref.WorkspaceUUID = uuid.NewString() },
		func(l *HarnessTurnLease) { l.Ref.OrganizationUUID = uuid.NewString() },
		func(l *HarnessTurnLease) { l.Ref.UUID = uuid.NewString() },
		func(l *HarnessTurnLease) { l.Epoch++ },
	} {
		changed := first
		alter(&changed)
		abandon(changed, "first", false)
	}
	abandon(first, "first", true)
	abandon(first, "first", false)
	delivery, err := recoveryTestDelivery(ctx, store, ref)
	if err != nil {
		t.Fatal(err)
	}
	second := claim("second", delivery)
	if second.Epoch <= first.Epoch {
		t.Fatal("epoch did not advance")
	}
	abandon(first, "first", false)
	abandon(second, "first", false)
	if row, err := NewCloudHarnessMapper(store.mapperDB).StartModel(ctx, second); err != nil || row.WorkerEpoch != second.Epoch {
		t.Fatalf("start epoch=%d err=%v", row.WorkerEpoch, err)
	}
	abandon(second, "second", false)
	if err := store.RenewHarnessTurn(ctx, second, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessAbandonWhileCommittingPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	claim, err := claimHarnessTurnTx(ctx, tx, ref, HarnessTurnDelivery{}, "owner", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ok, err := store.AbandonUnstartedHarnessClaim(ctx, harnessControlSessionID, claim.Lease, "owner")
		if !ok && err == nil {
			err = errors.New("missed pending commit")
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("release returned before commit: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	delivery, err := recoveryTestDelivery(ctx, store, ref)
	if err != nil {
		t.Fatal(err)
	}
	next, err := store.ClaimHarnessTurn(ctx, ref, delivery, "next", time.Now().Add(time.Minute))
	if err != nil || next.Lease.Epoch != claim.Lease.Epoch+1 {
		t.Fatalf("epoch=%d err=%v", next.Lease.Epoch, err)
	}
}

func TestHarnessClaimSingleCheckoutPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	claim := func(target HarnessTurnRef) (HarnessTurnClaim, error) {
		return store.ClaimHarnessTurn(ctx, target, HarnessTurnDelivery{}, "owner", time.Now().Add(time.Minute))
	}
	wrong := ref
	wrong.WorkspaceUUID = uuid.NewString()
	if _, err := claim(wrong); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong workspace: %v", err)
	}
	wrong = ref
	wrong.OrganizationUUID = uuid.NewString()
	if _, err := claim(wrong); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("wrong organization: %v", err)
	}
	database.SetMaxIdleConns(0)
	before := database.Stats().MaxIdleClosed
	result, err := claim(ref)
	if err != nil || result.Lease.Epoch != 1 || result.Session.ExternalID != harnessControlSessionID {
		t.Fatalf("unexpected claim epoch %d, session %q, error %v", result.Lease.Epoch, result.Session.ExternalID, err)
	}
	if count := database.Stats().MaxIdleClosed - before; count != 1 {
		t.Fatalf("claim released %d connections, want 1", count)
	}
}

func TestHarnessPreparedTurnInputPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	blob := uuid.NewString()
	if err := store.UpdateHarnessTurnInputMessage(ctx, ref, HarnessTurnMessage{PayloadBlobUUID: &blob}); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "initial-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	row := harnessTurnRow{InputEventUUID: claim.InputEventUUID}
	inputs, err := loadInterruptedTurnInputsTx(ctx, store.mapperDB, ref.normalized(), row)
	if err != nil || len(inputs) != 0 {
		t.Fatalf("unresolved input: %v %v", inputs, err)
	}
	prepared := HarnessTurnMessage{Text: "prepared", Blocks: []sessioncontract.HarnessUserContentBlock{{Type: "image", AttachmentSHA256: "attachment"}}}
	stale := claim.Lease
	stale.Epoch++
	if err := store.HarnessConversation(stale).SavePreparedInput(ctx, prepared); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale lease: %v", err)
	}
	if err := store.HarnessConversation(claim.Lease).SavePreparedInput(ctx, prepared); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateHarnessTurnInputMessage(ctx, ref, HarnessTurnMessage{Text: "late"}); err != nil {
		t.Fatal(err)
	}
	inputs, err = loadInterruptedTurnInputsTx(ctx, store.mapperDB, ref.normalized(), row)
	if err != nil || len(inputs) != 1 || inputs[0].ID != claim.InputEventUUID {
		t.Fatalf("prepared input: %v %v", inputs, err)
	}
	user, ok := inputs[0].Message.(harness.UserMessage)
	if !ok || user.Text != "prepared" || len(user.Blocks) != 1 || user.Blocks[0].AttachmentSHA256 != "attachment" {
		t.Fatalf("wrong input: %+v", user)
	}
}

func TestHarnessInterruptPrefixPostgres(t *testing.T) {
	for _, tc := range []struct {
		name               string
		start, stale, keep bool
	}{
		{"missing start", false, false, false},
		{"stale epoch", true, true, false},
		{"open request", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _, store, turn := newHarnessControlTurn(t)
			ref := turn.Lease.Ref
			codeID := turn.CodeSession.ExternalID
			startID := maevents.HarnessModelRequestID(codeID, ref.UUID, turn.Lease.Epoch)
			if tc.start {
				now := time.Now().UTC()
				start := SessionEvent{UUID: uuid.NewString(), ExternalID: startID, EventType: "span.model_request_start", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"model":"model"}`)}
				if _, err := store.RecordHarnessModelEvents(ctx, turn.Lease, turn.CodeSession, HarnessModelStart, []SessionEvent{start}, nil); err != nil {
					t.Fatal(err)
				}
			}
			event := newHarnessInterruptTestEvent(nil)
			event.HarnessInterruptedText = &HarnessInterruptedPreview{
				TurnUUID: ref.UUID, ThreadUUID: ref.EffectiveThreadUUID(), WorkerEpoch: turn.Lease.Epoch,
				Blocks: []HarnessInterruptedBlock{{Index: 4, Type: "reasoning", Text: "private"}, {Index: 2, Type: "text", Text: "partial "}, {Index: 1, Type: "text", Text: "answer"}},
			}
			if tc.stale {
				event.HarnessInterruptedText.WorkerEpoch++
			}
			changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			history, _, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
			if err != nil {
				t.Fatal(err)
			}
			var public, model []string
			for _, e := range changes.Events {
				if strings.Contains(string(e.Payload), "private") {
					t.Fatal("private reasoning reached public history")
				}
				if e.EventType == "agent.message" {
					if e.ExternalID != maevents.HarnessMessageID(codeID, startID) {
						t.Fatal("unexpected preview identity")
					}
					var msg struct {
						Content []harnessThreadText `json:"content"`
					}
					if err := json.Unmarshal(e.Payload, &msg); err != nil {
						t.Fatal(err)
					}
					for _, b := range msg.Content {
						public = append(public, b.Text)
					}
				}
			}
			for _, m := range history {
				if a, ok := m.(harness.AssistantMessage); ok {
					if !a.Interrupted {
						t.Fatal("assistant missing interrupt marker")
					}
					model = append(model, a.TextContent("\n"))
				}
			}
			if tc.keep {
				if !slices.Equal(public, []string{"partial ", "answer"}) || !slices.Equal(model, []string{"partial \nanswer"}) {
					t.Fatalf("public=%q model=%q", public, model)
				}
			} else if len(public)+len(model) != 0 {
				t.Fatalf("unexpected prefix: public=%q model=%q", public, model)
			}
		})
	}
}

func TestHarnessInterruptSandboxBindingsPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	mapper := NewSandboxToolCallMapper(store.mapperDB)
	scope := SandboxToolCallScope{OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: parent.CodeSession.ExternalID, ThreadID: "root", CallID: uuid.NewString(), WorkerEpoch: parent.Lease.Epoch}
	stale := scope
	stale.WorkerEpoch++
	if _, found, err := mapper.InterruptWorkerCall(ctx, stale, ref.SessionUUID, 30); err != nil || found {
		t.Fatalf("stale lease found=%t err=%v", found, err)
	}
	if _, found, err := mapper.InterruptWorkerCall(ctx, scope, uuid.NewString(), 30); err != nil || found {
		t.Fatalf("wrong session found=%t err=%v", found, err)
	}
	stopped, found, err := mapper.InterruptWorkerCall(ctx, scope, ref.SessionUUID, 30)
	if err != nil || !found {
		t.Fatalf("tombstone found=%t err=%v", found, err)
	}
	id := stopped.UUID
	var interrupt harnessInterrupt
	interrupt.recordCancellation(stopped)
	row, found, err := mapper.Find(ctx, scope)
	if err != nil || !found || row.UUID != id || row.State != "cancelled" || row.FinishedAt == nil || row.CancelRequestedAt == nil || row.CancelReason != nil {
		t.Fatalf("invalid tombstone found=%t err=%v", found, err)
	}
	batch := []harnessToolRow{{UUID: uuid.NewString(), SandboxCallUUID: &id}}
	if err := interrupt.stopHarnessSandboxBatch(ctx, mapper, ref, batch, sandboxInterruptCall{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("wrong tool err=%v", err)
	}
	batch[0].UUID = scope.CallID
	scope.CallID = uuid.NewString()
	pending, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: scope, Tool: "read", Input: json.RawMessage(`{}`), QueueTimeout: time.Minute, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	batch = append(batch, harnessToolRow{UUID: scope.CallID, SandboxCallUUID: &pending.UUID})
	if err := interrupt.stopHarnessSandboxBatch(ctx, mapper, ref, batch, sandboxInterruptCall{}); err != nil {
		t.Fatal(err)
	}
	row, found, err = mapper.Find(ctx, scope)
	if len(interrupt.cancellations) != 0 {
		t.Fatalf("unexpected cancellations %+v", interrupt.cancellations)
	}
	if err != nil || !found || row.State != "cancelled" || row.CancelReason == nil || *row.CancelReason != "user" {
		t.Fatalf("linked call state=%s err=%v", row.State, err)
	}
}
