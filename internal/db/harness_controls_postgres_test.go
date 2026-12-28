//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const harnessControlSessionID = "sesn_claim_1"

func newHarnessControlTurn(t *testing.T) (context.Context, *sql.DB, *DB, HarnessTurnClaim) {
	t.Helper()
	ctx, database, store, ref := newHarnessControlInput(t)
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "initial-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return ctx, database, store, claim
}

func newHarnessControlInput(t *testing.T) (context.Context, *sql.DB, *DB, HarnessTurnRef) {
	t.Helper()
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 1, sessioncontract.CloudHarnessRuntime, "running")
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime = $1 WHERE uuid = $2`, sessioncontract.CloudHarnessRuntime, sessionUUID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'active' WHERE external_id = $1`, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
  VALUES ('sthr_harness', $1, $2, $3, $4, '{}', 'running')`, claimTestOrganization, claimTestWorkspace, sessionUUID, harnessControlSessionID)
	ref := appendHarnessTestInput(t, store, sessionUUID, harnessControlSessionID, "sevt_harness_input")
	return ctx, database, store, ref
}

func completeHarnessControlModel(t *testing.T, store *DB, claim HarnessTurnClaim, tool HarnessTool, events ...SessionEvent) []SessionEvent {
	t.Helper()
	ctx := t.Context()
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	call := tool.conversationCall()
	var pending harness.Work = harness.ToolWork{Calls: []harness.ToolCall{call}}
	if tool.Name == sessioncontract.HarnessAskUserQuestion {
		pending = harness.UserChoiceWork{Calls: []harness.ToolCall{call}}
	}
	completion := &HarnessModelCompletion{Message: historyBlocks([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(call)}), Pending: pending}
	if claim.Task.Kind == "" && claim.Subagent == nil {
		completion.UserText = "Start"
	}
	recorded, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, events, completion)
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

func TestHarnessChoiceWaitAndResumePostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	state := store.HarnessState(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(ref.SessionUUID)
	now := time.Now().UTC()
	asked := SessionEvent{UUID: uuid.NewString(), ExternalID: maevents.ToolUseEventID(claim.CodeSession.ExternalID, "toolu_pick", ""), EventType: "agent.custom_tool_use", CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"name":"AskUserQuestion","input":{}}`)}
	emitted := completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_pick", Name: sessioncontract.HarnessAskUserQuestion,
		Arguments: json.RawMessage(`{"questions":[{"id":"color","header":"Color","question":"Which color?","options":[{"label":"Blue"},{"label":"Green"}]},{"id":"tags","question":"Which tags?","multi_select":true,"options":[{"label":"Fast"},{"label":"Safe"}]},{"id":"notes","question":"Extra notes?"}]}`),
	}, asked)
	if !slices.ContainsFunc(emitted, func(event SessionEvent) bool {
		var status sessionStatusPayload
		return event.EventType == "session.status_idle" && json.Unmarshal(event.Payload, &status) == nil &&
			status.StopReason != nil && status.StopReason.Type == "requires_action" && slices.Contains(status.StopReason.EventIDs, asked.ExternalID)
	}) {
		t.Fatalf("missing requires_action status: %+v", emitted)
	}
	duplicate, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "duplicate-hash", time.Now().Add(time.Minute))
	if err != nil || duplicate.State != HarnessWaitingChoice || duplicate.Superseded || duplicate.Lease.Epoch != 0 {
		t.Fatalf("parked delivery was reclaimed: %+v, %v", duplicate, err)
	}
	choices, err := state.GetPendingUserChoices(ctx, thread)
	if err != nil || len(choices) != 1 || string(choices[0].ID) != asked.ExternalID || len(choices[0].Questions) != 3 || !choices[0].Questions[1].MultiSelect {
		t.Fatalf("pending choices: %+v, %v", choices, err)
	}

	answer := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_answer", EventType: "user.custom_tool_result", CreatedAt: now.Add(time.Second),
		ProcessedAt: now.Add(time.Second), ToolUseID: &asked.ExternalID,
		Payload: json.RawMessage(fmt.Sprintf(`{"custom_tool_use_id":%q,"content":[{"type":"text","text":"Red"}]}`, asked.ExternalID))}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{answer}, nil, nil, nil); !errors.Is(err, ErrSessionInputConflict) {
		t.Fatalf("invalid option: %v", err)
	}
	answer.Payload = json.RawMessage(fmt.Sprintf(`{"custom_tool_use_id":%q,"content":[{"type":"text","text":"{\"answers\":[{\"id\":\"color\",\"selected\":[\"Blue\"]},{\"id\":\"tags\",\"selected\":[\"Fast\",\"Safe\"],\"custom\":\"Quiet\"},{\"id\":\"notes\",\"selected\":[],\"custom\":\"Ship it\"}]}"}]}`, asked.ExternalID))
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{answer}, nil, nil, nil)
	if err != nil || !slices.ContainsFunc(changes.Events, func(event SessionEvent) bool { return event.EventType == "session.status_running" }) {
		t.Fatalf("accept answer: %+v, %v", changes.Events, err)
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{answer}, nil, nil, nil); !errors.Is(err, ErrSessionToolUseNotPending) {
		t.Fatalf("second answer: %v", err)
	}
	answerRef := ref
	answerRef.UUID = answer.UUID
	continuation, found, err := store.HarnessResumeWork(ctx, answerRef, HarnessChoiceResponse)
	if err != nil || !found || continuation.Ref != ref || continuation.UUID != answer.UUID {
		t.Fatalf("continuation after answer: %+v, %t, %v", continuation, found, err)
	}
	if choices, err := state.GetPendingUserChoices(ctx, thread); err != nil || len(choices) != 0 {
		t.Fatalf("choice was not cleared: %+v, %v", choices, err)
	}
	conversation := store.HarnessConversation(HarnessTurnLease{Ref: ref})
	if found, err := conversation.HasMessageID(ctx, thread, continuation.ToolUUID+":result"); err != nil || found {
		t.Fatalf("choice was appended before the model returned: %t, %v", found, err)
	}

	next := HarnessTurnDelivery{InputUUID: answer.UUID, TaskUUID: continuation.UUID, ToolUUID: continuation.ToolUUID, Kind: continuation.Kind}
	if _, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID}, "stale-hash", time.Now().Add(time.Minute)); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("old input claimed a turn after it was resumed by the answer: %v", err)
	}
	claim, err = store.ClaimHarnessTurn(ctx, ref, next, "choice-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	completeHarnessControlModel(t, store, claim, HarnessTool{CallID: "toolu_after_choice", Name: "Read", Arguments: json.RawMessage(`{}`)})
	history, err := conversation.LoadHistoryUpTo(ctx, thread, nil, nil)
	if err != nil || len(history) != 4 {
		t.Fatalf("history after answer: %+v, %v", history, err)
	}
	if result, ok := history[2].(harness.ToolResult); !ok || result.Failed || result.CallID != "toolu_pick" {
		t.Fatalf("unexpected conversation result: %+v", history[2])
	}
	if _, found, err := store.HarnessResumeWork(ctx, answerRef, HarnessChoiceResponse); err != nil || found {
		t.Fatalf("stale answer resolved after the next model committed: %t, %v", found, err)
	}
	task, phase, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || phase != "pending" || task.Ref != ref || task.Kind != HarnessToolTask || task.UUID == "" || task.UUID == answer.UUID || task.InputUUID == "" || task.InputUUID == answer.UUID {
		t.Fatalf("next tool task: %+v, %s, %v", task, phase, err)
	}
	wake := ref
	wake.UUID = task.InputUUID
	continued, found, err := store.HarnessResumeWork(ctx, wake, HarnessTurnRecovery)
	if err != nil || !found || continued != task {
		t.Fatalf("recovery after the next model committed: %+v, %t, %v", continued, found, err)
	}
}

