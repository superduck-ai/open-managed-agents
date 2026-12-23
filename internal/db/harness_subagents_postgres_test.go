//go:build integration

package db

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessSubagentDelegatesAndResumesPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{
		CallID: "toolu_delegate", Name: "subagent", Arguments: json.RawMessage(`{"description":"Research","prompt":"Inspect the project"}`),
	})
	toolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	target := HarnessDelegation{ThreadID: "sthr_harness", Prompt: "Cannot delegate to the primary thread"}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, target); !errors.Is(err, ErrSessionInputConflict) {
		t.Fatalf("accepted the primary thread as a child: %v", err)
	}
	if _, err := store.StartHarnessSubagent(ctx, parent.Lease, toolClaim.CodeSession, tool, HarnessDelegation{Prompt: "Stale"}); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("accepted a stale lease: %v", err)
	}
	delegation := HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Research"}`), Prompt: "Inspect the project",
	}
	events, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, delegation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, delegation); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("replayed activation created another thread: %v", err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessWaitingSubagent {
		t.Fatalf("parent state = %q, want %q: %v", state, HarnessWaitingSubagent, err)
	}
	child := claimDispatchedChildTurn(t, store, tool.UUID)
	if child.Subagent == nil || child.Subagent.Status != "running" || child.Subagent.ParentThreadUUID == nil || child.InputEventUUID != tool.UUID {
		t.Fatalf("missing scoped child thread: %+v", child.Subagent)
	}
	var createdChecked bool
	for _, event := range events {
		if event.EventType != "session.thread_created" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		workflowRunID, hasWorkflow := payload["workflow_run_id"]
		if payload["session_thread_id"] != child.Subagent.ExternalID || payload["agent_name"] != "Research" || !hasWorkflow || workflowRunID != nil {
			t.Fatalf("unexpected thread_created payload: %+v", payload)
		}
		createdChecked = true
	}
	if !createdChecked {
		t.Fatalf("missing session.thread_created event: %+v", events)
	}
	assertHarnessCoordinationEvents(t, events, "agent.thread_message_sent", "agent.thread_message_received", child.Subagent.ExternalID)
	thread := harness.ThreadID(child.Subagent.UUID)
	conversation := store.HarnessConversation(child.Lease)
	history, _, err := conversation.LoadHistory(ctx, thread)
	if err != nil || len(history) != 0 {
		t.Fatalf("child loaded parent context: %+v, %v", history, err)
	}
	if prompt := child.DelegationPrompt; prompt != delegation.Prompt {
		t.Fatalf("missing staged child input: %q", prompt)
	}
	childInputTool := HarnessTool{CallID: "toolu_child_read", Name: "Read", Arguments: json.RawMessage(`{"file_path":"/tmp/example"}`)}
	completeHarnessControlModel(t, store, child, childInputTool)
	childTool := claimHarnessSubagentTask(t, store, child.Lease.Ref, HarnessToolTask)
	if childTool.Subagent == nil || childTool.Subagent.UUID != child.Subagent.UUID {
		t.Fatalf("child lost its thread on tool handoff: %+v", childTool.Subagent)
	}
	scope := SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: childTool.CodeSession.ExternalID,
		ThreadID: child.Subagent.ExternalID, CallID: childTool.Task.ToolUUID, WorkerEpoch: childTool.Lease.Epoch,
	}
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 10)
	if err != nil || len(items) != 1 || items[0].ToolUUID != scope.CallID || items[0].Turn != child.Lease.Ref {
		t.Fatalf("child dispatch = %+v: %v", items, err)
	}
	item := items[0]
	dispatch, err := store.DispatchHarnessSandboxToolCall(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, SandboxToolCallSubmission{
		Scope: scope, Tool: "read", Input: item.Arguments, QueueTimeout: time.Minute, Timeout: time.Minute,
	})
	if err != nil || dispatch.Status != HarnessToolExecutionReady {
		t.Fatalf("child dispatch status %s: %v", dispatch.Status, err)
	}
	if err := store.ParkHarnessTool(ctx, childTool.Lease, childTool.Task.ToolUUID); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessWaitingTool {
		t.Fatalf("child parked state = %q, want %q: %v", state, HarnessWaitingTool, err)
	}
	cancelled, err := store.CancelSandboxToolCall(ctx, scope)
	if err != nil || cancelled.State != "cancelled" || cancelled.UUID != dispatch.Call.UUID {
		t.Fatalf("child call state %s: %v", cancelled.State, err)
	}
	if wakes, err := store.ListReadyHarnessInputs(ctx, 10); err != nil || len(wakes) != 0 {
		t.Fatalf("wake before settlement: %+v, %v", wakes, err)
	}
	event, found, err := store.ResolveHarnessToolEvent(ctx, cancelled)
	if err != nil || !found || event.ThreadUUID != item.Turn.ThreadUUID || event.ToolUUID != item.ToolUUID {
		t.Fatalf("child event = %+v: %v", event, err)
	}
	settlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, item.Turn, event.ToolUUID, sessioncontract.HarnessToolResult{Text: "cancelled", Failed: true}, nil)
	if err != nil || settlement.Status != HarnessToolEventSettled || settlement.Wake == nil || settlement.Wake.InputUUID == item.ToolUUID {
		t.Fatalf("child settlement = %+v: %v", settlement, err)
	}
	resumed := claimReadyWake(t, store, child.Lease.Ref, HarnessToolResult, HarnessModelTask)
	if resumed.Subagent == nil || resumed.Subagent.UUID != child.Subagent.UUID {
		t.Fatalf("child lost its thread after tool: %+v", resumed.Subagent)
	}
	if count, err := store.HarnessExecutionToolCount(ctx, resumed.Lease); err != nil || count != 1 {
		t.Fatalf("child tool budget counted the parent call: %d, %v", count, err)
	}
	reports := finishHarnessSubagentModel(t, store, resumed, "Found a README.")
	assertHarnessCoordinationEvents(t, reports, "agent.thread_message_received", "agent.thread_message_sent", child.Subagent.ExternalID)
	if _, found, err := store.FindHarnessTurn(ctx, child.Lease.Ref); err != nil || found {
		t.Fatalf("completed child turn was not removed from harness_turns: %t, %v", found, err)
	}
	parentResume := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if parentResume.Subagent != nil || parentResume.Task.ToolUUID != tool.UUID {
		t.Fatalf("parent did not resume its own tool call: %+v", parentResume)
	}
	if count, err := store.HarnessExecutionToolCount(ctx, parentResume.Lease); err != nil || count != 1 {
		t.Fatalf("parent tool budget counted the child call: %d, %v", count, err)
	}
	row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
	if err != nil || !found || row.Result == nil || !strings.Contains(*row.Result, "Found a README.") || row.Failed {
		t.Fatalf("parent tool result: %+v, %v", row, err)
	}
	verifyHarnessFollowupFailure(t, ctx, store, parentResume, *child.Subagent, thread, tool.UUID)
}

