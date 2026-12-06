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
	if ready, err := store.IsSandboxToolCallReady(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID); err != nil || !ready {
		t.Fatalf("IsSandboxToolCallReady after MarkRunningAtomic = (%t, %v), want (true, nil)", ready, err)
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

func TestMarkEnvironmentSandboxRunningWithPhaseGuardsArchivedAndDeletedSessionsPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	leaseExp := time.Now().UTC().Add(30 * time.Second).Truncate(time.Second)

	t.Run("archived cloud session transitions to stopping", func(t *testing.T) {
		codeID := seedClaimCodeSession(t, ctx, database, 231, "claim", "running")
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config) VALUES('53000000-0000-0000-0000-000000000003','env_claim',$1,$2,'env_claim','{"type":"cloud"}'::jsonb) ON CONFLICT (uuid) DO UPDATE SET config = EXCLUDED.config`, claimTestOrganization, claimTestWorkspace)
		execClaimTest(t, ctx, database, `UPDATE sessions SET archived_at = NOW() WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_arch_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_arch_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_arch_run','e2b','tpl','creating','preparing',NOW() - INTERVAL '1 second' FROM code_sessions WHERE external_id=$3`, sandboxUUID, workUUID, codeID)

		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_arch_run", "prov_arch_1", SandboxPhaseToolExecuting, leaseExp); err != nil {
			t.Fatalf("MarkEnvironmentSandboxRunningWithPhase: %v", err)
		}
		attr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
		if err != nil {
			t.Fatal(err)
		}
		if attr.State != "stopping" || attr.PhaseState != SandboxPhaseStopping || attr.LeaseExpiresAt != nil || attr.ProviderSandboxID != "prov_arch_1" {
			t.Fatalf("archived sandbox attr = %+v, want stopping/stopping with provider_id and nil lease", attr)
		}
	})

	t.Run("already pool_returned sandbox is not reopened", func(t *testing.T) {
		codeID := seedClaimCodeSession(t, ctx, database, 232, "claim", "running")
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_ret_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,stop_reason,phase_state,phase_started_at) SELECT $1,'envsbx_ret_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_ret_run','e2b','tpl','prov_ret_1','stopped','pool_returned','terminal',NOW() FROM code_sessions WHERE external_id=$3`, sandboxUUID, workUUID, codeID)

		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_ret_run", "prov_ret_1", SandboxPhaseToolExecuting, leaseExp); err != nil {
			t.Fatalf("MarkEnvironmentSandboxRunningWithPhase: %v", err)
		}
		attr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
		if err != nil {
			t.Fatal(err)
		}
		if attr.State != "stopped" || attr.PhaseState != SandboxPhaseTerminal {
			t.Fatalf("returned sandbox attr = %+v, want stopped/terminal", attr)
		}
	})
}

func TestPoolLockOpAndAtomicBindResetPreparingPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_fast_pool",
		NetworkPolicyHash: "net_fast_pool",
	}
	oldCode := seedClaimCodeSession(t, ctx, database, 241, "claim", "running")
	newCode := seedClaimCodeSession(t, ctx, database, 242, "claim", "running")
	oldWork, oldSbx := uuid.NewString(), uuid.NewString()
	newWork, newSbx := uuid.NewString(), uuid.NewString()

	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_fast_old',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, oldWork, oldCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_fast_old',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_fast_old','e2b','tpl_fast_pool','creating','preparing',NOW() - INTERVAL '10 seconds' FROM code_sessions WHERE external_id=$3`, oldSbx, oldWork, oldCode)
	if _, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_fast_1", oldSbx); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_fast_old", "prov_fast_1", SandboxPhaseToolExecuting, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	callScope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: oldCode, WorkerEpoch: 1, ThreadID: "root", CallID: "call_guard", SandboxUUID: oldSbx}
	call, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: callScope, Tool: "bash", Input: []byte(`{"command":"echo ok"}`), QueueTimeout: time.Minute, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, oldSbx); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn while tool active = (%t, %v), want (false, nil)", began, err)
	}
	execClaimTest(t, ctx, database, `UPDATE sandbox_tool_calls SET state = 'succeeded', finished_at = NOW() WHERE uuid = $1`, call.UUID)

	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, oldSbx); err != nil || !began {
		t.Fatalf("BeginSandboxPoolReturn after tool done = (%t, %v), want (true, nil)", began, err)
	}
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, oldSbx); err != nil || began {
		t.Fatalf("duplicate BeginSandboxPoolReturn = (%t, %v), want (false, nil)", began, err)
	}

	execClaimTest(t, ctx, database, `INSERT INTO workspaces(uuid,external_id,organization_uuid,name) VALUES($1,'wrkspc_claim_test',$2,'Claim Test') ON CONFLICT (uuid) DO NOTHING`, claimTestWorkspace, claimTestOrganization)
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_fast_new',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, newWork, newCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_fast_new',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_fast_new','e2b','tpl_fast_pool','creating','preparing',NOW() - INTERVAL '30 seconds' FROM code_sessions WHERE external_id=$3`, newSbx, newWork, newCode)
	credCtx, err := store.GetCodeSessionCredentialContextForSandboxIssue(ctx, claimTestOrganization, claimTestWorkspace, newCode, newSbx)
	if err != nil || credCtx.CodeSessionExternalID != newCode {
		t.Fatalf("GetCodeSessionCredentialContextForSandboxIssue before provider bind = (%+v, %v)", credCtx, err)
	}

	releasedOld, _, okOld, err := store.RetractAndReleaseSandboxToPool(ctx, claimTestOrganization, claimTestWorkspace, oldSbx, 2)
	if err != nil || !okOld || releasedOld.State != "idle_paused" {
		t.Fatalf("RetractAndReleaseSandboxToPool(oldSbx) = (%+v, %t, %v)", releasedOld, okOld, err)
	}
	entry, acquiredNew, err := store.AcquirePooledSandbox(ctx, key, newSbx)
	if err != nil || !acquiredNew || entry.ProviderSandboxID != "prov_fast_1" {
		t.Fatalf("AcquirePooledSandbox(newSbx) = (%+v, %t, %v)", entry, acquiredNew, err)
	}
	newAttr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, newSbx)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(newAttr.PhaseStartedAt) > 5*time.Second {
		t.Fatalf("new sandbox phase_started_at was not atomically reset on transfer: %v", newAttr.PhaseStartedAt)
	}
	if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_fast_new", "prov_fast_1", SandboxPhaseToolExecuting, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var syncedProviderID string
	if err := database.QueryRowContext(ctx, `SELECT COALESCE(metadata ->> 'provider_sandbox_id', '') FROM environment_work WHERE uuid = $1`, newWork).Scan(&syncedProviderID); err != nil {
		t.Fatal(err)
	}
	if syncedProviderID != "prov_fast_1" {
		t.Fatalf("environment_work metadata provider_sandbox_id = %q, want %q", syncedProviderID, "prov_fast_1")
	}
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, newSbx); err != nil || !began {
		t.Fatalf("BeginSandboxPoolReturn for newSbx = (%t, %v), want (true, nil)", began, err)
	}
	nextCallScope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: newCode, WorkerEpoch: 1, ThreadID: "root", CallID: "call_after_returning", SandboxUUID: newSbx}
	if _, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{Scope: nextCallScope, Tool: "bash", Input: []byte(`{"command":"echo next"}`), QueueTimeout: time.Minute, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	released, victims, ok, err := store.RetractAndReleaseSandboxToPool(ctx, claimTestOrganization, claimTestWorkspace, newSbx, 2)
	if err != nil || !ok || released.State != "idle_paused" || len(victims) != 0 {
		t.Fatalf("RetractAndReleaseSandboxToPool = (%+v, %d victims, %t, %v)", released, len(victims), ok, err)
	}
	releasedAttr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, newSbx)
	if err != nil {
		t.Fatal(err)
	}
	if releasedAttr.State != "stopped" || releasedAttr.PhaseState != SandboxPhaseTerminal {
		t.Fatalf("released sandbox attr = %+v, want stopped/terminal", releasedAttr)
	}
	thirdCode := seedClaimCodeSession(t, ctx, database, 243, "claim", "running")
	thirdWork, thirdSbx := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_fast_third',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, thirdWork, thirdCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_fast_third',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_fast_third','e2b','tpl_fast_pool','creating','preparing',NOW() - INTERVAL '45 seconds' FROM code_sessions WHERE external_id=$3`, thirdSbx, thirdWork, thirdCode)
	acquiredEntry, acquired, err := store.AcquirePooledSandbox(ctx, key, thirdSbx)
	if err != nil || !acquired || acquiredEntry.ProviderSandboxID != "prov_fast_1" {
		t.Fatalf("AcquirePooledSandbox = (%+v, %t, %v)", acquiredEntry, acquired, err)
	}
	thirdAttr, err := store.GetSandboxAttribution(ctx, claimTestOrganization, claimTestWorkspace, thirdSbx)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(thirdAttr.PhaseStartedAt) > 5*time.Second || thirdAttr.ProviderSandboxID != "prov_fast_1" {
		t.Fatalf("acquired sandbox attr = %+v, want fresh phase_started_at and prov_fast_1", thirdAttr)
	}
	var sessionUUID string
	if err := database.QueryRowContext(ctx, `SELECT session_uuid FROM code_sessions WHERE external_id = $1`, newCode).Scan(&sessionUUID); err != nil {
		t.Fatal(err)
	}
	sess, found, err := store.GetSessionByUUID(ctx, claimTestWorkspace, sessionUUID)
	if err != nil || !found || sess.UUID != sessionUUID {
		t.Fatalf("GetSessionByUUID = (%+v, %t, %v)", sess, found, err)
	}
}