func TestHarnessSandboxResultWakesParkedTurnPostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_slow", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 10"}`)})
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	delivery := HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}
	claim, err := store.ClaimHarnessTurn(ctx, ref, delivery, "dispatch-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	scope := SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: claim.CodeSession.ExternalID,
		ThreadID: "root", CallID: task.ToolUUID, WorkerEpoch: claim.Lease.Epoch,
	}
	call, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{
		Scope: scope, Tool: "bash", Input: []byte(`{"command":"sleep 10"}`), Timeout: time.Minute, QueueTimeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ParkHarnessTool(ctx, initial.Lease, task.ToolUUID); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale owner parked the tool: %v", err)
	}
	if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimHarnessTurn(ctx, ref, delivery, "old-input-hash", time.Now().Add(time.Minute)); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("original input reclaimed the parked tool: %v", err)
	}
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
		t.Fatalf("unfinished sandbox call woke the turn: %+v, %v", due, err)
	}
	execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET state = 'succeeded', finished_at = now() WHERE uuid = $1`, call.UUID)
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
		t.Fatalf("async sandbox tool should not wake prematurely before settlement: %+v, %v", due, err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_tool_calls SET pool = '' WHERE uuid = $1`, task.ToolUUID)
	wake := HarnessWake{Turn: ref, InputUUID: task.ToolUUID, Kind: HarnessToolResult}
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || !slices.Equal(due, []HarnessWake{wake}) {
		t.Fatalf("missing sandbox completion wake: %+v, %v", due, err)
	}
	if err := store.MarkHarnessInputPublished(ctx, wake); err != nil {
		t.Fatal(err)
	}
	if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
		t.Fatalf("already published wake: %+v, %v", due, err)
	}
	inputRef := ref
	inputRef.UUID = wake.InputUUID
	resume, found, err := store.HarnessResumeWork(ctx, inputRef, HarnessToolResult)
	if err != nil || !found || !resume.SameIdentity(task) || resume.InputUUID != wake.InputUUID || resume.WakePending {
		t.Fatalf("resolve sandbox result: %+v, %t, %v", resume, found, err)
	}
	delivery.InputUUID = wake.InputUUID
	resumed, err := store.ClaimHarnessTurn(ctx, ref, delivery, "resumed-hash", time.Now().Add(time.Minute))
	if err != nil || resumed.Lease.Epoch <= claim.Lease.Epoch {
		t.Fatalf("recover tool under a new lease: %+v, %v", resumed, err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, resumed.Lease, task.ToolUUID, sessioncontract.HarnessToolResult{Text: "done"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.HarnessResumeWork(ctx, inputRef, HarnessToolResult); err != nil || found {
		t.Fatalf("completed tool input remained active: %v", err)
	}
	continuation, state, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || state != "pending" || !continuation.WakePending || continuation.Kind != HarnessModelTask || continuation.InputUUID == wake.InputUUID {
		t.Fatalf("missing model recovery: %+v %v", continuation, err)
	}
	inputRef.UUID = continuation.InputUUID
	if current, found, err := store.HarnessResumeWork(ctx, inputRef, HarnessTurnRecovery); err != nil || !found || current != continuation {
		t.Fatalf("resolve next model: %+v %v", current, err)
	}
}

func TestHarnessApprovalWaitAndResumePostgres(t *testing.T) {
	for _, decision := range []string{"deny", "allow"} {
		t.Run(decision, func(t *testing.T) {
			ctx, _, store, claim := newHarnessControlTurn(t)
			ref := claim.Lease.Ref
			now := time.Now().UTC()
			call := harness.ToolCall{ID: "toolu_bash", Name: "Bash", Arguments: `{"command":"echo ok"}`}
			use := SessionEvent{UUID: uuid.NewString(), ExternalID: maevents.ToolUseEventID(claim.CodeSession.ExternalID, string(call.ID), ""), EventType: "agent.tool_use", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"name":"bash","evaluated_permission":"ask"}`)}
			if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
				t.Fatal(err)
			}
			stored, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{use}, &HarnessModelCompletion{
				UserText: "Start", Message: historyBlocks([]harness.
						AssistantBlock{harness.
						ToolCallAssistantBlock(call)}), Pending: harness.ApprovalWork{Calls: []harness.ToolCall{call}, ApprovalIDs: []harness.ToolCallID{call.ID}}})
			if err != nil || !slices.ContainsFunc(stored, func(e SessionEvent) bool { return e.EventType == "session.status_idle" }) {
				t.Fatalf("park: %v, %v", stored, err)
			}
			task, state, err := store.HarnessTurnTask(ctx, ref)
			if err != nil || state != HarnessWaitingChoice {
				t.Fatalf("state %q: %v", state, err)
			}
			if _, err := store.ActiveHarnessTool(ctx, ref, task.UUID, claim.Lease.Epoch); !errors.Is(err, ErrNotFound) {
				t.Fatalf("tool available before approval: %v", err)
			}
			wrong := "sevt_wrong"
			confirmation := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_confirm", EventType: "user.tool_confirmation", CreatedAt: now.Add(time.Second), ToolUseID: &wrong,
				Payload: json.RawMessage(fmt.Sprintf(`{"result":%q,"tool_use_id":%q,"deny_message":"Use a different command"}`, decision, use.ExternalID))}
			appendConfirmation := func() error {
				_, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{confirmation}, nil, nil, nil)
				return err
			}
			if err := appendConfirmation(); err == nil {
				t.Fatal("accepted unrelated confirmation")
			}
			confirmation.ToolUseID = &use.ExternalID
			confirmedChanges, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{confirmation}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			confirmIdx := slices.IndexFunc(confirmedChanges.Events, func(e SessionEvent) bool { return e.EventType == "user.tool_confirmation" })
			runningIdx := slices.IndexFunc(confirmedChanges.Events, func(e SessionEvent) bool { return e.EventType == "session.status_running" })
			if confirmIdx < 0 || runningIdx < 0 || confirmIdx > runningIdx {
				t.Fatalf("confirmation must precede session.status_running: %+v", confirmedChanges.Events)
			}
			if err := appendConfirmation(); err == nil {
				t.Fatal("accepted duplicate confirmation")
			}
			resume := ref
			resume.UUID = confirmation.UUID
			next, found, err := store.HarnessResumeWork(ctx, resume, HarnessChoiceResponse)
			if err != nil || !found || next != task {
				t.Fatalf("resume: %+v, %v", next, err)
			}
			delivery := HarnessTurnDelivery{InputUUID: resume.UUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}
			active, err := store.ClaimHarnessTurn(ctx, ref, delivery, "confirmed-hash", time.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			tool, err := store.ActiveHarnessTool(ctx, ref, task.UUID, active.Lease.Epoch)
			if err != nil || tool.Decision != decision || (decision == "deny" && tool.DenyMessage != "Use a different command") || tool.CallID != string(call.ID) {
				t.Fatalf("decision: %+v, %v", tool, err)
			}
		})
	}
}