func verifyHarnessFollowupFailure(t *testing.T, ctx context.Context, store *DB, parent HarnessTurnClaim, child SessionThread, thread harness.ThreadID, resumeInputUUID string) {
	t.Helper()
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{CallID: "toolu_followup", Name: "send_message", Arguments: json.RawMessage(`{}`)})
	followup := claimHarnessSubagentTaskWithInput(t, store, ref, HarnessToolTask, resumeInputUUID)
	tool, err := store.ActiveHarnessTool(ctx, ref, followup.Task.UUID, followup.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.StartHarnessSubagent(ctx, followup.Lease, followup.CodeSession, tool, HarnessDelegation{ThreadID: child.ExternalID, Prompt: "Please verify the license."})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(events, func(event SessionEvent) bool { return event.EventType == "session.thread_created" }) {
		t.Fatal("follow-up created another thread")
	}
	childClaim := claimDispatchedChildTurn(t, store, tool.UUID)
	if childClaim.Subagent == nil || childClaim.Subagent.UUID != child.UUID {
		t.Fatalf("follow-up changed threads: %+v", childClaim.Subagent)
	}
	for attempt := range HarnessModelAttempts {
		next := childClaim
		if attempt > 0 {
			var err error
			next, err = store.ClaimHarnessTurn(ctx, childClaim.Lease.Ref, HarnessTurnDelivery{}, "retry-"+uuid.NewString(), time.Now().Add(time.Minute))
			if err != nil || next.State != "running" {
				t.Fatalf("retry child attempt %d: %+v, %v", attempt, next, err)
			}
		}
		if _, err := store.RecordHarnessModelEvents(ctx, next.Lease, next.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, next.Lease, next.CodeSession, HarnessModelError, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	next := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if next.Subagent != nil || next.Task.ToolUUID != tool.UUID {
		t.Fatalf("child failure did not resume parent: %+v", next)
	}
	row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
	if err != nil || !found || row.Result == nil || !row.Failed {
		t.Fatalf("missing parent error result: %+v, %v", row, err)
	}
	history, err := store.HarnessConversation(next.Lease).LoadHistoryUpTo(ctx, thread, nil, nil)
	if err != nil || len(history) != 4 || !reflect.DeepEqual(history[len(history)-1], harness.TextAssistantMessage("Found a README.")) {
		t.Fatalf("failed follow-up changed the existing child history: %+v, %v", history, err)
	}
}

func TestHarnessParallelSubagentsFanInAndIndependentLeasesPostgres(t *testing.T) {
	ctx, database, store, parent := newHarnessControlTurn(t)
	execClaimTest(t, ctx, database, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Claim Org') ON CONFLICT DO NOTHING`, claimTestOrganization)
	execClaimTest(t, ctx, database, `INSERT INTO workspaces (uuid, external_id, organization_uuid, name) VALUES ($1, 'ws_claim', $2, 'Claim Workspace') ON CONFLICT DO NOTHING`, claimTestWorkspace, claimTestOrganization)
	ref := parent.Lease.Ref
	callA := harness.ToolCall{ID: "toolu_sub_a", Name: "subagent", Arguments: `{"description":"Alpha","prompt":"Inspect A"}`}
	callB := harness.ToolCall{ID: "toolu_sub_b", Name: "subagent", Arguments: `{"description":"Beta","prompt":"Inspect B"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Run two subagents",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(callA), harness.ToolCallAssistantBlock(callB)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{callA, callB}},
	}); err != nil {
		t.Fatal(err)
	}

	claimA := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	toolA, err := store.ActiveHarnessTool(ctx, ref, claimA.Task.UUID, claimA.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, claimA.Lease, claimA.CodeSession, toolA, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Alpha"}`), Prompt: "Inspect A",
	}); err != nil {
		t.Fatal(err)
	}
	claimB := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	toolB, err := store.ActiveHarnessTool(ctx, ref, claimB.Task.UUID, claimB.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, claimB.Lease, claimB.CodeSession, toolB, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Beta"}`), Prompt: "Inspect B",
	}); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessWaitingSubagent {
		t.Fatalf("parent state = %q, want %q: %v", state, HarnessWaitingSubagent, err)
	}

	tokenHashA := "child-lease-hash-a-" + uuid.NewString()
	tokenHashB := "child-lease-hash-b-" + uuid.NewString()
	childA := claimDispatchedChildTurnWithHash(t, store, toolA.UUID, tokenHashA)
	childB := claimDispatchedChildTurnWithHash(t, store, toolB.UUID, tokenHashB)
	if childA.DelegationPrompt != "Inspect A" || childB.DelegationPrompt != "Inspect B" {
		t.Fatal("parallel delegation inputs were not isolated")
	}
	credA, err := store.GetCodeSessionByOAuthAccessTokenHash(ctx, tokenHashA)
	if err != nil || credA.HarnessThreadUUID != childA.Subagent.UUID || credA.HarnessTurnUUID != toolA.UUID || credA.WorkerEpoch != childA.Lease.Epoch {
		t.Fatalf("child A lease credential = %+v, %v", credA, err)
	}
	credB, err := store.GetCodeSessionByOAuthAccessTokenHash(ctx, tokenHashB)
	if err != nil || credB.HarnessThreadUUID != childB.Subagent.UUID || credB.HarnessTurnUUID != toolB.UUID || credB.WorkerEpoch != childB.Lease.Epoch {
		t.Fatalf("child B lease credential = %+v, %v", credB, err)
	}

	finishHarnessSubagentModel(t, store, childA, "Report A")
	if _, err := store.GetCodeSessionByOAuthAccessTokenHash(ctx, tokenHashA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completed child A lease token remained valid: %v", err)
	}
	if _, err := store.GetCodeSessionByOAuthAccessTokenHash(ctx, tokenHashB); err != nil {
		t.Fatalf("completing child A revoked child B lease token: %v", err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessWaitingSubagent {
		t.Fatalf("parent woke before second subagent finished: %q, %v", state, err)
	}
	if wakes, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(wakes) != 0 {
		t.Fatalf("unexpected early parent wake: %+v, %v", wakes, err)
	}

	finishHarnessSubagentModel(t, store, childB, "Report B")
	parentResume := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if parentResume.Subagent != nil {
		t.Fatalf("expected root parent claim, got child %+v", parentResume.Subagent)
	}
	tools, err := store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 2 || tools[0].Result == nil || tools[1].Result == nil {
		t.Fatalf("parent batch results incomplete: %+v, %v", tools, err)
	}
	if *tools[0].Result != sessioncontract.CompletedSubagent(childA.Subagent.ExternalID, "Report A", false).ModelResult || *tools[1].Result != sessioncontract.CompletedSubagent(childB.Subagent.ExternalID, "Report B", false).ModelResult {
		t.Fatal("parent received mismatched reports")
	}
}

func claimDispatchedChildTurn(t *testing.T, store *DB, toolUUID string) HarnessTurnClaim {
	t.Helper()
	return claimDispatchedChildTurnWithHash(t, store, toolUUID, "child-hash-"+uuid.NewString())
}

func claimDispatchedChildTurnWithHash(t *testing.T, store *DB, toolUUID, tokenHash string) HarnessTurnClaim {
	t.Helper()
	ctx := t.Context()
	turns, err := store.ListDispatchableHarnessTurns(ctx, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if turn.Ref.UUID == toolUUID && turn.Ref.ThreadUUID != turn.Ref.SessionUUID {
			if err := store.MarkHarnessTurnPublished(ctx, turn.Ref); err != nil {
				t.Fatal(err)
			}
			claim, err := store.ClaimHarnessTurn(ctx, turn.Ref, HarnessTurnDelivery{}, tokenHash, time.Now().Add(time.Minute))
			if err != nil || claim.State != "running" {
				t.Fatalf("claim child turn %+v: %+v, %v", turn.Ref, claim, err)
			}
			return claim
		}
	}
	t.Fatalf("no dispatchable child turn found for tool %s in %+v", toolUUID, turns)
	return HarnessTurnClaim{}
}

func claimReadyWake(t *testing.T, store *DB, targetRef HarnessTurnRef, wakeKind, wantTaskKind string) HarnessTurnClaim {
	t.Helper()
	ctx := t.Context()
	wakes, err := store.ListReadyHarnessInputs(ctx, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, wake := range wakes {
		if wake.Turn.SessionUUID == targetRef.SessionUUID && wake.Turn.EffectiveThreadUUID() == targetRef.EffectiveThreadUUID() && wake.Kind == wakeKind {
			if err := store.MarkHarnessInputPublished(ctx, wake); err != nil {
				t.Fatal(err)
			}
			resumeRef := wake.Turn
			resumeRef.UUID = wake.InputUUID
			task, found, err := store.HarnessResumeWork(ctx, resumeRef, wakeKind)
			if err != nil || !found || task.Kind != wantTaskKind {
				t.Fatalf("HarnessResumeWork = %+v, %t, %v (want %s)", task, found, err, wantTaskKind)
			}
			claim, err := store.ClaimHarnessTurn(ctx, task.Ref, HarnessTurnDelivery{
				InputUUID: wake.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
			}, "resume-"+uuid.NewString(), time.Now().Add(time.Minute))
			if err != nil || claim.State != "running" {
				t.Fatalf("claim resumed turn: %+v, %v", claim, err)
			}
			return claim
		}
	}
	t.Fatalf("no ready %s wake found for %+v in %+v", wakeKind, targetRef, wakes)
	return HarnessTurnClaim{}
}

func claimHarnessSubagentTask(t *testing.T, store *DB, ref HarnessTurnRef, kind string) HarnessTurnClaim {
	t.Helper()
	return claimHarnessSubagentTaskWithInput(t, store, ref, kind, "")
}

func claimHarnessSubagentTaskWithInput(t *testing.T, store *DB, ref HarnessTurnRef, kind, inputUUID string) HarnessTurnClaim {
	t.Helper()
	ctx := t.Context()
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || task.Kind != kind {
		t.Fatalf("current task = %+v, want %s: %v", task, kind, err)
	}
	if task.InputUUID != "" {
		inputUUID = task.InputUUID
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: inputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil || claim.State != "running" {
		t.Fatalf("claim task %s: %+v, %v", task.UUID, claim, err)
	}
	return claim
}

func finishHarnessSubagentModel(t *testing.T, store *DB, claim HarnessTurnClaim, text string) []SessionEvent {
	t.Helper()
	ctx := t.Context()
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payload, err := json.Marshal(struct {
		Content []harnessThreadText `json:"content"`
	}{[]harnessThreadText{{Type: "text", Text: text}}})
	if err != nil {
		t.Fatal(err)
	}
	events := []SessionEvent{{
		UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), EventType: "agent.message",
		CreatedAt: now, ProcessedAt: now, Payload: payload, ThreadExternalID: &claim.Subagent.ExternalID,
	}}
	stored, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, events, &HarnessModelCompletion{Message: harness.TextAssistantMessage(text)})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func assertHarnessCoordinationEvents(t *testing.T, events []SessionEvent, parentKind, childKind, childID string) {
	t.Helper()
	var parent, child bool
	for _, event := range events {
		if event.ThreadExternalID == nil {
			continue
		}
		parent = parent || event.EventType == parentKind && *event.ThreadExternalID == "sthr_harness"
		child = child || event.EventType == childKind && *event.ThreadExternalID == childID
	}
	if !parent || !child {
		t.Fatalf("missing coordination messages on the parent or child thread: %+v", events)
	}
}

func TestHarnessSubagentStartsWithIsolatedHistoryPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{CallID: "toolu_delegate", Name: "subagent", Arguments: json.RawMessage(`{}`)})
	call := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, call.Task.UUID, call.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.StartHarnessSubagent(ctx, call.Lease, call.CodeSession, tool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Research"}`),
		Prompt:        "Additional context",
	})
	if err != nil {
		t.Fatal(err)
	}
	child := claimDispatchedChildTurn(t, store, tool.UUID)
	if child.Subagent == nil {
		t.Fatal("child execution thread is missing")
	}
	history, _, err := store.HarnessConversation(child.Lease).LoadHistory(ctx, harness.ThreadID(child.Subagent.UUID))
	if err != nil || len(history) != 0 {
		t.Fatalf("subagent thread must start with isolated empty history: %+v, %v", history, err)
	}
}

