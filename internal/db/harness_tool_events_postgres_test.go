//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

func parkedMixedTools(t *testing.T) (*DB, HarnessTurnRef, []HarnessTool) {
	t.Helper()
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	calls := []harness.ToolCall{
		{ID: "toolu_a", Name: "Read", Arguments: `{"file_path":"a"}`},
		{ID: "toolu_b", Name: "web_search", Arguments: `{"query":"topic"}`},
		{ID: "toolu_c", Name: "Read", Arguments: `{"file_path":"c"}`},
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "mixed", Message: toolCallAssistantMessage(calls...), Pending: harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}
	tools, err := store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 3 {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
	}, "mixed", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
		t.Fatal(err)
	}
	return store, ref, tools
}
func TestMixedToolEventDuringPendingWakePostgres(t *testing.T) {
	ctx := t.Context()
	store, ref, tools := parkedMixedTools(t)
	event := HarnessToolEvent{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID,
		SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID, ToolUUID: tools[2].UUID,
	}
	before, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || before.Status != HarnessToolEventReady {
		t.Fatalf("C before A = %+v, %v", before, err)
	}
	settle := func(toolUUID, text string) HarnessToolEventSettlement {
		t.Helper()
		got, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, toolUUID, sessioncontract.HarnessToolResult{Text: text}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := settle(tools[0].UUID, "first")
	if first.Status != HarnessToolEventSettled || first.Wake == nil {
		t.Fatalf("A should wake B: %+v", first)
	}
	after, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || after.Status != HarnessToolEventReady || after.Wake != nil {
		t.Errorf("C after A = %+v, %v, want ready", after, err)
	}
	if last := settle(before.Tool.UUID, "last"); last.Status != HarnessToolEventSettled || last.Wake != nil {
		t.Fatalf("C should settle without replacing B wake: %+v", last)
	}
	if replay := settle(tools[0].UUID, "duplicate"); replay.Status != HarnessToolEventNeedsWake || replay.Wake == nil || *replay.Wake != *first.Wake {
		t.Fatalf("A replay should reuse B wake: %+v", replay)
	}
	if err := store.MarkHarnessInputPublished(ctx, *first.Wake); err != nil {
		t.Fatal(err)
	}
	if replay := settle(tools[2].UUID, "duplicate"); replay.Status != HarnessToolEventIgnored {
		t.Fatalf("C replay after publish = %+v", replay)
	}
	tools, err = store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 3 || tools[0].Result == nil || *tools[0].Result != "first" ||
		tools[1].Result != nil || tools[2].Result == nil || *tools[2].Result != "last" {
		t.Fatalf("stored results = %+v, %v", tools, err)
	}
	resume := ref
	resume.UUID = first.Wake.InputUUID
	next, found, err := store.HarnessResumeWork(ctx, resume, HarnessToolResult)
	if err != nil || !found || next.ToolUUID != tools[1].UUID || next.Kind != HarnessToolTask {
		t.Fatalf("expected B on original wake, got %+v, %v", next, err)
	}
	inline, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		InputUUID: resume.UUID, TaskUUID: next.UUID, ToolUUID: next.ToolUUID, Kind: next.Kind,
	}, "inline", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, inline.Lease, next.UUID, sessioncontract.HarnessToolResult{Text: "inline"}, nil); err != nil {
		t.Fatal(err)
	}
	if next, state, err := store.HarnessTurnTask(ctx, ref); err != nil || state != "pending" || next.Kind != HarnessModelTask {
		t.Fatalf("expected model after B, got %+v, %s, %v", next, state, err)
	}
}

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
	delivery := HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}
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
	if settlement.Wake.Turn != ref || settlement.Wake.Kind != HarnessToolResult || settlement.Wake.InputUUID == "" || settlement.Wake.InputUUID == task.ToolUUID {
		t.Fatalf("wake = %+v, want fresh tool_result wake distinct from tool %q", *settlement.Wake, task.ToolUUID)
	}
	wantWake := *settlement.Wake

	needsWake, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || needsWake.Status != HarnessToolEventNeedsWake || needsWake.Wake == nil || *needsWake.Wake != wantWake {
		t.Fatalf("post-commit inspection = (%+v, %v), want needs_wake", needsWake, err)
	}
	stale := wantWake
	stale.InputUUID = uuid.NewString()
	if err := store.MarkHarnessInputPublished(ctx, stale); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ready, err := store.ListReadyHarnessInputs(ctx, 64)
		if err != nil || !slices.Contains(ready, wantWake) {
			t.Fatalf("wake missing on outbox rescan: %v, %v", ready, err)
		}
	}
	if err := store.MarkHarnessInputPublished(ctx, wantWake); err != nil {
		t.Fatal(err)
	}
	ignored, err := store.InspectHarnessToolEvent(ctx, event)
	if err != nil || ignored.Status != HarnessToolEventIgnored {
		t.Fatalf("post-publish inspection = (%+v, %v), want ignored", ignored, err)
	}

	resumeRef := ref
	resumeRef.UUID = wantWake.InputUUID
	resumeTask, found, err := store.HarnessResumeWork(ctx, resumeRef, HarnessToolResult)
	if err != nil || !found || resumeTask.Kind != HarnessModelTask || resumeTask.ToolUUID != task.ToolUUID {
		t.Fatalf("resume work after event settlement = (%+v, %t, %v), want model task", resumeTask, found, err)
	}
	resumed, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		InputUUID: wantWake.InputUUID, TaskUUID: resumeTask.UUID, ToolUUID: resumeTask.ToolUUID, Kind: resumeTask.Kind,
	}, "ev-model-hash", time.Now().Add(time.Minute))
	if err != nil || resumed.Task.Kind != HarnessModelTask {
		t.Fatalf("claim model continuation = (%+v, %v)", resumed, err)
	}
}

