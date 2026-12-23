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

func TestHarnessMCPCatalogAndWorkerLeaseLifecyclePostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref

	turnUUID := ref.UUID
	err := store.UpsertHarnessMCPCatalog(ctx, HarnessMCPCatalog{
		SessionUUID:  ref.SessionUUID,
		ThreadUUID:   ref.EffectiveThreadUUID(),
		ServerName:   "github",
		ServerPrefix: "github",
		ServerURL:    "https://mcp.github.example/v1",
		ConfigSHA256: "cfg-sha-1",
		Status:       HarnessMCPCatalogReady,
		Tools: []HarnessMCPCatalogTool{
			{Name: "mcp__github__list_issues", RemoteName: "list_issues", Description: "List", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
			{Name: "mcp__github__create_issue", RemoteName: "create_issue", Description: "Create", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
			{Name: "mcp__github__close_issue", RemoteName: "close_issue", Description: "Close", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
			{Name: "mcp__github__reopen_issue", RemoteName: "reopen_issue", Description: "Reopen", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
		},
		Instructions:        "Use repo owner/name format.",
		LastAttemptTurnUUID: &turnUUID,
	})
	if err != nil {
		t.Fatal(err)
	}
	cats, err := store.ListHarnessMCPCatalogs(ctx, ref.SessionUUID, ref.EffectiveThreadUUID())
	if err != nil || len(cats) != 1 || cats[0].Status != HarnessMCPCatalogReady || len(cats[0].Tools) != 4 || !cats[0].Tools[0].ReadOnly || cats[0].Instructions != "Use repo owner/name format." {
		t.Fatalf("ListHarnessMCPCatalogs = (%+v, %v)", cats, err)
	}

	callA := harness.ToolCall{ID: "mcptoolu_a", Name: "mcp__github__list_issues", Arguments: `{"repo":"oma"}`}
	callB := harness.ToolCall{ID: "mcptoolu_b", Name: "mcp__github__create_issue", Arguments: `{"title":"x"}`}
	callC := harness.ToolCall{ID: "mcptoolu_c", Name: "mcp__github__close_issue", Arguments: `{"id":1}`}
	callD := harness.ToolCall{ID: "mcptoolu_d", Name: "mcp__github__reopen_issue", Arguments: `{"id":1}`}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Use mcp",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(callA), harness.ToolCallAssistantBlock(callB), harness.ToolCallAssistantBlock(callC), harness.ToolCallAssistantBlock(callD)},
		),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{callA, callB, callC, callD}},
	}); err != nil {
		t.Fatal(err)
	}

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 4 {
		t.Fatalf("dispatchable = (%+v, %v), want 4", dispatchable, err)
	}
	for _, item := range dispatchable {
		if item.Pool != sessioncontract.HarnessToolPoolMCP || item.DispatchState != HarnessToolDispatchQueued {
			t.Fatalf("unexpected execution item: %+v", item)
		}
		if err := store.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt); err != nil {
			t.Fatal(err)
		}
	}

	worker1 := uuid.NewString()
	subA := HarnessMCPToolCallSubmission{
		Turn:           dispatchable[0].Turn,
		ToolUUID:       dispatchable[0].ToolUUID,
		ServerName:     "github",
		WorkerUUID:     worker1,
		LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
		DeadlineAt:     time.Now().UTC().Add(3 * time.Minute),
	}
	statusA, err := store.DispatchHarnessMCPToolCall(ctx, subA)
	if err != nil || statusA != HarnessToolExecutionReady {
		t.Fatalf("DispatchHarnessMCPToolCall = (%q, %v)", statusA, err)
	}
	dupA, err := store.DispatchHarnessMCPToolCall(ctx, subA)
	if err != nil || dupA != HarnessToolExecutionIgnored {
		t.Fatalf("duplicate dispatch = (%q, %v), want ignored", dupA, err)
	}

	execClaimTest(t, ctx, database, `UPDATE harness_thread_leases SET expires_at = NOW() - INTERVAL '10 minutes' WHERE session_uuid = $1`, ref.SessionUUID)
	cred, foundCred, err := store.LookupHarnessMCPCallProxyCredential(ctx, subA.ToolUUID)
	if err != nil || !foundCred || cred.ServerName != "github" || cred.CodeSessionUUID != initial.CodeSession.UUID {
		t.Fatalf("call proxy credential should survive expired model lease: (%+v, %t, %v)", cred, foundCred, err)
	}

	activeIDs, err := store.RenewHarnessMCPWorkerLease(ctx, worker1, time.Now().UTC().Add(2*time.Minute))
	if err != nil || len(activeIDs) != 1 || activeIDs[0] != subA.ToolUUID {
		t.Fatalf("RenewHarnessMCPWorkerLease = (%+v, %v), want [%s]", activeIDs, err, subA.ToolUUID)
	}

	ok, err := store.CompleteHarnessMCPToolCall(ctx, HarnessMCPToolCallCompletion{
		SessionUUID:       ref.SessionUUID,
		ThreadUUID:        ref.EffectiveThreadUUID(),
		ExecutionTurnUUID: ref.UUID,
		ToolUUID:          subA.ToolUUID,
		ServerName:        "github",
		State:             HarnessMCPCallStateSucceeded,
		ResultText:        "issue #1",
	})
	if err != nil || !ok {
		t.Fatalf("CompleteHarnessMCPToolCall = (%t, %v)", ok, err)
	}
	completed, err := store.GetHarnessMCPToolCallByUUID(ctx, ref.OrganizationUUID, ref.WorkspaceUUID, subA.ToolUUID)
	if err != nil || completed.State != HarnessMCPCallStateSucceeded || completed.ResultText != "issue #1" {
		t.Fatalf("GetHarnessMCPToolCallByUUID = (%+v, %v)", completed, err)
	}
	if _, stillValid, err := store.LookupHarnessMCPCallProxyCredential(ctx, subA.ToolUUID); err != nil || stillValid {
		t.Fatalf("call proxy scope remained active after completion: valid=%t err=%v", stillValid, err)
	}

	execClaimTest(t, ctx, database, `UPDATE harness_tool_calls SET mcp_finished_at = NOW() - INTERVAL '5 seconds' WHERE uuid = $1`, subA.ToolUUID)
	unsettled, err := store.ListUnsettledHarnessMCPToolEvents(ctx, 16)
	if err != nil || len(unsettled) != 1 || unsettled[0].ToolUUID != subA.ToolUUID || unsettled[0].Pool != sessioncontract.HarnessToolPoolMCP {
		t.Fatalf("ListUnsettledHarnessMCPToolEvents = (%+v, %v)", unsettled, err)
	}

	deadWorker := uuid.NewString()
	subB := HarnessMCPToolCallSubmission{
		Turn:           dispatchable[1].Turn,
		ToolUUID:       dispatchable[1].ToolUUID,
		ServerName:     "github",
		WorkerUUID:     deadWorker,
		LeaseExpiresAt: time.Now().UTC().Add(-5 * time.Second),
		DeadlineAt:     time.Now().UTC().Add(3 * time.Minute),
	}
	statusB, err := store.DispatchHarnessMCPToolCall(ctx, subB)
	if err != nil || statusB != HarnessToolExecutionReady {
		t.Fatalf("dispatch B = (%q, %v)", statusB, err)
	}
	if _, stillValid, err := store.LookupHarnessMCPCallProxyCredential(ctx, subB.ToolUUID); err != nil || stillValid {
		t.Fatalf("call proxy scope remained active on expired worker lease: valid=%t err=%v", stillValid, err)
	}
	expiredCalls, err := store.ExpireStaleHarnessMCPToolCalls(ctx, 16)
	if err != nil || len(expiredCalls) != 1 || expiredCalls[0].ToolUUID != subB.ToolUUID || expiredCalls[0].State != HarnessMCPCallStateLost {
		t.Fatalf("ExpireStaleHarnessMCPToolCalls (dead worker lease) = (%+v, %v), want lost", expiredCalls, err)
	}

	subC := HarnessMCPToolCallSubmission{
		Turn:           dispatchable[2].Turn,
		ToolUUID:       dispatchable[2].ToolUUID,
		ServerName:     "github",
		WorkerUUID:     worker1,
		LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
		DeadlineAt:     time.Now().UTC().Add(-time.Second),
	}
	statusC, err := store.DispatchHarnessMCPToolCall(ctx, subC)
	if err != nil || statusC != HarnessToolExecutionReady {
		t.Fatalf("dispatch C = (%q, %v)", statusC, err)
	}
	deadlineCalls, err := store.ExpireStaleHarnessMCPToolCalls(ctx, 16)
	if err != nil || len(deadlineCalls) != 1 || deadlineCalls[0].ToolUUID != subC.ToolUUID || deadlineCalls[0].State != HarnessMCPCallStateExpired {
		t.Fatalf("ExpireStaleHarnessMCPToolCalls (deadline) = (%+v, %v), want expired", deadlineCalls, err)
	}

	drainingWorker := uuid.NewString()
	subD := HarnessMCPToolCallSubmission{
		Turn:           dispatchable[3].Turn,
		ToolUUID:       dispatchable[3].ToolUUID,
		ServerName:     "github",
		WorkerUUID:     drainingWorker,
		LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
		DeadlineAt:     time.Now().UTC().Add(3 * time.Minute),
	}
	statusD, err := store.DispatchHarnessMCPToolCall(ctx, subD)
	if err != nil || statusD != HarnessToolExecutionReady {
		t.Fatalf("dispatch D = (%q, %v)", statusD, err)
	}
	releasedCalls, err := store.ReleaseHarnessMCPWorkerLease(ctx, drainingWorker)
	if err != nil || len(releasedCalls) != 1 || releasedCalls[0].ToolUUID != subD.ToolUUID || releasedCalls[0].State != HarnessMCPCallStateLost {
		t.Fatalf("ReleaseHarnessMCPWorkerLease = (%+v, %v), want lost", releasedCalls, err)
	}
}

