//go:build integration

package db

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMarkEnvironmentSandboxRunningWithPhaseZeroIdleLeakPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 201, "claim", "running")
	workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_atomic_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_atomic_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_atomic_run','e2b','tpl','creating','preparing',NOW() - INTERVAL '2 seconds' FROM code_sessions WHERE external_id=$3`, sandboxUUID, workUUID, codeID)

	leaseExp := time.Now().UTC().Add(30 * time.Second).Truncate(time.Second)
	if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_atomic_run", "provider_atomic_1", SandboxPhaseToolExecuting, leaseExp); err != nil {
		t.Fatalf("MarkEnvironmentSandboxRunningWithPhase: %v", err)
	}
	attr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
	if err != nil {
		t.Fatalf("GetSandboxAttribution: %v", err)
	}
	if attr.State != "running" || attr.PhaseState != SandboxPhaseToolExecuting {
		t.Fatalf("state/phase = %s/%s, want running/tool_executing", attr.State, attr.PhaseState)
	}
	if attr.IdleRunningMS != 0 {
		t.Fatalf("idle_running_ms = %d, want 0", attr.IdleRunningMS)
	}
	if attr.PreparingMS < 1500 {
		t.Fatalf("preparing_ms = %d, want >= 1500", attr.PreparingMS)
	}
	if attr.LeaseExpiresAt == nil || attr.LeaseExpiresAt.Sub(leaseExp).Abs() > time.Second {
		t.Fatalf("lease_expires_at = %v, want ~%v", attr.LeaseExpiresAt, leaseExp)
	}
}

func TestClaimOrphanedLeasedPooledSandboxesPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_orphan_pool",
		NetworkPolicyHash: "net_orphan_pool",
	}
	seedSandbox := func(idx int, state string) string {
		codeID := seedClaimCodeSession(t, ctx, database, idx, "claim", "running")
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$3`, workUUID, "work_orp_"+sandboxUUID[:8], codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$3,$4,'e2b','tpl_orphan_pool',$5,'preparing' FROM code_sessions WHERE external_id=$6`, sandboxUUID, "envsbx_orp_"+sandboxUUID[:8], workUUID, "work_orp_"+sandboxUUID[:8], state, codeID)
		return sandboxUUID
	}
	stoppedSbx := seedSandbox(211, "creating")
	failedSbx := seedSandbox(212, "creating")
	activeSbx := seedSandbox(213, "creating")
	e1, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_orp_stopped", stoppedSbx)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_orp_failed", failedSbx)
	if err != nil {
		t.Fatal(err)
	}
	e3, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_orp_active", activeSbx)
	if err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopped', phase_state='terminal', stop_reason='pool_returned' WHERE uuid=$1`, stoppedSbx)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='failed', phase_state='terminal' WHERE uuid=$1`, failedSbx)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='tool_executing' WHERE uuid=$1`, activeSbx)
	execClaimTest(t, ctx, database, `UPDATE environment_sandbox_pool SET updated_at = NOW() - INTERVAL '2 minutes' WHERE uuid IN ($1, $2, $3)`, e1.UUID, e2.UUID, e3.UUID)

	claimed, err := store.ClaimOrphanedLeasedPooledSandboxes(ctx, time.Now().UTC().Add(-30*time.Second), 50)
	if err != nil {
		t.Fatalf("ClaimOrphanedLeasedPooledSandboxes: %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("claimed count = %d, want 2: %+v", len(claimed), claimed)
	}
	seen := map[string]bool{}
	for _, entry := range claimed {
		seen[entry.ProviderSandboxID] = true
		if entry.State != "draining" {
			t.Fatalf("claimed entry state = %q, want draining", entry.State)
		}
	}
	if !seen["prov_orp_stopped"] || !seen["prov_orp_failed"] || seen["prov_orp_active"] {
		t.Fatalf("unexpected claimed set: %+v", seen)
	}
}

func TestReconcileExpiredRunningSandboxesPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	orphanCode := seedClaimCodeSession(t, ctx, database, 221, "claim", "running")
	busyCode := seedClaimCodeSession(t, ctx, database, 222, "claim", "running")
	orphanWork, orphanSbx := uuid.NewString(), uuid.NewString()
	busyWork, busySbx := uuid.NewString(), uuid.NewString()

	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_exp_orphan',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, orphanWork, orphanCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,phase_started_at,lease_expires_at) SELECT $1,'envsbx_exp_orphan',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_exp_orphan','e2b','tpl','prov_exp_orphan','running','tool_executing',NOW() - INTERVAL '120 seconds',NOW() - INTERVAL '100 seconds' FROM code_sessions WHERE external_id=$3`, orphanSbx, orphanWork, orphanCode)

	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_exp_busy',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, busyWork, busyCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,phase_started_at,lease_expires_at) SELECT $1,'envsbx_exp_busy',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_exp_busy','e2b','tpl','prov_exp_busy','running','tool_executing',NOW() - INTERVAL '120 seconds',NOW() - INTERVAL '100 seconds' FROM code_sessions WHERE external_id=$3`, busySbx, busyWork, busyCode)

	scope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: busyCode, WorkerEpoch: 1, ThreadID: "root", CallID: "call_busy", SandboxUUID: busySbx}
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: scope, Tool: "bash", Input: []byte(`{"command":"sleep 10"}`), QueueTimeout: time.Minute, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}

	reconciled, err := store.ReconcileExpiredRunningSandboxes(ctx, time.Now().UTC().Add(-5*time.Second), 50)
	if err != nil {
		t.Fatalf("ReconcileExpiredRunningSandboxes: %v", err)
	}
	if reconciled != 1 {
		t.Fatalf("reconciled = %d, want 1", reconciled)
	}

	orphanAttr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, orphanSbx)
	if err != nil {
		t.Fatal(err)
	}
	if orphanAttr.State != "paused" || orphanAttr.PhaseState != SandboxPhasePaused || orphanAttr.LeaseExpiresAt != nil {
		t.Fatalf("orphan attr = %+v, want paused with nil lease", orphanAttr)
	}
	if orphanAttr.ToolExecutingMS < 18000 || orphanAttr.ToolExecutingMS > 22000 {
		t.Fatalf("orphan tool_executing_ms = %d, want ~20000", orphanAttr.ToolExecutingMS)
	}
	if orphanAttr.PausedMS < 95000 {
		t.Fatalf("orphan paused_ms = %d, want >= 95000", orphanAttr.PausedMS)
	}

	busyAttr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, busySbx)
	if err != nil {
		t.Fatal(err)
	}
	if busyAttr.State != "running" || busyAttr.PhaseState != SandboxPhaseToolExecuting {
		t.Fatalf("busy sandbox was reconciled while tool call was active: %+v", busyAttr)
	}
}
