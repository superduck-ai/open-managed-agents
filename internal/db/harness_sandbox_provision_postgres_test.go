//go:build integration

package db

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHarnessSandboxProvisionParkCompleteAndDispatchAttemptPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_park_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"echo ok"}`),
	})

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 1 {
		t.Fatalf("dispatchable = (%+v, %v), want 1", dispatchable, err)
	}
	item := dispatchable[0]

	park, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park.Outcome != HarnessSandboxParkParked || !park.ShouldPublish || park.Provision.Generation != 1 {
		t.Fatalf("park = (%+v, %v), want parked gen=1 should_publish=true", park, err)
	}
	if err := store.MarkHarnessSandboxProvisionPublished(ctx, park.Provision.CodeSessionUUID, park.Provision.Generation, park.Provision.Attempt); err != nil {
		t.Fatal(err)
	}

	worker1 := uuid.NewString()
	claimed, err := store.ClaimHarnessSandboxProvision(ctx, park.Provision.SessionUUID, park.Provision.CodeSessionUUID, 1, 0, worker1, 30*time.Second)
	if err != nil || claimed.Outcome != HarnessSandboxProvisionClaimClaimed {
		t.Fatalf("claim = (%+v, %v), want claimed", claimed, err)
	}

	sbxUUID := uuid.NewString()
	createdSbx, bound, err := store.BindCreatingSandboxToProvision(ctx, claimed.Provision.UUID, claimed.Provision.SessionUUID, claimed.Provision.CodeSessionUUID, 1, 0, worker1, EnvironmentSandbox{
		UUID: sbxUUID, ExternalID: "envsbx_" + uuid.NewString()[:8],
		OrganizationUUID: claim.CodeSession.OrganizationUUID, WorkspaceUUID: claim.CodeSession.WorkspaceUUID,
		EnvironmentUUID: claim.CodeSession.EnvironmentUUID, EnvironmentExternalID: claim.CodeSession.EnvironmentExternalID,
		Provider: "e2b", Template: "managed-agent-sandbox", State: "creating", CreatedAt: time.Now().UTC(),
	})
	if err != nil || !bound || createdSbx.UUID != sbxUUID || createdSbx.WorkUUID != nil {
		t.Fatalf("bind creating sandbox = (%+v, %t, %v)", createdSbx, bound, err)
	}

	completed, released, err := store.CompleteHarnessSandboxProvision(ctx, claimed.Provision.UUID, claimed.Provision.SessionUUID, claimed.Provision.CodeSessionUUID, claim.CodeSession.WorkspaceUUID, 1, 0, worker1, sbxUUID, "e2b-sbx-1")
	if err != nil || !completed || released != 1 {
		t.Fatalf("complete = (completed=%t, released=%d, err=%v)", completed, released, err)
	}

	if err := store.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID, 0); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(replayed) != 1 || replayed[0].DispatchAttempt != 1 {
		t.Fatalf("replayed dispatchable = (%+v, %v), want 1 with attempt=1", replayed, err)
	}
	staleInspect, err := store.InspectHarnessToolExecution(ctx, item.Turn, item.ToolUUID, 0)
	if err != nil || staleInspect.Status != HarnessToolExecutionIgnored {
		t.Fatalf("stale attempt 0 inspection = (%+v, %v), want ignored", staleInspect, err)
	}

	parkAfterReady, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, 1, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || parkAfterReady.Outcome != HarnessSandboxParkSandboxReady {
		t.Fatalf("park after sandbox running = (%+v, %v), want sandbox_ready", parkAfterReady, err)
	}
}

func TestHarnessSandboxProvisionRetireStaleCASAndMultiGenerationIsolationPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_gen_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"echo g1"}`),
	})
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", items, err)
	}
	item1 := items[0]

	park1, err := store.ParkHarnessToolWaitingSandbox(ctx, item1.Turn, item1.ToolUUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park1.Outcome != HarnessSandboxParkParked {
		t.Fatalf("park1 = (%+v, %v)", park1, err)
	}
	worker1 := uuid.NewString()
	claim1, err := store.ClaimHarnessSandboxProvision(ctx, park1.Provision.SessionUUID, park1.Provision.CodeSessionUUID, 1, 0, worker1, 30*time.Second)
	if err != nil || claim1.Outcome != HarnessSandboxProvisionClaimClaimed {
		t.Fatalf("claim1 = (%+v, %v)", claim1, err)
	}
	sbx1UUID := uuid.NewString()
	if _, bound, err := store.BindCreatingSandboxToProvision(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, 1, 0, worker1, EnvironmentSandbox{
		UUID: sbx1UUID, ExternalID: "envsbx_g1",
		OrganizationUUID: claim.CodeSession.OrganizationUUID, WorkspaceUUID: claim.CodeSession.WorkspaceUUID,
		EnvironmentUUID: claim.CodeSession.EnvironmentUUID, EnvironmentExternalID: claim.CodeSession.EnvironmentExternalID,
		Provider: "e2b", Template: "managed-agent-sandbox", State: "creating", CreatedAt: time.Now().UTC(),
	}); err != nil || !bound {
		t.Fatalf("bind sbx1: bound=%t err=%v", bound, err)
	}

	if _, retired, err := store.RetireStaleCreatingSandbox(ctx, claim.CodeSession.WorkspaceUUID, sbx1UUID, "attempt 0 retired"); err != nil || !retired {
		t.Fatalf("retire creating sandbox = (%t, %v)", retired, err)
	}

	lateCompleted, _, err := store.CompleteHarnessSandboxProvision(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, claim.CodeSession.WorkspaceUUID, 1, 0, worker1, sbx1UUID, "e2b-late")
	if err != nil || lateCompleted {
		t.Fatalf("late old worker overwrote retired sandbox: completed=%t err=%v", lateCompleted, err)
	}

	fail1, err := store.ScheduleHarnessSandboxProvisionRetryOrFail(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, 1, 0, worker1, false, 2*time.Second, 30*time.Second, "bad pkg gen 1")
	if err != nil || fail1.Outcome != HarnessSandboxProvisionOutcomeFailed {
		t.Fatalf("fail1 = (%+v, %v)", fail1, err)
	}

	tool2UUID := uuid.NewString()
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_tool_calls (
			uuid, session_uuid, thread_uuid, execution_turn_uuid, turn_uuid, message_id,
			call_index, call_id, tool_name, arguments, approval_required, pool, dispatch_state
		) VALUES ($1, $2, $3, $4, $4, 'msg_gen2', 1, 'toolu_gen_2', 'Bash', '{"command":"echo g2"}', false, 'sandbox', 'queued')`,
		tool2UUID, item1.Turn.SessionUUID, item1.Turn.ThreadUUID, item1.Turn.UUID,
	)
	park2, err := store.ParkHarnessToolWaitingSandbox(ctx, item1.Turn, tool2UUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park2.Outcome != HarnessSandboxParkParked || park2.Provision.Generation != 2 {
		t.Fatalf("park2 = (%+v, %v), want generation 2", park2, err)
	}

	failedGen1Tools, err := store.ListFailedWaitingSandboxToolsForGeneration(ctx, item1.Turn.SessionUUID, 1, 16)
	if err != nil || len(failedGen1Tools) != 1 || failedGen1Tools[0].ToolUUID != item1.ToolUUID || failedGen1Tools[0].LastError != "bad pkg gen 1" {
		t.Fatalf("failedGen1Tools = (%+v, %v)", failedGen1Tools, err)
	}
	failedAllTools, err := store.ListFailedWaitingSandboxTools(ctx, 16)
	if err != nil || len(failedAllTools) != 1 || failedAllTools[0].ToolUUID != item1.ToolUUID {
		t.Fatalf("failedAllTools = (%+v, %v), gen 2 tool must not be settled as gen 1 failure", failedAllTools, err)
	}
}

func TestHarnessSandboxProvisionInterruptArchiveAndDeletePostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_int_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 1"}`),
	})
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", items, err)
	}
	item := items[0]
	park, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park.Outcome != HarnessSandboxParkParked {
		t.Fatalf("park = (%+v, %v)", park, err)
	}

	interrupt := newHarnessInterruptTestEvent(nil)
	if _, err := store.AppendSessionUserEvents(ctx, item.Turn.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := database.QueryRowContext(ctx, `SELECT state FROM harness_sandbox_provisions WHERE uuid = $1`, park.Provision.UUID).Scan(&state); err != nil || state != HarnessSandboxProvisionCancelled {
		t.Fatalf("queued provision state after interrupt = (%q, %v), want cancelled", state, err)
	}

	if _, err := store.DeleteSession(ctx, item.Turn.WorkspaceUUID, harnessControlSessionID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_sandbox_provisions WHERE session_uuid = $1`, item.Turn.SessionUUID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("provision count after DeleteSession = (%d, %v), want 0", count, err)
	}
}
