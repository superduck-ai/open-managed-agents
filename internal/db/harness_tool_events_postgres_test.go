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

func TestResolveHarnessToolEventScopePostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	now := time.Now().UTC()

	rootCall := SandboxToolCall{
		UUID: uuid.NewString(), OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
		CodeSessionUUID: claim.CodeSession.UUID, ExternalID: uuid.NewString(), ThreadID: "root",
		ToolName: "bash", Attempt: 1, State: "succeeded", FinishedAt: &now,
	}
	event, ok, err := store.ResolveHarnessToolEvent(ctx, rootCall)
	if err != nil || !ok {
		t.Fatalf("root tool event scope = (%+v, %t, %v)", event, ok, err)
	}
	if event.SessionUUID != ref.SessionUUID || event.ThreadUUID != ref.SessionUUID || event.CallUUID != rootCall.UUID || event.ToolUUID != rootCall.ExternalID || event.Kind != HarnessToolEventKindTerminal {
		t.Fatalf("unexpected root event: %+v", event)
	}

	childThreadUUID := uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
  VALUES ($1, 'sthr_child_ev', $2, $3, $4, $5, '{}', 'running')`, childThreadUUID, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, harnessControlSessionID)
	childCall := rootCall
	childCall.ThreadID = "sthr_child_ev"
	childEvent, ok, err := store.ResolveHarnessToolEvent(ctx, childCall)
	if err != nil || !ok || childEvent.ThreadUUID != childThreadUUID {
		t.Fatalf("child tool event scope = (%+v, %t, %v), want thread=%s", childEvent, ok, err, childThreadUUID)
	}

	nonHarnessCodeID := seedClaimCodeSession(t, ctx, database, 2, "brain", "running")
	var nonHarnessCodeUUID string
	if err := database.QueryRowContext(ctx, `SELECT uuid FROM code_sessions WHERE external_id = $1`, nonHarnessCodeID).Scan(&nonHarnessCodeUUID); err != nil {
		t.Fatal(err)
	}
	nonHarnessCall := rootCall
	nonHarnessCall.CodeSessionUUID = nonHarnessCodeUUID
	if _, ok, err := store.ResolveHarnessToolEvent(ctx, nonHarnessCall); err != nil || ok {
		t.Fatalf("non-cloud_harness call resolved unexpectedly: ok=%t err=%v", ok, err)
	}
}

func TestSettleWaitingHarnessToolTransitionsAndIdempotencyPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_slow_ev", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 3"}`)})
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	delivery := HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}
	claim, err := store.ClaimHarnessTurn(ctx, ref, delivery, "ev-dispatch-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	event := HarnessToolEvent{
		Kind: HarnessToolEventKindTerminal, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
		SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID, CodeSessionUUID: claim.CodeSession.UUID,
		CallUUID: uuid.NewString(), ToolUUID: task.ToolUUID, ToolName: "bash", State: "succeeded",
	}

	runningReady, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || runningReady.Status != HarnessToolEventReady || runningReady.Turn != ref || runningReady.Tool.CallID != "toolu_slow_ev" {
		t.Fatalf("running async tool inspection = (%+v, %v), want ready", runningReady, err)
	}

	if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
		t.Fatal(err)
	}

	ready, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || ready.Status != HarnessToolEventReady || ready.Turn != ref || ready.Tool.CallID != "toolu_slow_ev" {
		t.Fatalf("parked tool inspection = (%+v, %v)", ready, err)
	}

	now := time.Now().UTC()
	publicEvent := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_tool_result_ev", EventType: "agent.tool_result",
		Payload:   json.RawMessage(`{"type":"agent.tool_result","content":[{"type":"text","text":"ok"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	settlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ready.Turn, task.ToolUUID, sessioncontract.HarnessToolResult{Text: "ok"}, []SessionEvent{publicEvent})
	if err != nil || settlement.Status != HarnessToolEventSettled || settlement.Wake == nil || len(settlement.Events) != 1 {
		t.Fatalf("settlement = (%+v, %v)", settlement, err)
	}
	wantWake := HarnessWake{Turn: ref, InputUUID: task.ToolUUID, Kind: HarnessToolResult}
	if *settlement.Wake != wantWake {
		t.Fatalf("wake = %+v, want %+v", *settlement.Wake, wantWake)
	}

	needsWake, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || needsWake.Status != HarnessToolEventNeedsWake || needsWake.Wake == nil || *needsWake.Wake != wantWake {
		t.Fatalf("post-commit inspection = (%+v, %v), want needs_wake", needsWake, err)
	}
	if err := store.MarkHarnessInputPublished(ctx, wantWake); err != nil {
		t.Fatal(err)
	}
	ignored, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || ignored.Status != HarnessToolEventIgnored {
		t.Fatalf("post-publish inspection = (%+v, %v), want ignored", ignored, err)
	}

	resumeRef := ref
	resumeRef.UUID = task.ToolUUID
	resumeTask, found, err := store.HarnessResumeWork(ctx, resumeRef, HarnessToolResult)
	if err != nil || !found || resumeTask.Kind != HarnessModelTask || resumeTask.ToolUUID != task.ToolUUID {
		t.Fatalf("resume work after event settlement = (%+v, %t, %v), want model task", resumeTask, found, err)
	}
	resumed, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		InputUUID: task.ToolUUID, TaskUUID: resumeTask.UUID, ToolUUID: resumeTask.ToolUUID, Kind: resumeTask.Kind,
	}, "ev-model-hash", time.Now().Add(time.Minute))
	if err != nil || resumed.Task.Kind != HarnessModelTask {
		t.Fatalf("claim model continuation = (%+v, %v)", resumed, err)
	}
}

func TestSettleWaitingHarnessToolMultiToolAndSubagentAndCompactionPostgres(t *testing.T) {
	t.Run("fans in parallel async tools without premature wake", func(t *testing.T) {
		ctx, _, store, initial := newHarnessControlTurn(t)
		ref := initial.Lease.Ref
		firstCall := harness.ToolCall{ID: "toolu_1", Name: "Bash", Arguments: `{"command":"echo 1"}`}
		secondCall := harness.ToolCall{ID: "toolu_2", Name: "Bash", Arguments: `{"command":"echo 2"}`}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			UserText: "Start", Message: harness.AssistantMessage{Calls: []harness.ToolCall{firstCall, secondCall}},
			Pending: harness.ToolWork{Calls: []harness.ToolCall{firstCall, secondCall}},
		}); err != nil {
			t.Fatal(err)
		}
		tools, err := store.ListHarnessTools(ctx, ref)
		if err != nil || len(tools) != 2 {
			t.Fatalf("tools = (%+v, %v)", tools, err)
		}
		task, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "multi-1", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
			t.Fatal(err)
		}
		firstSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[1].UUID, sessioncontract.HarnessToolResult{Text: "2"}, nil)
		if err != nil || firstSettlement.Status != HarnessToolEventSettled || firstSettlement.Wake != nil {
			t.Fatalf("first out-of-order settlement = (%+v, %v), want settled without wake", firstSettlement, err)
		}
		if _, state, err := store.HarnessTurnTask(ctx, ref); err != nil || state != HarnessWaitingTool {
			t.Fatalf("state after partial batch = (%q, %v), want waiting_tool", state, err)
		}
		secondSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[0].UUID, sessioncontract.HarnessToolResult{Text: "1"}, nil)
		if err != nil || secondSettlement.Status != HarnessToolEventSettled || secondSettlement.Wake == nil {
			t.Fatalf("final batch settlement = (%+v, %v), want settled with wake", secondSettlement, err)
		}
		nextTask, state, err := store.HarnessTurnTask(ctx, ref)
		if err != nil || state != "pending" || nextTask.Kind != HarnessModelTask {
			t.Fatalf("next task after parallel fan-in = (%+v, %q, %v), want model pending", nextTask, state, err)
		}
	})

	t.Run("parks in waiting_subagent without wake when subagent still running", func(t *testing.T) {
		ctx, _, store, initial := newHarnessControlTurn(t)
		ref := initial.Lease.Ref
		delegateCall := harness.ToolCall{ID: "toolu_delegate", Name: "Agent", Arguments: `{"prompt":"work"}`}
		bashCall := harness.ToolCall{ID: "toolu_bash_mix", Name: "Bash", Arguments: `{"command":"sleep 3"}`}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			UserText: "Start", Message: harness.AssistantMessage{Calls: []harness.ToolCall{delegateCall, bashCall}},
			Pending: harness.ToolWork{Calls: []harness.ToolCall{delegateCall, bashCall}},
		}); err != nil {
			t.Fatal(err)
		}
		firstTask, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		firstClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: firstTask.UUID, ToolUUID: firstTask.ToolUUID, Kind: firstTask.Kind}, "mix-1", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		delegateTool, err := store.ActiveHarnessTool(ctx, ref, firstClaim.Task.UUID, firstClaim.Lease.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StartHarnessSubagent(ctx, firstClaim.Lease, firstClaim.CodeSession, delegateTool, HarnessDelegation{
			AgentSnapshot: json.RawMessage(`{"name":"helper"}`), Prompt: "work",
		}); err != nil {
			t.Fatal(err)
		}
		bashTask, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		bashClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: bashTask.UUID, ToolUUID: bashTask.ToolUUID, Kind: bashTask.Kind}, "mix-2", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ParkHarnessTool(ctx, bashClaim.Lease, bashTask.ToolUUID); err != nil {
			t.Fatal(err)
		}
		settlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, bashTask.ToolUUID, sessioncontract.HarnessToolResult{Text: "done"}, nil)
		if err != nil || settlement.Status != HarnessToolEventSettled || settlement.Wake != nil {
			t.Fatalf("mixed subagent settlement = (%+v, %v), want settled with nil wake", settlement, err)
		}
		nextTask, state, err := store.HarnessTurnTask(ctx, ref)
		if err != nil || state != HarnessWaitingSubagent || nextTask.Kind != HarnessSubagentTask {
			t.Fatalf("state after mixed tool = (%+v, %q, %v), want waiting_subagent", nextTask, state, err)
		}
		if due, err := store.ListReadyHarnessInputs(ctx, 64); err != nil || len(due) != 0 {
			t.Fatalf("waiting_subagent should have no pending wakes: %+v, %v", due, err)
		}
	})

	t.Run("resumes compaction when compact_after_tools is set", func(t *testing.T) {
		ctx, database, store, initial := newHarnessControlTurn(t)
		ref := initial.Lease.Ref
		completeHarnessControlModel(t, store, initial, HarnessTool{CallID: "toolu_cmp", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 3"}`)})
		task, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "cmp-1", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET execution = execution || '{"compact_after_tools":true,"pre_compaction_tokens":95000}'::jsonb WHERE session_uuid = $1 AND thread_uuid = $2`, ref.SessionUUID, ref.ThreadUUID)
		if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
			t.Fatal(err)
		}
		settlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, task.ToolUUID, sessioncontract.HarnessToolResult{Text: "compact-ok"}, nil)
		if err != nil || settlement.Status != HarnessToolEventSettled || settlement.Wake == nil {
			t.Fatalf("compaction settlement = (%+v, %v)", settlement, err)
		}
		nextTask, state, err := store.HarnessTurnTask(ctx, ref)
		if err != nil || state != "pending" || nextTask.Kind != HarnessCompactionTask {
			t.Fatalf("next task = (%+v, %q, %v), want compaction pending", nextTask, state, err)
		}
	})
}