func TestHarnessSubagentAdvancesToNextToolInBatchPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	delegateCall := harness.ToolCall{ID: "toolu_delegate", Name: "subagent", Arguments: `{"description":"Research","prompt":"Inspect"}`}
	readCall := harness.ToolCall{ID: "toolu_read", Name: "Read", Arguments: `{"file_path":"/tmp/x"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Delegate and read",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(delegateCall), harness.ToolCallAssistantBlock(readCall)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{delegateCall, readCall}},
	}); err != nil {
		t.Fatal(err)
	}
	toolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	delegateTool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
	if err != nil || delegateTool.CallID != string(delegateCall.ID) {
		t.Fatalf("delegate tool = %+v, %v", delegateTool, err)
	}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, delegateTool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Research"}`), Prompt: "Inspect",
	}); err != nil {
		t.Fatal(err)
	}
	nextToolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	if nextToolClaim.Subagent != nil {
		t.Fatalf("expected parent tool task concurrently with subagent, got child %+v", nextToolClaim.Subagent)
	}
	siblingTool, err := store.ActiveHarnessTool(ctx, ref, nextToolClaim.Task.UUID, nextToolClaim.Lease.Epoch)
	if err != nil || siblingTool.CallID != string(readCall.ID) {
		t.Fatalf("sibling tool = %+v, %v", siblingTool, err)
	}
	child := claimDispatchedChildTurn(t, store, delegateTool.UUID)
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, nextToolClaim.Lease, nextToolClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "file-data"}, nil); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessWaitingSubagent {
		t.Fatalf("parent state after sibling finished while child still running = %q, want %q: %v", state, HarnessWaitingSubagent, err)
	}
	finishHarnessSubagentModel(t, store, child, "Child report.")
	parentResume := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if parentResume.Subagent != nil {
		t.Fatalf("expected parent resume after child report, got %+v", parentResume.Subagent)
	}
}

func TestHarnessSubagentInterruptByToolPostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	delegateCall := harness.ToolCall{ID: "toolu_delegate_int", Name: "subagent", Arguments: `{"description":"Worker","prompt":"Work"}`}
	interruptCall := harness.ToolCall{ID: "toolu_int_child", Name: "interrupt_agent", Arguments: `{"agent":"sthr_target"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Delegate then interrupt",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(delegateCall), harness.ToolCallAssistantBlock(interruptCall)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{delegateCall, interruptCall}},
	}); err != nil {
		t.Fatal(err)
	}
	toolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	delegateTool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, delegateTool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Worker"}`), Prompt: "Work",
	}); err != nil {
		t.Fatal(err)
	}
	child := claimDispatchedChildTurn(t, store, delegateTool.UUID)
	if child.Subagent == nil {
		t.Fatal("missing child subagent")
	}
	intClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	if _, _, err := store.InterruptHarnessSubagent(ctx, intClaim.Lease, intClaim.CodeSession, "sthr_unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown child interrupt error = %v, want ErrNotFound", err)
	}
	events, signal, err := store.InterruptHarnessSubagent(ctx, intClaim.Lease, intClaim.CodeSession, child.Subagent.ExternalID)
	if err != nil {
		t.Fatalf("InterruptHarnessSubagent() error = %v", err)
	}
	if signal == nil || signal.ThreadUUID != child.Subagent.UUID || signal.Action != HarnessControlActionCancel {
		t.Fatalf("signal = %+v, want cancel for child %s", signal, child.Subagent.UUID)
	}
	if !slices.ContainsFunc(events, func(e SessionEvent) bool { return e.EventType == "session.thread_status_idle" }) {
		t.Fatalf("expected session.thread_status_idle event, got %+v", events)
	}
	noopEvents, noopSignal, err := store.InterruptHarnessSubagent(ctx, intClaim.Lease, intClaim.CodeSession, child.Subagent.ExternalID)
	if err != nil || len(noopEvents) != 0 || noopSignal != nil {
		t.Fatalf("idle child interrupt should be accepted no-op: events=%d signal=%+v err=%v", len(noopEvents), noopSignal, err)
	}
}