func TestHarnessMCPInterruptPostgres(t *testing.T) {
	ctx, database, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref

	call := harness.ToolCall{ID: "mcptoolu_int", Name: "mcp__github__slow_op", Arguments: `{}`}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Slow mcp",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(call)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{call}},
	}); err != nil {
		t.Fatal(err)
	}
	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", dispatchable, err)
	}
	status, err := store.DispatchHarnessMCPToolCall(ctx, HarnessMCPToolCallSubmission{
		Turn:           dispatchable[0].Turn,
		ToolUUID:       dispatchable[0].ToolUUID,
		ServerName:     "github",
		WorkerUUID:     uuid.NewString(),
		LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
		DeadlineAt:     time.Now().UTC().Add(3 * time.Minute),
	})
	if err != nil || status != HarnessToolExecutionReady {
		t.Fatalf("dispatch = (%q, %v)", status, err)
	}

	now := time.Now().UTC()
	interrupt := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_mcp_int",
		EventType:   "user.interrupt",
		Payload:     json.RawMessage(`{"type":"user.interrupt"}`),
		CreatedAt:   now,
		ProcessedAt: now,
	}
	changes, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var state string
	if err := database.QueryRowContext(ctx, `SELECT mcp_state FROM harness_tool_calls WHERE uuid = $1`, dispatchable[0].ToolUUID).Scan(&state); err != nil || state != HarnessMCPCallStateCancelled {
		t.Fatalf("interrupted MCP call state = %q, err=%v, want cancelled", state, err)
	}
	if _, stillValid, err := store.LookupHarnessMCPCallProxyCredential(ctx, dispatchable[0].ToolUUID); err != nil || stillValid {
		t.Fatalf("interrupted MCP call proxy scope still valid: valid=%t err=%v", stillValid, err)
	}
	var foundMCPResult bool
	for _, ev := range changes.Events {
		if ev.EventType == "agent.mcp_tool_result" {
			var body map[string]any
			if err := json.Unmarshal(ev.Payload, &body); err != nil {
				t.Fatal(err)
			}
			if body["mcp_tool_use_id"] != nil && body["mcp_tool_use_id"] != "" {
				foundMCPResult = true
			}
		}
	}
	if !foundMCPResult {
		t.Fatalf("interrupt did not emit agent.mcp_tool_result with mcp_tool_use_id: %+v", changes.Events)
	}
}