func TestSettleWaitingHarnessToolMultiToolAndSubagentAndCompactionPostgres(t *testing.T) {
	t.Run("fans in parallel async tools without premature wake", func(t *testing.T) {
		ctx, _, store, initial := newHarnessControlTurn(t)
		ref := initial.Lease.Ref
		firstCall := harness.ToolCall{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/1"}`}
		secondCall := harness.ToolCall{ID: "toolu_2", Name: "Read", Arguments: `{"file_path":"/tmp/2"}`}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			UserText: "Start", Message: harness.NewAssistantMessage([]harness.
					AssistantBlock{harness.
					ToolCallAssistantBlock(firstCall), harness.ToolCallAssistantBlock(secondCall)}),

			Pending: harness.ToolWork{Calls: []harness.ToolCall{firstCall, secondCall}},
		}); err != nil {
			t.Fatal(err)
		}
		tools, err := store.ListHarnessTools(ctx, ref)
		if err != nil || len(tools) != 2 {
			t.Fatalf("tools = (%+v, %v)", tools, err)
		}
		if tools[0].DispatchState != HarnessToolDispatchQueued || tools[1].DispatchState != HarnessToolDispatchQueued {
			t.Fatalf("both parallel tools must be queued: %+v", tools)
		}
		task, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "multi-1", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ParkHarnessTool(ctx, claim.Lease, task.ToolUUID); err != nil {
			t.Fatal(err)
		}
		firstSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[1].UUID, sessioncontract.HarnessToolResult{Text: "2", Failed: true}, nil)
		if err != nil || firstSettlement.Status != HarnessToolEventSettled || firstSettlement.Wake != nil {
			t.Fatalf("first out-of-order settlement = (%+v, %v), want settled without wake", firstSettlement, err)
		}
		replay, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[1].UUID, sessioncontract.HarnessToolResult{Text: "replacement"}, nil)
		if err != nil || replay.Status != HarnessToolEventIgnored || replay.Wake != nil || len(replay.Events) != 0 {
			t.Fatalf("duplicate sibling = %+v, %v", replay, err)
		}
		partial, _, err := store.LoadHarnessToolContinuation(ctx, ref, tools[1].UUID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := HarnessBatchResults(partial, tools[1].UUID); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("partial batch visible to model: %v", err)
		}
		if _, state, err := store.HarnessTurnTask(ctx, ref); err != nil || state != HarnessWaitingTool {
			t.Fatalf("state after partial batch = (%q, %v), want waiting_tool", state, err)
		}
		secondSettlement, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[0].UUID, sessioncontract.HarnessToolResult{Text: "1"}, nil)
		if err != nil || secondSettlement.Status != HarnessToolEventSettled || secondSettlement.Wake == nil {
			t.Fatalf("final batch settlement = (%+v, %v), want settled with wake", secondSettlement, err)
		}
		completed, _, err := store.LoadHarnessToolContinuation(ctx, ref, tools[0].UUID)
		if err != nil {
			t.Fatal(err)
		}
		results, err := HarnessBatchResults(completed, tools[0].UUID)
		if err != nil || len(results) != 2 || results[0].Result.CallID != firstCall.ID || results[0].Result.Text != "1" || results[0].Result.Failed || results[1].Result.CallID != secondCall.ID || results[1].Result.Text != "2" || !results[1].Result.Failed {
			t.Fatalf("ordered batch after redelivery: %+v, %v", results, err)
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
			UserText: "Start", Message: harness.NewAssistantMessage([]harness.
					AssistantBlock{harness.
					ToolCallAssistantBlock(delegateCall), harness.ToolCallAssistantBlock(bashCall)}),

			Pending: harness.ToolWork{Calls: []harness.ToolCall{delegateCall, bashCall}},
		}); err != nil {
			t.Fatal(err)
		}
		firstTask, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		firstClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: firstTask.InputUUID, TaskUUID: firstTask.UUID, ToolUUID: firstTask.ToolUUID, Kind: firstTask.Kind}, "mix-1", time.Now().Add(time.Minute))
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
		bashClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: bashTask.InputUUID, TaskUUID: bashTask.UUID, ToolUUID: bashTask.ToolUUID, Kind: bashTask.Kind}, "mix-2", time.Now().Add(time.Minute))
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
		claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "cmp-1", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET compaction_state = COALESCE(compaction_state, '{}'::jsonb) || '{"compact_after_tools":true,"pre_compaction_tokens":95000}'::jsonb WHERE session_uuid = $1 AND thread_uuid = $2`, ref.SessionUUID, ref.ThreadUUID)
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

type wakeObservation struct {
	Inspected []string `json:"inspected"`
	Stored    []string `json:"stored"`
	Acked     []string `json:"acked"`
	Phase     string   `json:"phase"`
	Pending   string   `json:"pending"`
	Published []string `json:"published"`
	Retries   int      `json:"retries"`
}

type wakeReplay struct {
	t                *testing.T
	store            *DB
	ref              HarnessTurnRef
	tools            []HarnessTool
	checks           map[string]string
	wakes            map[string]HarnessWake
	acked, published []string
	retries          int
}

func TestHarnessTraceToolWake(t *testing.T) {
	RunHarnessTraces(t, "toolWake", func(t *testing.T, source, data []byte) error {
		r := wakeReplay{t: t, checks: map[string]string{}, wakes: map[string]HarnessWake{}, acked: []string{}, published: []string{}, retries: 1}
		return harnesstrace.Replay("toolWake", source, data, r.apply, r.observe)
	})
}

func (r *wakeReplay) publish(w HarnessWake) error {
	name, err := r.wakeName(w)
	if err != nil {
		return err
	}
	if slices.Contains(r.published, name) {
		return nil
	}
	if err := r.store.MarkHarnessInputPublished(r.t.Context(), w); err != nil {
		return err
	}
	r.published = append(r.published, name)
	return nil
}

func (r *wakeReplay) wakeName(w HarnessWake) (string, error) {
	for id, known := range r.wakes {
		if known == w {
			if id == "A" {
				return "wakeB", nil
			}
			return "wakeModel", nil
		}
	}
	return "", fmt.Errorf("unknown wake identity")
}

func (r *wakeReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		r.store, r.ref, r.tools = parkedMixedTools(r.t)
	case "publish":
		ready, err := r.store.ListReadyHarnessInputs(ctx, 16)
		if err != nil || len(ready) != 1 {
			return fmt.Errorf("pending wakes=%d: %v", len(ready), err)
		}
		return r.publish(ready[0])
	case "runB", "resumeModel":
		return r.resume(c.Op)
	default:
		if len(c.Args) != 1 || c.Args[0] != "A" && c.Args[0] != "C" {
			return fmt.Errorf("bad tool identity")
		}
		return r.event(c.Op, c.Args[0])
	}
	return nil
}

func (r *wakeReplay) event(op, id string) error {
	ctx := r.t.Context()
	ref := r.ref
	tool := r.tools[0].UUID
	if id == "C" {
		tool = r.tools[2].UUID
	}
	switch op {
	case "inspect", "replay":
		got, err := r.store.InspectHarnessToolEvent(ctx, HarnessToolEvent{OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID, ToolUUID: tool})
		if err != nil {
			return err
		}
		if op == "inspect" {
			if got.Status != HarnessToolEventReady || got.Tool.UUID != tool || got.Wake != nil {
				return fmt.Errorf("expected ready for %s, got %s", id, got.Status)
			}
			r.checks[id] = got.Tool.UUID
			return nil
		}
		if got.Status == HarnessToolEventNeedsWake && got.Wake != nil {
			if err := r.publish(*got.Wake); err != nil {
				return err
			}
		} else if got.Status != HarnessToolEventIgnored {
			return fmt.Errorf("unexpected replay %s", got.Status)
		}
	case "settle":
		got, err := r.store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, r.checks[id], sessioncontract.HarnessToolResult{Text: id}, nil)
		if err != nil || got.Status != HarnessToolEventSettled {
			return fmt.Errorf("expected settled for %s, got %s: %v", id, got.Status, err)
		}
		if got.Wake != nil {
			r.wakes[id] = *got.Wake
		}
		return nil
	case "confirm":
		if w, ok := r.wakes[id]; ok {
			if err := r.publish(w); err != nil {
				return err
			}
		}
	case "retry":
		delete(r.checks, id)
		r.retries--
		return nil
	default:
		return fmt.Errorf("unknown tool event %s", op)
	}
	r.acked = append(r.acked, id)
	slices.Sort(r.acked)
	return nil
}

func (r *wakeReplay) resume(op string) error {
	ctx := r.t.Context()
	resume := r.ref
	resume.UUID = r.wakes["A"].InputUUID
	if op == "resumeModel" {
		resume.UUID = r.wakes["C"].InputUUID
	}
	task, found, err := r.store.HarnessResumeWork(ctx, resume, HarnessToolResult)
	if err != nil || !found {
		return fmt.Errorf("cannot resume: %v", err)
	}
	if op == "resumeModel" && task.Kind != HarnessModelTask || op == "runB" && task.ToolUUID != r.tools[1].UUID {
		return fmt.Errorf("wrong resume task")
	}
	claim, err := r.store.ClaimHarnessTurn(ctx, r.ref, HarnessTurnDelivery{InputUUID: resume.UUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, "inline", time.Now().Add(time.Minute))
	if err != nil || op == "resumeModel" {
		return err
	}
	if _, err = r.store.FinishHarnessTool(ctx, harnessControlSessionID, claim.Lease, task.UUID, sessioncontract.HarnessToolResult{Text: "B"}, nil); err != nil {
		return err
	}
	next, state, err := r.store.HarnessTurnTask(ctx, r.ref)
	if err != nil || state != "pending" || next.ToolUUID != r.tools[2].UUID {
		return err
	}
	follow, err := r.store.ClaimHarnessTurn(ctx, r.ref, HarnessTurnDelivery{InputUUID: next.InputUUID, TaskUUID: next.UUID, ToolUUID: next.ToolUUID, Kind: next.Kind}, "park", time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	return r.store.ParkHarnessTool(ctx, follow.Lease, next.ToolUUID)
}

func (r *wakeReplay) observe() (wakeObservation, error) {
	ctx := r.t.Context()
	s := wakeObservation{Inspected: []string{}, Stored: []string{}, Acked: r.acked, Published: r.published, Retries: r.retries}
	tools, err := r.store.ListHarnessTools(ctx, r.ref)
	if err != nil || len(tools) != 3 {
		return s, fmt.Errorf("tools=%d: %v", len(tools), err)
	}
	for i, id := range []string{"A", "B", "C"} {
		if tools[i].UUID != r.tools[i].UUID {
			return s, fmt.Errorf("tool %s replaced", id)
		}
		if r.checks[id] != "" {
			s.Inspected = append(s.Inspected, id)
		}
		if result := tools[i].Result; result != nil {
			if *result != id {
				return s, fmt.Errorf("wrong result for %s", id)
			}
			if id != "B" {
				s.Stored = append(s.Stored, id)
			}
		}
	}
	task, state, err := r.store.HarnessTurnTask(ctx, r.ref)
	if err != nil {
		return s, err
	}
	switch {
	case state == "waiting_tool" && task.ToolUUID == tools[0].UUID:
		s.Phase = "waitingA"
	case state == "waiting_tool" && task.ToolUUID == tools[2].UUID:
		s.Phase = "waitingC"
	case state == "pending" && task.Kind == HarnessToolTask && task.ToolUUID == tools[1].UUID:
		s.Phase = "pendingB"
	case state == "pending" && task.Kind == HarnessModelTask && r.wakes["C"].InputUUID != "":
		s.Phase = "pendingModel"
	case (state == "pending" || state == "running") && task.Kind == HarnessModelTask:
		s.Phase = "model"
	default:
		return s, fmt.Errorf("unexpected task %s/%s", state, task.Kind)
	}
	ready, err := r.store.ListReadyHarnessInputs(ctx, 16)
	if err != nil || len(ready) > 1 {
		return s, fmt.Errorf("pending wakes=%d: %v", len(ready), err)
	}
	if len(ready) == 1 {
		s.Pending, err = r.wakeName(ready[0])
	}
	return s, err
}

type OutboxFixture struct {
	replay wakeReplay
}

func NewOutboxFixture(t *testing.T) *OutboxFixture {
	store, ref, tools := parkedMixedTools(t)
	return &OutboxFixture{replay: wakeReplay{t: t, store: store, ref: ref, tools: tools, checks: map[string]string{}, wakes: map[string]HarnessWake{}}}
}

func (f *OutboxFixture) Enqueue(id string) (HarnessWake, error) {
	r := &f.replay
	if err := r.event("inspect", id); err != nil {
		return HarnessWake{}, err
	}
	if err := r.event("settle", id); err != nil {
		return HarnessWake{}, err
	}
	wake, ok := r.wakes[id]
	if !ok || wake.InputUUID == "" {
		return HarnessWake{}, fmt.Errorf("no wake for %s", id)
	}
	return wake, nil
}

func (f *OutboxFixture) Pending() ([]HarnessWake, error) {
	return f.replay.store.ListReadyHarnessInputs(f.replay.t.Context(), 16)
}

func (f *OutboxFixture) Mark(w HarnessWake) error {
	return f.replay.store.MarkHarnessInputPublished(f.replay.t.Context(), w)
}

func (f *OutboxFixture) Commit(gen int) error {
	if gen == 1 {
		return f.replay.resume("runB")
	}
	return f.replay.resume("resumeModel")
}

func (f *OutboxFixture) Effects() (map[int]int, error) {
	r := &f.replay
	ctx := r.t.Context()
	tools, err := r.store.ListHarnessTools(ctx, r.ref)
	if err != nil || len(tools) != 3 {
		return nil, fmt.Errorf("tool count %d: %v", len(tools), err)
	}
	task, state, err := r.store.HarnessTurnTask(ctx, r.ref)
	if err != nil {
		return nil, err
	}
	effects := map[int]int{1: 0, 2: 0}
	if tools[1].Result != nil {
		if *tools[1].Result != "B" {
			return nil, fmt.Errorf("wrong B result")
		}
		effects[1] = 1
	}
	if state == "running" && task.Kind == HarnessModelTask {
		effects[2] = 1
	}
	return effects, nil
}

func (f *OutboxFixture) CheckRedelivery(w HarnessWake, gen int) error {
	r := &f.replay
	ctx := r.t.Context()
	ref := w.Turn
	ref.UUID = w.InputUUID
	task, found, err := r.store.HarnessResumeWork(ctx, ref, w.Kind)
	if err != nil || !found {
		return err
	}
	if gen == 1 && task.Kind == HarnessToolTask && task.ToolUUID == r.tools[1].UUID {
		return fmt.Errorf("completed B still dispatchable")
	}
	if gen == 2 {
		claim, err := r.store.ClaimHarnessTurn(ctx, r.ref, HarnessTurnDelivery{InputUUID: ref.UUID, TaskUUID: task.UUID, Kind: task.Kind, ToolUUID: task.ToolUUID}, "duplicate", time.Now().Add(time.Minute))
		var conflict *HarnessClaimConflict
		if !errors.As(err, &conflict) || conflict.RemainingLease <= 0 || claim.Lease.Epoch != 0 {
			return fmt.Errorf("duplicate model claim did not encounter the current lease: %v", err)
		}
	}
	return nil
}
