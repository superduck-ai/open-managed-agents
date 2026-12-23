//go:build integration

package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestPhase2BaselineToolLifecycleRoundTripsPostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref

	const toolCount = 10
	calls := make([]harness.ToolCall, toolCount)
	for i := range toolCount {
		calls[i] = harness.ToolCall{
			ID:        harness.ToolCallID(fmt.Sprintf("toolu_p2_%02d", i)),
			Name:      "Read",
			Arguments: fmt.Sprintf(`{"file_path":"/tmp/p2_%d"}`, i),
		}
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}

	modelEndStart := time.Now()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Read 10 files",
		Message:  toolCallAssistantMessage(calls...),
		Pending:  harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}
	modelEndElapsed := time.Since(modelEndStart)

	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != toolCount {
		t.Fatalf("dispatchable = (%d, %v), want %d", len(items), err, toolCount)
	}

	dispatchPreStart := time.Now()
	var sandboxCalls []SandboxToolCall
	for _, item := range items {
		insp, err := store.InspectHarnessToolExecution(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt)
		if err != nil || insp.Status != HarnessToolExecutionReady {
			t.Fatalf("inspect exec = (%+v, %v)", insp, err)
		}
		code := insp.CodeSession
		if code.UUID == "" {
			t.Fatalf("missing code session in inspection: %+v", insp)
		}
		dispatch, err := store.DispatchHarnessSandboxToolCall(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, SandboxToolCallSubmission{
			Scope: SandboxToolCallScope{
				OrganizationUUID: item.Turn.OrganizationUUID,
				WorkspaceUUID:    item.Turn.WorkspaceUUID,
				CodeSessionID:    code.ExternalID,
				ThreadID:         "root",
				CallID:           item.ToolUUID,
			},
			Tool: "read", Input: item.Arguments, QueueTimeout: time.Minute, Timeout: time.Minute,
		})
		if err != nil || dispatch.Status != HarnessToolExecutionReady {
			t.Fatalf("dispatch = (%+v, %v)", dispatch, err)
		}
		sandboxCalls = append(sandboxCalls, dispatch.Call)
	}
	dispatchElapsed := time.Since(dispatchPreStart)

	for _, sc := range sandboxCalls {
		execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET state = 'succeeded', finished_at = NOW() WHERE uuid = $1`, sc.UUID)
	}

	settleStart := time.Now()
	for i, sc := range sandboxCalls {
		event := HarnessToolEvent{
			Kind:             HarnessToolEventKindTerminal,
			Pool:             sessioncontract.HarnessToolPoolSandbox,
			OrganizationUUID: sc.OrganizationUUID,
			WorkspaceUUID:    sc.WorkspaceUUID,
			SessionUUID:      ref.SessionUUID,
			ThreadUUID:       ref.EffectiveThreadUUID(),
			CodeSessionUUID:  sc.CodeSessionUUID,
			CallUUID:         sc.UUID,
			ToolUUID:         items[i].ToolUUID,
			ToolName:         sc.ToolName,
			Attempt:          sc.Attempt,
			State:            "succeeded",
		}
		insp, err := store.InspectHarnessToolEvent(ctx, event)
		if err != nil || insp.Status != HarnessToolEventReady {
			t.Fatalf("inspect event %d = (%+v, %v)", i, insp, err)
		}
		loadedCall, err := store.GetSandboxToolCallByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CallUUID)
		if err != nil {
			t.Fatal(err)
		}
		code, found, err := store.GetScopedCodeSessionByUUID(ctx, event.OrganizationUUID, event.WorkspaceUUID, event.CodeSessionUUID)
		if err != nil || !found {
			t.Fatalf("code session = (%t, %v)", found, err)
		}
		_ = loadedCall
		settlement, err := store.SettleWaitingHarnessTool(ctx, code.SessionExternalID, insp.Turn, items[i].ToolUUID, sessioncontract.HarnessToolResult{Text: "ok"}, nil)
		if err != nil || settlement.Status != HarnessToolEventSettled {
			t.Fatalf("settle %d = (%+v, %v)", i, settlement, err)
		}
	}
	settleElapsed := time.Since(settleStart)

	contStart := time.Now()
	batch, totalCount, err := store.LoadHarnessToolContinuation(ctx, ref, items[0].ToolUUID)
	if err != nil || len(batch) != toolCount || totalCount != toolCount {
		t.Fatalf("continuation = (len=%d, total=%d, err=%v)", len(batch), totalCount, err)
	}
	contElapsed := time.Since(contStart)

	t.Logf("[BASELINE][Phase2ToolLifecycle] tools=%d model_end=%v dispatch_10=%v settle_10=%v continuation=%v total=%v",
		toolCount,
		modelEndElapsed.Round(time.Microsecond),
		dispatchElapsed.Round(time.Microsecond),
		settleElapsed.Round(time.Microsecond),
		contElapsed.Round(time.Microsecond),
		(modelEndElapsed + dispatchElapsed + settleElapsed + contElapsed).Round(time.Microsecond))
}

func TestPhase2BaselineSyncToolSessionLockPostgres(t *testing.T) {
	ctx, database, store, parent := newHarnessControlTurn(t)
	database.SetMaxOpenConns(16)
	database.SetMaxIdleConns(16)

	completeHarnessControlModel(t, store, parent, HarnessTool{
		CallID:    "toolu_sync_lock",
		Name:      "TodoWrite",
		Arguments: json.RawMessage(`{"todos":[]}`),
	})
	task, _, err := store.HarnessTurnTask(ctx, parent.Lease.Ref)
	if err != nil {
		t.Fatal(err)
	}
	toolClaim, err := store.ClaimHarnessTurn(ctx, parent.Lease.Ref, HarnessTurnDelivery{
		InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
	}, "sync-tool-hash", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	const lockHold = 120 * time.Millisecond
	ready, done := holdSessionRowLock(t, ctx, database, parent.Lease.Ref.WorkspaceUUID, parent.Lease.Ref.SessionUUID, lockHold)
	<-ready
	t0 := time.Now()
	_, err = store.FinishHarnessTool(ctx, harnessControlSessionID, toolClaim.Lease, toolClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "done"}, nil)
	wait := time.Since(t0)
	if holdErr := <-done; holdErr != nil {
		t.Fatal(holdErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("[BASELINE][Phase2SyncToolLock] hold=%v finish_wait=%v (blocked_on_sessions_for_update=%t)",
		lockHold, wait.Round(time.Millisecond), wait >= lockHold/2)
}