func TestBeginPoolReturnAtomicPortServingAndIdleSplitPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_return_atomic",
		NetworkPolicyHash: "net_return_atomic",
	}
	codeID := seedClaimCodeSession(t, ctx, database, 245, "claim", "running")
	workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_ret_atom',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_ret_atom',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_ret_atom','e2b','tpl_return_atomic','creating','preparing',NOW() - INTERVAL '5 seconds' FROM code_sessions WHERE external_id=$3`, sbxUUID, workUUID, codeID)
	if _, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_ret_atom_1", sbxUUID); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='port_serving', phase_started_at=NOW() - INTERVAL '5 seconds', lease_expires_at=NOW() + INTERVAL '30 seconds' WHERE uuid=$1`, sbxUUID)
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn during active port_serving = (%t, %v), want (false, nil)", began, err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET phase_state='idle_running', phase_started_at=NOW() - INTERVAL '10 seconds', lease_expires_at=NOW() - INTERVAL '4 seconds' WHERE uuid=$1`, sbxUUID)
	delta, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID)
	if err != nil || !began {
		t.Fatalf("BeginSandboxPoolReturn after expired idle_running = (%+v, %t, %v)", delta, began, err)
	}
	if delta.IdleRunningMS < 5000 || delta.IdleRunningMS > 7000 || delta.PausedMS < 3000 || delta.PausedMS > 5000 {
		t.Fatalf("unexpected idle/paused split delta = %+v", delta)
	}
}

func TestCountPendingCreatingSandboxesForKeyDetectsMultiSessionConcurrencyPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_pending_conc",
		NetworkPolicyHash: "net_pending_conc",
	}

	firstCode := seedClaimCodeSession(t, ctx, database, 261, "claim", "running")
	got, err := store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 0 {
		t.Fatalf("single active session count = (%d, %v), want (0, nil)", got, err)
	}

	secondCode := seedClaimCodeSession(t, ctx, database, 262, "claim", "running")
	got, err = store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 1 {
		t.Fatalf("two active sessions count = (%d, %v), want (1, nil)", got, err)
	}

	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, secondCode)
	got, err = store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 0 {
		t.Fatalf("after second session idle count = (%d, %v), want (0, nil)", got, err)
	}

	workUUID, pendingSbxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_pending_1',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, firstCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state) SELECT $1,'envsbx_pending_1',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_pending_1','e2b','tpl_pending_conc','creating','preparing' FROM code_sessions WHERE external_id=$3`, pendingSbxUUID, workUUID, firstCode)
	got, err = store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 1 {
		t.Fatalf("pending creating sandbox count = (%d, %v), want (1, nil)", got, err)
	}
}