func TestHarnessMultiToolApprovalsAndChoicesPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	now := time.Now().UTC()
	readCall := harness.ToolCall{ID: "toolu_read", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}
	bashCall := harness.ToolCall{ID: "toolu_bash", Name: "Bash", Arguments: `{"command":"echo ok"}`}
	askCall := harness.ToolCall{ID: "toolu_ask", Name: sessioncontract.HarnessAskUserQuestion,
		Arguments: `{"questions":[{"id":"env","question":"Target env?","options":[{"label":"Staging"},{"label":"Prod"}]}]}`}
	bashUseID := maevents.ToolUseEventID(claim.CodeSession.ExternalID, string(bashCall.ID), "")
	askUseID := maevents.ToolUseEventID(claim.CodeSession.ExternalID, string(askCall.ID), "")
	events := []SessionEvent{
		{UUID: uuid.NewString(), ExternalID: maevents.ToolUseEventID(claim.CodeSession.ExternalID, string(readCall.ID), ""), EventType: "agent.tool_use", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"name":"read","evaluated_permission":"allow"}`)},
		{UUID: uuid.NewString(), ExternalID: bashUseID, EventType: "agent.tool_use", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"name":"bash","evaluated_permission":"ask"}`)},
		{UUID: uuid.NewString(), ExternalID: askUseID, EventType: "agent.custom_tool_use", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"name":"AskUserQuestion","input":{}}`)},
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, events, &HarnessModelCompletion{
		UserText: "Start",
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(readCall), harness.ToolCallAssistantBlock(bashCall), harness.
			ToolCallAssistantBlock(askCall)}),

		Pending: harness.UserChoiceWork{Calls: []harness.ToolCall{readCall, bashCall, askCall}, ApprovalIDs: []harness.ToolCallID{bashCall.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(stored, func(event SessionEvent) bool {
		var status sessionStatusPayload
		return event.EventType == "session.status_idle" && json.Unmarshal(event.Payload, &status) == nil &&
			status.StopReason != nil && status.StopReason.Type == "requires_action" &&
			slices.Contains(status.StopReason.EventIDs, bashUseID) && slices.Contains(status.StopReason.EventIDs, askUseID)
	}) {
		t.Fatalf("missing multi-tool requires_action event IDs: %+v", stored)
	}

	confirm := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_confirm_bash", EventType: "user.tool_confirmation",
		CreatedAt: now.Add(time.Second), ToolUseID: &bashUseID,
		Payload: json.RawMessage(fmt.Sprintf(`{"result":"deny","tool_use_id":%q,"deny_message":"Skip bash"}`, bashUseID))}
	firstChange, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{confirm}, nil, nil, nil)
	if err != nil || slices.ContainsFunc(firstChange.Events, func(e SessionEvent) bool { return e.EventType == "session.status_running" }) {
		t.Fatalf("resumed before question was answered: %+v, %v", firstChange.Events, err)
	}
	if _, state, err := store.HarnessTurnTask(ctx, ref); err != nil || state != HarnessWaitingChoice {
		t.Fatalf("state after partial resolution = %q, %v", state, err)
	}

	answer := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_answer_env", EventType: "user.custom_tool_result",
		CreatedAt: now.Add(2 * time.Second), ProcessedAt: now.Add(2 * time.Second), ToolUseID: &askUseID,
		Payload: json.RawMessage(fmt.Sprintf(`{"custom_tool_use_id":%q,"content":[{"type":"text","text":"Staging"}]}`, askUseID))}
	secondChange, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{answer}, nil, nil, nil)
	answerIdx := slices.IndexFunc(secondChange.Events, func(e SessionEvent) bool { return e.EventType == "user.custom_tool_result" })
	runningIdx := slices.IndexFunc(secondChange.Events, func(e SessionEvent) bool { return e.EventType == "session.status_running" })
	if err != nil || answerIdx < 0 || runningIdx < 0 || answerIdx > runningIdx {
		t.Fatalf("final action must precede session.status_running: %+v, %v", secondChange.Events, err)
	}
	queued, err := store.ListDispatchableHarnessToolExecutions(ctx, 10)
	if err != nil || len(queued) != 1 || queued[0].CallID != string(readCall.ID) || queued[0].Pool != sessioncontract.HarnessToolPoolSandbox {
		t.Fatalf("dispatchable tools after approval = %+v, %v", queued, err)
	}
	resumeRef := ref
	resumeRef.UUID = answer.UUID
	next, found, err := store.HarnessResumeWork(ctx, resumeRef, HarnessChoiceResponse)
	if err != nil || !found || next.Kind != HarnessToolTask {
		t.Fatalf("resumed task = %+v, %t, %v", next, found, err)
	}
	bashClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: answer.UUID, TaskUUID: next.UUID, ToolUUID: next.ToolUUID, Kind: next.Kind}, "bash-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	bashTool, err := store.ActiveHarnessTool(ctx, ref, bashClaim.Task.UUID, bashClaim.Lease.Epoch)
	if err != nil || bashTool.CallID != string(bashCall.ID) || bashTool.Decision != "deny" || bashTool.DenyMessage != "Skip bash" {
		t.Fatalf("first resumed inline denied tool = %+v, %v", bashTool, err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, bashClaim.Lease, bashTool.UUID, sessioncontract.HarnessToolResult{Text: "Skip bash", Failed: true}, nil); err != nil {
		t.Fatal(err)
	}
	readTask, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || readTask.Kind != HarnessToolTask {
		t.Fatalf("second tool task = %+v, %v", readTask, err)
	}
	readClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: answer.UUID, TaskUUID: readTask.UUID, ToolUUID: readTask.ToolUUID, Kind: readTask.Kind}, "read-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	readTool, err := store.ActiveHarnessTool(ctx, ref, readClaim.Task.UUID, readClaim.Lease.Epoch)
	if err != nil || readTool.CallID != string(readCall.ID) {
		t.Fatalf("second resumed async tool = %+v, %v", readTool, err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, readClaim.Lease, readTool.UUID, sessioncontract.HarnessToolResult{Text: "file-a"}, nil); err != nil {
		t.Fatal(err)
	}
	modelTask, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || modelTask.Kind != HarnessModelTask {
		t.Fatalf("expected model continuation after skipping already-answered choice: %+v, %v", modelTask, err)
	}
}

func TestHarnessMissingApprovalEventRollsBackPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	now := time.Now().UTC()
	readCall := harness.ToolCall{ID: "toolu_read_only", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}
	bashCall := harness.ToolCall{ID: "toolu_bash_missing", Name: "Bash", Arguments: `{"command":"rm -rf /tmp/x"}`}
	readEvent := SessionEvent{
		UUID: uuid.NewString(), ExternalID: maevents.ToolUseEventID(claim.CodeSession.ExternalID, string(readCall.ID), ""),
		EventType: "agent.tool_use", CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"name":"read","evaluated_permission":"allow"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{readEvent}, &HarnessModelCompletion{
		UserText: "Start",
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(readCall), harness.ToolCallAssistantBlock(bashCall)}),

		Pending: harness.ApprovalWork{Calls: []harness.ToolCall{readCall, bashCall}, ApprovalIDs: []harness.ToolCallID{bashCall.ID}},
	})
	if !errors.Is(err, ErrInvalidState) {
		t.Fatalf("missing approval event error = %v, want ErrInvalidState", err)
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "running" {
		t.Fatalf("turn state after rollback = %q, %v", state, err)
	}
	history, err := store.HarnessConversation(claim.Lease).LoadHistoryUpTo(ctx, harness.ThreadID(ref.SessionUUID), nil, nil)
	if err != nil || len(history) != 0 {
		t.Fatalf("history after rollback = %+v, %v", history, err)
	}
	var toolRows int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM harness_tool_calls WHERE session_uuid = $1`, ref.SessionUUID).Scan(&toolRows); err != nil || toolRows != 0 {
		t.Fatalf("tool rows after rollback = %d, %v", toolRows, err)
	}
}

func TestHarnessSubagentApprovalCrossPostAndResumePostgres(t *testing.T) {
	ctx, _, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	child := startInterruptTestSubagent(t, store, parent)
	if child.Subagent == nil {
		t.Fatal("subagent checkpoint has no thread")
	}
	now := time.Now().UTC()
	bashCall := harness.ToolCall{ID: "toolu_child_bash", Name: "Bash", Arguments: `{"command":"printf ok"}`}
	threadEventID := maevents.ToolUseEventID(child.CodeSession.ExternalID, string(bashCall.ID), child.Subagent.ExternalID)
	primaryEventID := maevents.DerivedPrimarySessionEventID(child.CodeSession.ExternalID, threadEventID, "agent.tool_use")
	childToolEvent := SessionEvent{
		UUID: uuid.NewString(), ExternalID: threadEventID, EventType: "agent.tool_use",
		ThreadExternalID: &child.Subagent.ExternalID, CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"id":"` + threadEventID + `","type":"agent.tool_use","name":"bash","evaluated_permission":"ask","evaluation":{"type":"always_ask"}}`),
	}
	crossPostedEvent := SessionEvent{
		UUID: uuid.NewString(), ExternalID: primaryEventID, EventType: "agent.tool_use",
		StatusThreadID: child.Subagent.ExternalID, CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"id":"` + primaryEventID + `","type":"agent.tool_use","name":"bash","session_thread_id":"` + child.Subagent.ExternalID + `","original_event_id":"` + threadEventID + `","evaluated_permission":"ask","evaluation":{"type":"always_ask"}}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	emitted, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, []SessionEvent{childToolEvent, crossPostedEvent}, &HarnessModelCompletion{
		UserText: "Run bash",
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(bashCall)}),

		Pending: harness.ApprovalWork{Calls: []harness.ToolCall{bashCall}, ApprovalIDs: []harness.ToolCallID{bashCall.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(emitted, func(event SessionEvent) bool {
		if event.EventType != "session.thread_status_idle" {
			return false
		}
		var status sessionStatusPayload
		return json.Unmarshal(event.Payload, &status) == nil &&
			status.SessionThreadID == child.Subagent.ExternalID &&
			status.StopReason != nil && status.StopReason.Type == "requires_action" &&
			slices.Equal(status.StopReason.EventIDs, []string{primaryEventID})
	}) {
		t.Fatalf("missing child requires_action idle with cross-posted event_id %s: %+v", primaryEventID, emitted)
	}
	if state, err := store.HarnessTurnState(ctx, child.Lease.Ref); err != nil || state != HarnessWaitingChoice {
		t.Fatalf("child state = %q, %v; want waiting_choice", state, err)
	}

	confirm := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_child_confirm", EventType: "user.tool_confirmation",
		ToolUseID: new(primaryEventID), CreatedAt: now.Add(time.Second),
		Payload: json.RawMessage(fmt.Sprintf(`{"type":"user.tool_confirmation","tool_use_id":%q,"result":"allow"}`, primaryEventID)),
	}
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{confirm}, nil, nil, nil)
	if err != nil {
		t.Fatalf("subagent confirmation without session_thread_id failed: %v", err)
	}
	if !slices.ContainsFunc(changes.Events, func(event SessionEvent) bool {
		return event.EventType == "user.tool_confirmation" && !event.CrossPostedCopy && event.ExternalID == confirm.ExternalID && event.TargetThreadUUID == child.Subagent.UUID && event.ThreadExternalID != nil && *event.ThreadExternalID != child.Subagent.ExternalID
	}) {
		t.Fatalf("confirmation missing primary thread copy: %+v", changes.Events)
	}
	if !slices.ContainsFunc(changes.Events, func(event SessionEvent) bool {
		return event.EventType == "user.tool_confirmation" && event.CrossPostedCopy && event.ExternalID != confirm.ExternalID && event.ThreadExternalID != nil && *event.ThreadExternalID == child.Subagent.ExternalID
	}) {
		t.Fatalf("confirmation was not routed to child thread %s: %+v", child.Subagent.ExternalID, changes.Events)
	}
	if !slices.ContainsFunc(changes.Events, func(event SessionEvent) bool {
		if event.EventType != "session.thread_status_running" {
			return false
		}
		var status sessionStatusPayload
		return json.Unmarshal(event.Payload, &status) == nil && status.SessionThreadID == child.Subagent.ExternalID
	}) {
		t.Fatalf("child thread did not resume running after confirmation: %+v", changes.Events)
	}
	resumeRef := child.Lease.Ref
	resumeRef.UUID = confirm.UUID
	next, found, err := store.HarnessResumeWork(ctx, resumeRef, HarnessChoiceResponse)
	if err != nil || !found || next.Kind != HarnessToolTask {
		t.Fatalf("child resumed task = %+v, %t, %v", next, found, err)
	}
	resumedClaim, err := store.ClaimHarnessTurn(ctx, child.Lease.Ref, HarnessTurnDelivery{
		InputUUID: confirm.UUID, TaskUUID: next.UUID, ToolUUID: next.ToolUUID, Kind: next.Kind,
	}, "child-resume-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	tool, err := store.ActiveHarnessTool(ctx, child.Lease.Ref, resumedClaim.Task.UUID, resumedClaim.Lease.Epoch)
	if err != nil || tool.CallID != string(bashCall.ID) || tool.Decision != "allow" {
		t.Fatalf("approved child tool = %+v, %v", tool, err)
	}
}

func TestHarnessDrainsPreserveModelFailuresPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	mapper := NewCloudHarnessMapper(store.mapperDB)
	failures := 0
	for i, phase := range []HarnessModelPhase{HarnessModelError, HarnessModelDrained, HarnessModelError, HarnessModelDrained, HarnessModelDrained, HarnessModelDrained, HarnessModelError} {
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, phase, nil, nil); err != nil {
			t.Fatal(err)
		}
		if phase == HarnessModelError {
			failures++
		}
		row, found, err := mapper.Find(ctx, ref.normalized())
		if err != nil || !found || row.Attempts != failures {
			t.Fatalf("step %d attempts=%d want=%d found=%t err=%v", i, row.Attempts, failures, found, err)
		}
		if failures == HarnessModelAttempts {
			if row.State != "failed" {
				t.Fatalf("expected exhaustion, got %s", row.State)
			}
			return
		}
		if row.State != "pending" {
			t.Fatalf("step %d state=%s", i, row.State)
		}
		old := claim
		claim, err = store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: *row.ResumeInputUUID}, "next-hash", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.RecordHarnessModelEvents(ctx, old.Lease, old.CodeSession, HarnessModelDrained, nil, nil); !errors.Is(err, ErrWorkerEpochMismatch) {
			t.Fatalf("stale drain accepted: %v", err)
		}
	}
	t.Fatal("real model failures did not exhaust retries")
}

func TestHarnessModelTimeoutWakePostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_once", Name: "Read", Arguments: json.RawMessage(`{"file_path":"/tmp/a"}`)})
	tool := claimNextHarnessTask(t, store, ref, HarnessToolTask)
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, tool.Lease, tool.Task.ToolUUID, sessioncontract.HarnessToolResult{Text: "done"}, nil); err != nil {
		t.Fatal(err)
	}
	model := claimNextHarnessTask(t, store, ref, HarnessModelTask)
	if _, err := store.RecordHarnessModelEvents(ctx, model.Lease, model.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, model.Lease, model.CodeSession, HarnessModelError, nil, nil); err != nil {
		t.Fatal(err)
	}
	row, found, err := NewCloudHarnessMapper(store.mapperDB).Find(ctx, ref.normalized())
	if err != nil || !found || !row.WakePending || row.State != "pending" || row.ResumeInputUUID == nil || *row.ResumeInputUUID == model.Task.InputUUID {
		t.Fatalf("timeout lost new wake: pending=%v state=%s err=%v", row.WakePending, row.State, err)
	}
	stale := ref
	stale.UUID = model.Task.InputUUID
	if _, ok, err := store.HarnessResumeWork(ctx, stale, HarnessTurnRecovery); err != nil || ok {
		t.Fatalf("stale resume accepted: %v", err)
	}
	next := claimNextHarnessTask(t, store, ref, HarnessModelTask)
	if next.StepNumber != model.StepNumber || next.Task.UUID != model.Task.UUID || next.Lease.Epoch <= model.Lease.Epoch {
		t.Fatal("recovered wrong step")
	}
	if count, err := store.HarnessExecutionToolCount(ctx, next.Lease); err != nil || count != 1 {
		t.Fatalf("tool count %d: %v", count, err)
	}
}

func TestHarnessOrphanWakePostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	check := func(want int64) {
		t.Helper()
		if n, err := store.RepairPendingHarnessWakes(ctx, 64); err != nil || n != want {
			t.Fatalf("repair returned %d want %d: %v", n, want, err)
		}
	}
	check(0)
	if err := store.ReleaseHarnessTurn(ctx, claim.Lease); err != nil {
		t.Fatal(err)
	}
	check(0)
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkHarnessInputPublished(ctx, HarnessWake{Turn: ref, InputUUID: task.InputUUID, Kind: HarnessTurnRecovery}); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET llm_retry=jsonb_build_object('next_dispatch_at',NOW()+interval '1 hour') WHERE session_uuid=$1`, ref.SessionUUID)
	check(0)
	execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET llm_retry=NULL WHERE session_uuid=$1`, ref.SessionUUID)
	check(0)
	check(0)
	before, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || before.InputUUID != task.InputUUID {
		t.Fatalf("in-flight input replaced: %+v %v", before, err)
	}
	if ready, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(ready) != 0 {
		t.Fatalf("early wake %v %v", ready, err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET recovery_check_at=NOW()-interval '1 second' WHERE session_uuid=$1`, ref.SessionUUID)
	check(1)
	check(0)
	ready, err := store.ListReadyHarnessInputs(ctx, 64)
	if err != nil || len(ready) != 1 || ready[0].InputUUID == task.InputUUID || ready[0].Kind != HarnessTurnRecovery {
		t.Fatalf("missing fresh identity %v %v", ready, err)
	}
	next := claimNextHarnessTask(t, store, ref, task.Kind)
	check(0)
	if _, err = store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ready[0].InputUUID}, "duplicate", time.Now().Add(time.Minute)); err == nil {
		t.Fatal("double claim")
	}
	if err = store.ReleaseHarnessTurn(ctx, next.Lease); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `DELETE FROM harness_thread_wakes WHERE session_uuid=$1`, ref.SessionUUID)
	execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET execution_state='interrupted' WHERE session_uuid=$1`, ref.SessionUUID)
	check(0)
}

func TestRecordHarnessModelEventsIdleUsageIncludesCurrentTurnTokensPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	inputTokens := int64(237)
	outputTokens := int64(40)
	cacheReadTokens := int64(3328)
	cache5mTokens := int64(12)
	msg := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_usage_msg",
		EventType:   "agent.message",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"done"}]}`),
	}
	end := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_usage_end",
		EventType:   "span.model_request_end",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"type":"span.model_request_end","model_usage":{"input_tokens":237,"output_tokens":40,"cache_read_input_tokens":3328,"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":0}}}`),
		UsageIncrement: &SessionUsageIncrement{
			InputTokens:                &inputTokens,
			OutputTokens:               &outputTokens,
			CacheReadInputTokens:       &cacheReadTokens,
			CacheCreation5mInputTokens: &cache5mTokens,
		},
	}
	completion := &HarnessModelCompletion{
		UserText: "Start",
		Message:  historyAssistant("done"),
	}
	emitted, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{msg, end}, completion)
	if err != nil {
		t.Fatal(err)
	}
	var usageEvent *SessionEvent
	for i := range emitted {
		if emitted[i].EventType == "session.usage" {
			usageEvent = &emitted[i]
			break
		}
	}
	if usageEvent == nil {
		t.Fatalf("missing session.usage event in emitted events: %+v", emitted)
	}
	var decoded struct {
		Usage struct {
			InputTokens          int64 `json:"input_tokens"`
			OutputTokens         int64 `json:"output_tokens"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
			CacheCreation        struct {
				Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(usageEvent.Payload, &decoded); err != nil {
		t.Fatalf("decode session.usage: %v (%s)", err, usageEvent.Payload)
	}
	if decoded.Usage.InputTokens != 237 || decoded.Usage.OutputTokens != 40 || decoded.Usage.CacheReadInputTokens != 3328 || decoded.Usage.CacheCreation.Ephemeral5mInputTokens != 12 {
		t.Fatalf("session.usage mismatch: %+v", decoded.Usage)
	}
	totals, err := store.SumSessionUsageTotals(ctx, claim.Lease.Ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if totals.InputTokens != decoded.Usage.InputTokens || totals.OutputTokens != decoded.Usage.OutputTokens || totals.CacheReadInputTokens != decoded.Usage.CacheReadInputTokens || totals.CacheWrite5mTokens != decoded.Usage.CacheCreation.Ephemeral5mInputTokens {
		t.Fatalf("totals %+v != session.usage %+v", totals, decoded.Usage)
	}
	var storedRaw []byte
	if err := database.QueryRowContext(ctx, `SELECT usage FROM sessions WHERE uuid = $1`, claim.Lease.Ref.SessionUUID).Scan(&storedRaw); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		InputTokens          int64 `json:"input_tokens"`
		OutputTokens         int64 `json:"output_tokens"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
		CacheCreation        struct {
			Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
		} `json:"cache_creation"`
	}
	if err := json.Unmarshal(storedRaw, &stored); err != nil {
		t.Fatalf("decode sessions.usage: %v (%s)", err, storedRaw)
	}
	if stored.InputTokens != 237 || stored.OutputTokens != 40 || stored.CacheReadInputTokens != 3328 || stored.CacheCreation.Ephemeral5mInputTokens != 12 {
		t.Fatalf("sessions.usage lost tokens: %+v", stored)
	}
}
