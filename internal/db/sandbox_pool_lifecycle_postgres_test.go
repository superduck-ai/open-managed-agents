//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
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

	var observed SandboxPhaseDelta
	store.SetSandboxPhaseObserver(func(_ context.Context, delta SandboxPhaseDelta) { observed.add(delta) })
	defer store.SetSandboxPhaseObserver(nil)

	leaseExp := time.Now().UTC().Add(30 * time.Second).Truncate(time.Second)
	if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_atomic_run", "provider_atomic_1", SandboxPhaseToolExecuting, leaseExp); err != nil {
		t.Fatalf("MarkEnvironmentSandboxRunningWithPhase: %v", err)
	}
	sbx, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
	if err != nil {
		t.Fatalf("GetEnvironmentSandboxByUUID: %v", err)
	}
	if sbx.State != "running" || sbx.PhaseState != SandboxPhaseToolExecuting {
		t.Fatalf("state/phase = %s/%s, want running/tool_executing", sbx.State, sbx.PhaseState)
	}
	if observed.IdleRunningMS != 0 {
		t.Fatalf("idle_running_ms = %d, want 0", observed.IdleRunningMS)
	}
	if observed.PreparingMS < 1500 {
		t.Fatalf("preparing_ms = %d, want >= 1500", observed.PreparingMS)
	}
	if sbx.LeaseExpiresAt == nil || sbx.LeaseExpiresAt.Sub(leaseExp).Abs() > time.Second {
		t.Fatalf("lease_expires_at = %v, want ~%v", sbx.LeaseExpiresAt, leaseExp)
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
	reserveTestPoolSlot(t, ctx, store, key, stoppedSbx)
	e1, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_orp_stopped", stoppedSbx)
	if err != nil {
		t.Fatal(err)
	}
	reserveTestPoolSlot(t, ctx, store, key, failedSbx)
	e2, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_orp_failed", failedSbx)
	if err != nil {
		t.Fatal(err)
	}
	reserveTestPoolSlot(t, ctx, store, key, activeSbx)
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

	var observed SandboxPhaseDelta
	store.SetSandboxPhaseObserver(func(_ context.Context, delta SandboxPhaseDelta) { observed.add(delta) })
	defer store.SetSandboxPhaseObserver(nil)

	reconciled, err := store.ReconcileExpiredRunningSandboxes(ctx, time.Now().UTC().Add(-5*time.Second), 50)
	if err != nil {
		t.Fatalf("ReconcileExpiredRunningSandboxes: %v", err)
	}
	if reconciled != 1 {
		t.Fatalf("reconciled = %d, want 1", reconciled)
	}

	orphanSbxRow, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, orphanSbx)
	if err != nil {
		t.Fatal(err)
	}
	if orphanSbxRow.State != "paused" || orphanSbxRow.PhaseState != SandboxPhasePaused || orphanSbxRow.LeaseExpiresAt != nil {
		t.Fatalf("orphan sandbox = %+v, want paused with nil lease", orphanSbxRow)
	}
	if observed.ToolExecutingMS < 18000 || observed.ToolExecutingMS > 22000 {
		t.Fatalf("orphan tool_executing_ms = %d, want ~20000", observed.ToolExecutingMS)
	}
	if observed.PausedMS < 95000 {
		t.Fatalf("orphan paused_ms = %d, want >= 95000", observed.PausedMS)
	}

	busySbxRow, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, busySbx)
	if err != nil {
		t.Fatal(err)
	}
	if busySbxRow.State != "running" || busySbxRow.PhaseState != SandboxPhaseToolExecuting {
		t.Fatalf("busy sandbox was reconciled while tool call was active: %+v", busySbxRow)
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

		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_arch_run", "prov_arch_1", SandboxPhaseToolExecuting, leaseExp); !errors.Is(err, ErrSandboxNotRunning) {
			t.Fatalf("MarkEnvironmentSandboxRunningWithPhase error = %v, want ErrSandboxNotRunning", err)
		}
		sbx, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
		if err != nil {
			t.Fatal(err)
		}
		if sbx.State != "stopping" || sbx.PhaseState != SandboxPhaseStopping || sbx.LeaseExpiresAt != nil || sbx.ProviderSandboxID == nil || *sbx.ProviderSandboxID != "prov_arch_1" {
			t.Fatalf("archived sandbox = %+v, want stopping/stopping with provider_id and nil lease", sbx)
		}
	})

	t.Run("stopped work sets work_stopped and returns ErrSandboxNotRunning", func(t *testing.T) {
		codeID := seedClaimCodeSession(t, ctx, database, 233, "claim", "running")
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config) VALUES('53000000-0000-0000-0000-000000000003','env_claim',$1,$2,'env_claim','{"type":"cloud"}'::jsonb) ON CONFLICT (uuid) DO UPDATE SET config = EXCLUDED.config`, claimTestOrganization, claimTestWorkspace)
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_stop_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'stopped' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_stop_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_stop_run','e2b','tpl','creating','preparing',NOW() - INTERVAL '1 second' FROM code_sessions WHERE external_id=$3`, sandboxUUID, workUUID, codeID)

		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_stop_run", "prov_stop_1", SandboxPhaseToolExecuting, leaseExp); !errors.Is(err, ErrSandboxNotRunning) {
			t.Fatalf("MarkEnvironmentSandboxRunningWithPhase error = %v, want ErrSandboxNotRunning", err)
		}
		var state, stopReason string
		if err := database.QueryRowContext(ctx, `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&state, &stopReason); err != nil {
			t.Fatal(err)
		}
		if state != "stopping" || stopReason != "work_stopped" {
			t.Fatalf("state/stop_reason = %s/%s, want stopping/work_stopped", state, stopReason)
		}
	})

	t.Run("already pool_returned sandbox is not reopened", func(t *testing.T) {
		codeID := seedClaimCodeSession(t, ctx, database, 232, "claim", "running")
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_ret_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,stop_reason,phase_state,phase_started_at) SELECT $1,'envsbx_ret_run',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_ret_run','e2b','tpl','prov_ret_1','stopped','pool_returned','terminal',NOW() FROM code_sessions WHERE external_id=$3`, sandboxUUID, workUUID, codeID)

		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_ret_run", "prov_ret_1", SandboxPhaseToolExecuting, leaseExp); !errors.Is(err, ErrSandboxNotRunning) {
			t.Fatalf("MarkEnvironmentSandboxRunningWithPhase error = %v, want ErrSandboxNotRunning", err)
		}
		sbx, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sandboxUUID)
		if err != nil {
			t.Fatal(err)
		}
		if sbx.State != "stopped" || sbx.PhaseState != SandboxPhaseTerminal {
			t.Fatalf("returned sandbox = %+v, want stopped/terminal", sbx)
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
	reserveTestPoolSlot(t, ctx, store, key, oldSbx)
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

	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, oldSbx); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn while session active = (%t, %v), want (false, nil)", began, err)
	}
	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, oldCode)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status = 'idle' WHERE external_id = $1`, oldCode)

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
	newSbxRow, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, newSbx)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(newSbxRow.PhaseStartedAt) > 5*time.Second {
		t.Fatalf("new sandbox phase_started_at was not atomically reset on transfer: %v", newSbxRow.PhaseStartedAt)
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
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, newSbx); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn while newSbx session active = (%t, %v), want (false, nil)", began, err)
	}
	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, newCode)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status = 'idle' WHERE external_id = $1`, newCode)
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
	releasedRow, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, newSbx)
	if err != nil {
		t.Fatal(err)
	}
	if releasedRow.State != "stopped" || releasedRow.PhaseState != SandboxPhaseTerminal {
		t.Fatalf("released sandbox = %+v, want stopped/terminal", releasedRow)
	}
	thirdCode := seedClaimCodeSession(t, ctx, database, 243, "claim", "running")
	thirdWork, thirdSbx := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_fast_third',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, thirdWork, thirdCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,'envsbx_fast_third',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_fast_third','e2b','tpl_fast_pool','creating','preparing',NOW() - INTERVAL '45 seconds' FROM code_sessions WHERE external_id=$3`, thirdSbx, thirdWork, thirdCode)
	acquiredEntry, acquired, err := store.AcquirePooledSandbox(ctx, key, thirdSbx)
	if err != nil || !acquired || acquiredEntry.ProviderSandboxID != "prov_fast_1" {
		t.Fatalf("AcquirePooledSandbox = (%+v, %t, %v)", acquiredEntry, acquired, err)
	}
	thirdRow, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, thirdSbx)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(thirdRow.PhaseStartedAt) > 5*time.Second || thirdRow.ProviderSandboxID == nil || *thirdRow.ProviderSandboxID != "prov_fast_1" {
		t.Fatalf("acquired sandbox = %+v, want fresh phase_started_at and prov_fast_1", thirdRow)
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

func seedReturnSandbox(t *testing.T, ctx context.Context, database *sql.DB, store *DB) (string, string) {
	t.Helper()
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
	reserveTestPoolSlot(t, ctx, store, key, sbxUUID)
	if _, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_ret_atom_1", sbxUUID); err != nil {
		t.Fatal(err)
	}
	return codeID, sbxUUID
}

func TestIdleTransitionWaitsForToolSubmissionPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID, sbx := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='idle_running' WHERE uuid=$1`, sbx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	scope := SandboxToolCallScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, CodeSessionID: codeID, WorkerEpoch: 1, ThreadID: "root", CallID: "call_race", SandboxUUID: sbx}
	_, err := store.SubmitSandboxToolCall(ctx, SandboxToolCallSubmission{
		Scope: scope, Tool: "bash", Input: []byte(`{"command":"pwd"}`), QueueTimeout: time.Minute, Timeout: time.Minute,
		Validate: func(context.Context) (SandboxToolCallValidation, error) {
			go func() {
				_, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbx)
				if began {
					err = errors.New("returned sandbox while a tool was pending")
				}
				done <- err
			}()
			for {
				var waiting bool
				err := database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
                    WHERE relation='code_sessions'::regclass AND cardinality(pg_blocking_pids(pid)) > 0)`).Scan(&waiting)
				if err != nil || waiting {
					return SandboxToolCallValidation{}, err
				}
				time.Sleep(5 * time.Millisecond)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, _, paused, err := store.TryPauseSandboxIfIdle(ctx, claimTestOrganization, claimTestWorkspace, sbx); err != nil || paused {
		t.Fatalf("pause with pending tool: %t %v", paused, err)
	}
}

func TestBeginPoolReturnAtomicPortServingAndIdleSplitPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID, sbxUUID := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE sessions SET status='idle' WHERE uuid=(SELECT session_uuid FROM code_sessions WHERE external_id=$1)`, codeID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status='idle' WHERE external_id=$1`, codeID)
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
	got, err := store.CountActivePeerSessionsForEnv(ctx, claimTestOrganization, claimTestWorkspace, envUUID)
	if err != nil || got != 1 {
		t.Fatalf("single running session peer count = (%d, %v), want (1, nil)", got, err)
	}
	if pending, err := store.CountPendingCreatingSandboxesForKey(ctx, key); err != nil || pending != 0 {
		t.Fatalf("running session without creating sandbox pending count = (%d, %v), want (0, nil)", pending, err)
	}

	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, firstCode)
	got, err = store.CountActivePeerSessionsForEnv(ctx, claimTestOrganization, claimTestWorkspace, envUUID)
	if err != nil || got != 0 {
		t.Fatalf("after all sessions idle peer count = (%d, %v), want (0, nil)", got, err)
	}

	secondCode := seedClaimCodeSession(t, ctx, database, 262, "claim", "running")
	got, err = store.CountActivePeerSessionsForEnv(ctx, claimTestOrganization, claimTestWorkspace, envUUID)
	if err != nil || got != 1 {
		t.Fatalf("with another running session peer count = (%d, %v), want (1, nil)", got, err)
	}

	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = (SELECT session_uuid FROM code_sessions WHERE external_id = $1)`, secondCode)
	got, err = store.CountActivePeerSessionsForEnv(ctx, claimTestOrganization, claimTestWorkspace, envUUID)
	if err != nil || got != 0 {
		t.Fatalf("after second session idle peer count = (%d, %v), want (0, nil)", got, err)
	}

	workUUID, pendingSbxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_pending_1',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, firstCode)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state) SELECT $1,'envsbx_pending_1',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_pending_1','e2b','tpl_pending_conc','creating','preparing' FROM code_sessions WHERE external_id=$3`, pendingSbxUUID, workUUID, firstCode)
	got, err = store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 1 {
		t.Fatalf("pending creating sandbox count = (%d, %v), want (1, nil)", got, err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET pool_create_hash = $1 WHERE uuid = $2`, key.NetworkPolicyHash, pendingSbxUUID)
	got, err = store.CountPendingCreatingSandboxesForKey(ctx, key)
	if err != nil || got != 0 {
		t.Fatalf("reserved creating sandbox must not count as unbound waiter = (%d, %v), want (0, nil)", got, err)
	}
}

func TestSandboxPoolLeaseOwnershipAndAtomicRollbackPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_owner_cas",
		NetworkPolicyHash: "net_owner_cas",
	}
	seed := func(idx int, state string) (string, string) {
		codeID := seedClaimCodeSession(t, ctx, database, idx, "claim", "running")
		workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$3`, workUUID, "work_cas_"+sbxUUID[:8], codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$3,$4,'e2b','tpl_owner_cas',$5,'preparing',NOW() - INTERVAL '2 seconds' FROM code_sessions WHERE external_id=$6`, sbxUUID, "envsbx_cas_"+sbxUUID[:8], workUUID, "work_cas_"+sbxUUID[:8], state, codeID)
		return codeID, sbxUUID
	}

	_, stoppedSbx := seed(271, "stopped")
	if _, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_cas_rollback", stoppedSbx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RegisterLeasedPoolSandbox on non-creating sandbox = %v, want sql.ErrNoRows", err)
	}
	var leakedCount int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM environment_sandbox_pool WHERE provider_sandbox_id = 'prov_cas_rollback'`).Scan(&leakedCount); err != nil {
		t.Fatal(err)
	}
	if leakedCount != 0 {
		t.Fatalf("RegisterLeasedPoolSandbox left %d orphaned pool rows after BindPoolEntry 0 rows", leakedCount)
	}

	_, sbx1 := seed(272, "creating")
	_, sbx2 := seed(273, "creating")
	reserveTestPoolSlot(t, ctx, store, key, sbx1)
	entry1, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_cas_1", sbx1)
	if err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping' WHERE uuid=$1`, sbx1)
	if _, _, ok, err := store.RetractAndReleaseSandboxToPool(ctx, claimTestOrganization, claimTestWorkspace, sbx1, 4); err != nil || !ok {
		t.Fatalf("RetractAndReleaseSandboxToPool(sbx1) = (%t, %v)", ok, err)
	}
	if _, acquired, err := store.AcquirePooledSandbox(ctx, key, sbx2); err != nil || !acquired {
		t.Fatalf("AcquirePooledSandbox(sbx2) = (%t, %v)", acquired, err)
	}

	if drained, err := store.MarkPoolSandboxDrainingForSandbox(ctx, claimTestOrganization, claimTestWorkspace, "prov_cas_1", sbx1); err != nil || drained {
		t.Fatalf("stale MarkPoolSandboxDrainingForSandbox(sbx1) = (%t, %v), want (false, nil)", drained, err)
	}
	if err := store.MarkPoolSandboxDestroyedByProviderID(ctx, claimTestOrganization, claimTestWorkspace, "prov_cas_1"); err != nil {
		t.Fatal(err)
	}
	if destroyed, err := store.MarkPoolSandboxDestroyedForSandbox(ctx, claimTestOrganization, claimTestWorkspace, "prov_cas_1", sbx1); err != nil || destroyed {
		t.Fatalf("stale MarkPoolSandboxDestroyedForSandbox(sbx1) = (%t, %v), want (false, nil)", destroyed, err)
	}
	var poolState, leasedUUID string
	if err := database.QueryRowContext(ctx, `SELECT state, COALESCE(CAST(leased_sandbox_uuid AS text), '') FROM environment_sandbox_pool WHERE uuid = $1`, entry1.UUID).Scan(&poolState, &leasedUUID); err != nil {
		t.Fatal(err)
	}
	if poolState != "leased" || leasedUUID != sbx2 {
		t.Fatalf("pool entry after stale drain/destroy = (%q, %q), want (leased, %q)", poolState, leasedUUID, sbx2)
	}

	var observerCalls int
	store.SetSandboxPhaseObserver(func(_ context.Context, _ SandboxPhaseDelta) { observerCalls++ })
	defer store.SetSandboxPhaseObserver(nil)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping', phase_started_at=NOW() - INTERVAL '2 seconds' WHERE uuid=$1`, sbx2)
	execClaimTest(t, ctx, database, `CREATE OR REPLACE FUNCTION fail_pool_drain_test() RETURNS trigger AS $$ BEGIN IF NEW.state = 'draining' THEN RAISE EXCEPTION 'injected drain failure'; END IF; RETURN NEW; END; $$ LANGUAGE plpgsql`)
	execClaimTest(t, ctx, database, `CREATE TRIGGER trg_fail_pool_drain_test BEFORE UPDATE ON environment_sandbox_pool FOR EACH ROW EXECUTE FUNCTION fail_pool_drain_test()`)
	_, _, ok, err := store.RetractAndReleaseSandboxToPool(ctx, claimTestOrganization, claimTestWorkspace, sbx2, 0)
	if err == nil || ok {
		t.Fatalf("RetractAndReleaseSandboxToPool with failing ClaimExcessIdle = (%t, %v), want (false, error)", ok, err)
	}
	if observerCalls != 0 {
		t.Fatalf("observer called %d times on rolled-back transaction, want 0", observerCalls)
	}
	var sbx2State string
	if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sbx2).Scan(&sbx2State); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `SELECT state, COALESCE(CAST(leased_sandbox_uuid AS text), '') FROM environment_sandbox_pool WHERE uuid = $1`, entry1.UUID).Scan(&poolState, &leasedUUID); err != nil {
		t.Fatal(err)
	}
	if sbx2State != "stopping" || poolState != "leased" || leasedUUID != sbx2 {
		t.Fatalf("step 1 did not roll back: sbx2=%q pool=(%q, %q)", sbx2State, poolState, leasedUUID)
	}
	execClaimTest(t, ctx, database, `DROP TRIGGER trg_fail_pool_drain_test ON environment_sandbox_pool`)
	execClaimTest(t, ctx, database, `DROP FUNCTION fail_pool_drain_test()`)
}

func TestSandboxLifecycleOrphanAndStalePoolReturningReclamationPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config) VALUES('53000000-0000-0000-0000-000000000003','env_claim',$1,$2,'env_claim','{"type":"cloud"}'::jsonb) ON CONFLICT (uuid) DO UPDATE SET config = EXCLUDED.config`, claimTestOrganization, claimTestWorkspace)
	key := SandboxPoolKey{
		OrganizationUUID:  claimTestOrganization,
		WorkspaceUUID:     claimTestWorkspace,
		EnvironmentUUID:   envUUID,
		Template:          "tpl_reclaim_cas",
		NetworkPolicyHash: "net_reclaim_cas",
	}
	seedPooled := func(idx int, providerID string) (string, string, SandboxPoolEntry) {
		codeID := seedClaimCodeSession(t, ctx, database, idx, "claim", "running")
		var sessionUUID string
		if err := database.QueryRowContext(ctx, `SELECT session_uuid FROM code_sessions WHERE external_id = $1`, codeID).Scan(&sessionUUID); err != nil {
			t.Fatal(err)
		}
		workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$3`, workUUID, "work_rec_"+sbxUUID[:8], codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,phase_started_at) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$3,$4,'e2b','tpl_reclaim_cas','creating','preparing',NOW() - INTERVAL '2 seconds' FROM code_sessions WHERE external_id=$5`, sbxUUID, "envsbx_rec_"+sbxUUID[:8], workUUID, "work_rec_"+sbxUUID[:8], codeID)
		reserveTestPoolSlot(t, ctx, store, key, sbxUUID)
		entry, err := store.RegisterLeasedPoolSandbox(ctx, key, providerID, sbxUUID)
		if err != nil {
			t.Fatal(err)
		}
		return sessionUUID, sbxUUID, entry
	}

	t.Run("soft deleted session orphan reclaimed when target Orphan is false", func(t *testing.T) {
		sessionUUID, sbxUUID, entry := seedPooled(281, "prov_rec_del")
		execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='idle_running' WHERE uuid=$1`, sbxUUID)
		execClaimTest(t, ctx, database, `UPDATE sessions SET deleted_at = NOW() WHERE uuid = $1`, sessionUUID)

		claimedTarget, claimed, err := store.BeginSandboxReclamation(ctx, SandboxReclaimTarget{
			OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: sbxUUID,
		}, time.Now().UTC().Add(-time.Hour), false)
		if err != nil || !claimed || claimedTarget.ProviderSandboxID != "prov_rec_del" {
			t.Fatalf("BeginSandboxReclamation(soft-deleted orphan) = (%+v, %t, %v)", claimedTarget, claimed, err)
		}
		var sbxState, stopReason, poolState string
		if err := database.QueryRowContext(ctx, `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sbxUUID).Scan(&sbxState, &stopReason); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandbox_pool WHERE uuid = $1`, entry.UUID).Scan(&poolState); err != nil {
			t.Fatal(err)
		}
		if sbxState != "stopping" || stopReason != "session_deleted" || poolState != "draining" {
			t.Fatalf("after orphan claim: sbx=(%q,%q) pool=%q", sbxState, stopReason, poolState)
		}
	})

	t.Run("BeginRemovalStop preserves active pool_returning", func(t *testing.T) {
		sessionUUID, sbxUUID, _ := seedPooled(282, "prov_rec_returning")
		execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping', phase_started_at=NOW() WHERE uuid=$1`, sbxUUID)
		execClaimTest(t, ctx, database, `UPDATE sessions SET archived_at = NOW() WHERE uuid = $1`, sessionUUID)

		deltas, err := NewSandboxLifecycleMapper(store.mapperDB).BeginRemovalStop(ctx, claimTestOrganization, claimTestWorkspace, sessionUUID)
		if err != nil || len(deltas) != 0 {
			t.Fatalf("BeginRemovalStop on active pool_returning = (%d deltas, %v), want (0, nil)", len(deltas), err)
		}
		var stopReason string
		if err := database.QueryRowContext(ctx, `SELECT COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sbxUUID).Scan(&stopReason); err != nil {
			t.Fatal(err)
		}
		if stopReason != "pool_returning" {
			t.Fatalf("stop_reason overwritten to %q, want pool_returning", stopReason)
		}
	})

	t.Run("stale pool_returning rewrites stop_reason when owned and skips when re-leased", func(t *testing.T) {
		_, ownedSbx, ownedEntry := seedPooled(283, "prov_rec_stale_owned")
		execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping', phase_started_at=NOW() - INTERVAL '5 minutes' WHERE uuid=$1`, ownedSbx)
		_, claimed, err := store.BeginSandboxReclamation(ctx, SandboxReclaimTarget{
			OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: ownedSbx,
		}, time.Now().UTC(), false)
		if err != nil || !claimed {
			t.Fatalf("BeginSandboxReclamation(stale owned pool_returning) = (%t, %v), want (true, nil)", claimed, err)
		}
		var stopReason, poolState string
		if err := database.QueryRowContext(ctx, `SELECT COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, ownedSbx).Scan(&stopReason); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandbox_pool WHERE uuid = $1`, ownedEntry.UUID).Scan(&poolState); err != nil {
			t.Fatal(err)
		}
		if stopReason != "pool_return_timeout" || poolState != "draining" {
			t.Fatalf("stale owned pool_returning = (stop_reason=%q, pool=%q), want (pool_return_timeout, draining)", stopReason, poolState)
		}

		_, staleSbx, sharedEntry := seedPooled(284, "prov_rec_stale_released")
		_, otherSbx, _ := seedPooled(285, "prov_rec_other_dummy")
		execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping', phase_started_at=NOW() - INTERVAL '5 minutes' WHERE uuid=$1`, staleSbx)
		execClaimTest(t, ctx, database, `UPDATE environment_sandbox_pool SET state='leased', leased_sandbox_uuid=$1 WHERE uuid=$2`, otherSbx, sharedEntry.UUID)
		_, claimed, err = store.BeginSandboxReclamation(ctx, SandboxReclaimTarget{
			OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: staleSbx,
		}, time.Now().UTC(), false)
		if err != nil || claimed {
			t.Fatalf("BeginSandboxReclamation(stale re-leased pool_returning) = (%t, %v), want (false, nil)", claimed, err)
		}
		var leasedUUID string
		if err := database.QueryRowContext(ctx, `SELECT state, COALESCE(CAST(leased_sandbox_uuid AS text), '') FROM environment_sandbox_pool WHERE uuid = $1`, sharedEntry.UUID).Scan(&poolState, &leasedUUID); err != nil {
			t.Fatal(err)
		}
		if poolState != "leased" || leasedUUID != otherSbx {
			t.Fatalf("re-leased pool entry disturbed: (%q, %q), want (leased, %q)", poolState, leasedUUID, otherSbx)
		}

		_, destroyedSbx, destroyedEntry := seedPooled(286, "prov_rec_stale_destroyed")
		execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', stop_reason='pool_returning', phase_state='stopping', phase_started_at=NOW() - INTERVAL '5 minutes' WHERE uuid=$1`, destroyedSbx)
		execClaimTest(t, ctx, database, `UPDATE environment_sandbox_pool SET state='destroyed', leased_sandbox_uuid=NULL, destroyed_at=NOW() WHERE uuid=$1`, destroyedEntry.UUID)
		_, claimed, err = store.BeginSandboxReclamation(ctx, SandboxReclaimTarget{
			OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: destroyedSbx,
		}, time.Now().UTC(), false)
		if err != nil || !claimed {
			t.Fatalf("BeginSandboxReclamation(stale pool_returning with destroyed pool entry) = (%t, %v), want (true, nil)", claimed, err)
		}
		if err := database.QueryRowContext(ctx, `SELECT COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, destroyedSbx).Scan(&stopReason); err != nil {
			t.Fatal(err)
		}
		if stopReason != "pool_return_timeout" {
			t.Fatalf("stale destroyed pool_returning stop_reason = %q, want pool_return_timeout", stopReason)
		}
	})
}

func reserveTestPoolSlot(t *testing.T, ctx context.Context, store *DB, key SandboxPoolKey, id string) {
	t.Helper()
	if reserved, _, err := store.TryReservePoolCreate(ctx, key, id, 10, 2); err != nil || !reserved {
		t.Fatalf("reserve %s: %v %v", id, reserved, err)
	}
}

func TestStoppingSandboxCannotBeReopenedPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	_, id := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET created_at=NOW()-INTERVAL '5 minutes' WHERE uuid=$1`, id)
	target, ok, err := store.BeginSandboxReclamation(ctx, SandboxReclaimTarget{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: id}, time.Now(), false)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_ret_atom", "prov_ret_atom_1", SandboxPhaseToolExecuting, time.Now().Add(time.Minute)); !errors.Is(err, ErrSandboxNotRunning) {
		t.Errorf("late mark running: %v", err)
	}
	for _, state := range []string{"creating", "running", "paused"} {
		if err := store.UpdateEnvironmentSandboxState(ctx, claimTestWorkspace, "envsbx_ret_atom", state, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, id)
		if err != nil || row.State != "stopping" || row.StopReason == nil || *row.StopReason != "stale_creating" {
			t.Errorf("late %s: state=%s err=%v", state, row.State, err)
		}
	}
	if done, err := store.CompleteSandboxReclamation(ctx, target); err != nil || !done {
		t.Fatalf("complete: %v %v", done, err)
	}
	if err := store.UpdateEnvironmentSandboxState(ctx, claimTestWorkspace, "envsbx_ret_atom", "running", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, id)
	if err != nil || row.State != "stopped" {
		t.Fatalf("late update after stop: %s %v", row.State, err)
	}
}

func TestRemovedSandboxCanFinishStoppingPostgres(t *testing.T) {
	for _, tc := range []struct{ reason, terminal string }{{"session_archived", "stopped"}, {"session_deleted", "failed"}} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx, database, store := newCodeSessionClaimTestStore(t)
			code, id := seedReturnSandbox(t, ctx, database, store)
			execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config) SELECT environment_uuid,environment_external_id,organization_uuid,workspace_uuid,'env_claim','{"type":"cloud"}'::jsonb FROM code_sessions WHERE external_id=$1`, code)
			execClaimTest(t, ctx, database, `UPDATE sessions SET archived_at=CASE WHEN $1='session_archived' THEN NOW() END, deleted_at=CASE WHEN $1='session_deleted' THEN NOW() END WHERE uuid=(SELECT session_uuid FROM code_sessions WHERE external_id=$2)`, tc.reason, code)
			if err := store.UpdateEnvironmentSandboxState(ctx, claimTestWorkspace, "envsbx_ret_atom", "running", nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateEnvironmentSandboxState(ctx, claimTestWorkspace, "envsbx_ret_atom", tc.terminal, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			row, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, id)
			if err != nil || row.State != tc.terminal || row.PhaseState != SandboxPhaseTerminal || row.StoppedAt == nil || row.StopReason == nil || *row.StopReason != tc.reason {
				t.Fatalf("state=%s phase=%s stopped=%v err=%v", row.State, row.PhaseState, row.StoppedAt, err)
			}
		})
	}
}

func TestTerminalAttributionEndsAtProviderStopPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	_, id := seedReturnSandbox(t, ctx, database, store)
	stoppedAt := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='stopping', phase_state='stopping', phase_started_at=$1 WHERE uuid=$2`, stoppedAt.Add(-100*time.Millisecond), id)
	var observed SandboxPhaseDelta
	store.SetSandboxPhaseObserver(func(_ context.Context, delta SandboxPhaseDelta) { observed.add(delta) })
	if err := store.UpdateEnvironmentSandboxState(ctx, claimTestWorkspace, "envsbx_ret_atom", "stopped", nil, nil, &stoppedAt); err != nil {
		t.Fatal(err)
	}
	if observed.StoppingMS != 100 {
		t.Fatalf("expected 100ms until provider stop, observed %dms", observed.StoppingMS)
	}
}

func TestActiveTurnAllowsPauseButBlocksDestructiveReturnAndEvictionPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID, sbxUUID := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='idle_running' WHERE uuid=$1`, sbxUUID)

	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn during active turn = (%t, %v), want (false, nil)", began, err)
	}
	if _, _, paused, err := store.TryPauseSandboxIfIdle(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || !paused {
		t.Fatalf("TryPauseSandboxIfIdle during active turn = (%t, %v), want (true, nil)", paused, err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET pause_pending_until=NULL WHERE uuid=$1`, sbxUUID)

	sbx, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.BeginSandboxDestruction(ctx, sbx, "pool_evicted"); err != nil || claimed {
		t.Fatalf("BeginSandboxDestruction(pool_evicted) during active turn = (%t, %v), want (false, nil)", claimed, err)
	}

	execClaimTest(t, ctx, database, `UPDATE sessions SET status='idle' WHERE uuid=(SELECT session_uuid FROM code_sessions WHERE external_id=$1)`, codeID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status='idle' WHERE external_id=$1`, codeID)

	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || !began {
		t.Fatalf("BeginSandboxPoolReturn after session idle = (%t, %v), want (true, nil)", began, err)
	}
}

func TestPortProtectionSurvivesToolLeaseOverwritePostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID, sbxUUID := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE sessions SET status='idle' WHERE uuid=(SELECT session_uuid FROM code_sessions WHERE external_id=$1)`, codeID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET worker_status='idle' WHERE external_id=$1`, codeID)
	execClaimTest(t, ctx, database, `UPDATE environment_sandboxes SET state='running', phase_state='idle_running' WHERE uuid=$1`, sbxUUID)

	portLease := time.Now().UTC().Add(30 * time.Second)
	if _, err := store.TransitionSandboxPhase(ctx, SandboxPhaseTransition{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: sbxUUID,
		NextState: "running", NextPhase: SandboxPhasePortServing, LeaseExpiresAt: &portLease,
	}); err != nil {
		t.Fatal(err)
	}
	toolLease := time.Now().UTC().Add(2 * time.Second)
	if _, err := store.TransitionSandboxPhase(ctx, SandboxPhaseTransition{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SandboxUUID: sbxUUID,
		NextState: "running", NextPhase: SandboxPhaseToolExecuting, LeaseExpiresAt: &toolLease,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, paused, err := store.TryPauseSandboxIfIdle(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || paused {
		t.Fatalf("TryPauseSandboxIfIdle during active port protection = (%t, %v), want (false, nil)", paused, err)
	}
	if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn during active port protection = (%t, %v), want (false, nil)", began, err)
	}
	if reconciled, err := store.ReconcileExpiredRunningSandboxes(ctx, time.Now().UTC().Add(5*time.Second), 10); err != nil || reconciled != 0 {
		t.Fatalf("ReconcileExpiredRunningSandboxes during active port protection = (%d, %v), want (0, nil)", reconciled, err)
	}
}

func TestRevokePendingCodeSessionPreservesRetryableWorkPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID, _ := seedReturnSandbox(t, ctx, database, store)
	execClaimTest(t, ctx, database, `UPDATE environment_work SET state='starting' WHERE external_id='work_ret_atom'`)
	if err := store.RevokePendingManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeID); err != nil {
		t.Fatalf("RevokePendingManagedAgentCodeSession() error = %v", err)
	}
	var codeStatus, workState string
	if err := database.QueryRowContext(ctx, `SELECT status FROM code_sessions WHERE external_id=$1`, codeID).Scan(&codeStatus); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE external_id='work_ret_atom'`).Scan(&workState); err != nil {
		t.Fatal(err)
	}
	if codeStatus != "terminated" || workState != "starting" {
		t.Fatalf("codeStatus=%q workState=%q, want terminated/starting", codeStatus, workState)
	}
}

func TestOrphanDrainingRecordAndBackoffOrderPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	key := SandboxPoolKey{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		EnvironmentUUID: "53000000-0000-0000-0000-000000000003", Template: "tpl_drain", NetworkPolicyHash: "net_drain",
	}
	if err := store.RecordOrphanDrainingPoolSandbox(ctx, key, "prov_orphan_a"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOrphanDrainingPoolSandbox(ctx, key, "prov_orphan_b"); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE environment_sandbox_pool SET updated_at = NOW() - INTERVAL '2 minutes' WHERE provider_sandbox_id = 'prov_orphan_a'`)
	execClaimTest(t, ctx, database, `UPDATE environment_sandbox_pool SET updated_at = NOW() - INTERVAL '1 minute' WHERE provider_sandbox_id = 'prov_orphan_b'`)
	if err := store.TouchDrainingPoolSandbox(ctx, claimTestOrganization, claimTestWorkspace, "prov_orphan_a"); err != nil {
		t.Fatal(err)
	}
	entries, err := store.ListDrainingPooledSandboxes(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 2 || entries[0].ProviderSandboxID != "prov_orphan_b" {
		t.Fatalf("expected prov_orphan_b before backed-off prov_orphan_a, got %+v", entries)
	}
}

func TestRetireFailedPoolLeaseAndClearBindingAtomicPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 261, "claim", "running")
	workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_retire_atom',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state) SELECT $1,'envsbx_retire_atom',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_retire_atom','e2b','tpl_retire','creating','preparing' FROM code_sessions WHERE external_id=$3`, sbxUUID, workUUID, codeID)
	key := SandboxPoolKey{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		EnvironmentUUID: "53000000-0000-0000-0000-000000000003", Template: "tpl_retire", NetworkPolicyHash: "net_retire",
	}
	reserveTestPoolSlot(t, ctx, store, key, sbxUUID)
	entry, err := store.RegisterLeasedPoolSandbox(ctx, key, "prov_retire_1", sbxUUID)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.RetireFailedPoolLeaseAndClearBinding(ctx, claimTestOrganization, claimTestWorkspace, entry.UUID, "wrong_provider", sbxUUID, true); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("mismatched first update err = %v, want ErrInvalidState", err)
	}
	sbx, err := store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID)
	if err != nil || sbx.PoolEntryUUID == nil || *sbx.PoolEntryUUID != entry.UUID || sbx.ProviderSandboxID == nil || *sbx.ProviderSandboxID != "prov_retire_1" {
		t.Fatalf("binding must remain intact after failed first update: sbx=%+v err=%v", sbx, err)
	}

	if err := store.RetireFailedPoolLeaseAndClearBinding(ctx, claimTestOrganization, claimTestWorkspace, entry.UUID, "prov_retire_1", sbxUUID, true); err != nil {
		t.Fatalf("RetireFailedPoolLeaseAndClearBinding() error = %v", err)
	}
	sbx, err = store.GetEnvironmentSandboxByUUID(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID)
	if err != nil || sbx.PoolEntryUUID != nil || sbx.ProviderSandboxID != nil {
		t.Fatalf("binding must be cleared atomically: sbx=%+v err=%v", sbx, err)
	}
	gotEntry, found, err := store.GetSandboxPoolEntryByUUID(ctx, claimTestOrganization, claimTestWorkspace, entry.UUID)
	if err != nil || !found || gotEntry.State != "destroyed" {
		t.Fatalf("pool entry = (%+v, %t, %v), want destroyed", gotEntry, found, err)
	}
}

func TestConcurrentReturnsRespectMaxIdleLimitPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000003"
	key := SandboxPoolKey{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		EnvironmentUUID: envUUID, Template: "tpl_conc_ret", NetworkPolicyHash: "net_conc_ret",
	}
	seedReturning := func(idx int, provID string) string {
		codeID := seedClaimCodeSession(t, ctx, database, idx, "claim", "idle")
		execClaimTest(t, ctx, database, `UPDATE sessions SET status='idle' WHERE uuid=(SELECT session_uuid FROM code_sessions WHERE external_id=$1)`, codeID)
		workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$3`, workUUID, "work_cr_"+sbxUUID[:8], codeID)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state) SELECT $1,$2,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$3,$4,'e2b','tpl_conc_ret','creating','preparing' FROM code_sessions WHERE external_id=$5`, sbxUUID, "envsbx_cr_"+sbxUUID[:8], workUUID, "work_cr_"+sbxUUID[:8], codeID)
		reserveTestPoolSlot(t, ctx, store, key, sbxUUID)
		if _, err := store.RegisterLeasedPoolSandbox(ctx, key, provID, sbxUUID); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkEnvironmentSandboxRunningWithPhase(ctx, claimTestWorkspace, "envsbx_cr_"+sbxUUID[:8], provID, SandboxPhaseIdleRunning, time.Now().UTC().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, began, err := store.BeginSandboxPoolReturn(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID); err != nil || !began {
			t.Fatalf("BeginSandboxPoolReturn = (%t, %v)", began, err)
		}
		return sbxUUID
	}
	sbxA := seedReturning(271, "prov_cr_a")
	sbxB := seedReturning(272, "prov_cr_b")
	seedClaimCodeSession(t, ctx, database, 273, "claim", "running")
	if pending, err := store.CountPendingCreatingSandboxesForKey(ctx, key); err != nil || pending != 0 {
		t.Fatalf("running non-waiting session must not disable trimming: pending=%d err=%v", pending, err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	victimsCh := make(chan int, 2)
	for _, id := range []string{sbxA, sbxB} {
		go func(sbxID string) {
			<-start
			_, victims, ok, err := store.RetractAndReleaseSandboxToPool(ctx, claimTestOrganization, claimTestWorkspace, sbxID, 1)
			if err == nil && !ok {
				err = errors.New("return unexpectedly skipped")
			}
			victimsCh <- len(victims)
			errs <- err
		}(id)
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent return err = %v", err)
		}
	}
	totalVictims := (<-victimsCh) + (<-victimsCh)
	var idleCount int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM environment_sandbox_pool WHERE organization_uuid=$1 AND workspace_uuid=$2 AND environment_uuid=$3 AND template=$4 AND network_policy_hash=$5 AND state='idle_paused'`,
		key.OrganizationUUID, key.WorkspaceUUID, key.EnvironmentUUID, key.Template, key.NetworkPolicyHash).Scan(&idleCount); err != nil {
		t.Fatal(err)
	}
	if idleCount != 1 || totalVictims != 1 {
		t.Fatalf("concurrent returns with max_idle=1: idleCount=%d totalVictims=%d, want 1 and 1", idleCount, totalVictims)
	}
}

func TestListAndRetireFailedUncertainPoolReservationPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 281, "claim", "running")
	workUUID, sbxUUID := uuid.NewString(), uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state) SELECT $1,'work_fail_res',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,'active' FROM code_sessions WHERE external_id=$2`, workUUID, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,state,phase_state,pool_create_hash) SELECT $1,'envsbx_fail_res',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,$2,'work_fail_res','e2b','tpl_fail_res','failed','terminal','hash_fail_res' FROM code_sessions WHERE external_id=$3`, sbxUUID, workUUID, codeID)

	found, err := store.ListStalePoolReservations(ctx, time.Now().UTC().Add(-3*time.Minute), 50)
	if err != nil {
		t.Fatalf("ListStalePoolReservations() error = %v", err)
	}
	matched := false
	for _, res := range found {
		if res.SandboxUUID == sbxUUID && res.NetworkPolicyHash == "hash_fail_res" {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("expected failed reservation with pool_create_hash in ListStalePoolReservations, got %+v", found)
	}
	retired, err := store.RetireStalePoolReservation(ctx, claimTestOrganization, claimTestWorkspace, sbxUUID)
	if err != nil || !retired {
		t.Fatalf("RetireStalePoolReservation() = (%t, %v), want (true, nil)", retired, err)
	}
	var remainingHash sql.NullString
	if err := database.QueryRowContext(ctx, `SELECT pool_create_hash FROM environment_sandboxes WHERE uuid=$1`, sbxUUID).Scan(&remainingHash); err != nil || remainingHash.Valid {
		t.Fatalf("pool_create_hash after retire = %+v err=%v, want NULL", remainingHash, err)
	}
}

func TestMigration00196RollbackGuardPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 196); err != nil {
		t.Fatal(err)
	}
	orgID, wsID, envID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, state := range []string{"leased", "idle_paused", "draining"} {
		provID := "prov-rb-" + state
		if _, err := database.ExecContext(ctx, `INSERT INTO environment_sandbox_pool(organization_uuid,workspace_uuid,environment_uuid,template,network_policy_hash,provider_sandbox_id,state) VALUES($1,$2,$3,'tpl-rb','hash-rb',$4,$5)`,
			orgID, wsID, envID, provID, state); err != nil {
			t.Fatal(err)
		}
		if _, err := migrations.DownTo(ctx, 195); err == nil {
			t.Fatalf("migration 00196 down unexpectedly succeeded with live %s pool entry", state)
		}
		var surviving int
		if err := database.QueryRowContext(ctx, `SELECT count(*) FROM environment_sandbox_pool WHERE provider_sandbox_id=$1`, provID).Scan(&surviving); err != nil || surviving != 1 {
			t.Fatalf("live %s pool entry did not survive refused rollback: count=%d err=%v", state, surviving, err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE environment_sandbox_pool SET state='destroyed', destroyed_at=NOW() WHERE provider_sandbox_id=$1`, provID); err != nil {
			t.Fatal(err)
		}
	}
	for _, sbxState := range []string{"creating", "failed"} {
		sbxID := uuid.NewString()
		if _, err := database.ExecContext(ctx, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,provider,template,state,phase_state,pool_create_hash) VALUES($1,$2,$3,$4,$5,'env_rb','e2b','tpl-rb',$6,'preparing','hash-rb')`,
			sbxID, "envsbx_rb_"+sbxState, orgID, wsID, envID, sbxState); err != nil {
			t.Fatal(err)
		}
		if _, err := migrations.DownTo(ctx, 195); err == nil {
			t.Fatalf("migration 00196 down unexpectedly succeeded with unresolved %s pool reservation", sbxState)
		}
		var hash sql.NullString
		if err := database.QueryRowContext(ctx, `SELECT pool_create_hash FROM environment_sandboxes WHERE uuid=$1`, sbxID).Scan(&hash); err != nil || !hash.Valid {
			t.Fatalf("reservation %s did not survive refused rollback: hash=%+v err=%v", sbxState, hash, err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE environment_sandboxes SET pool_create_hash=NULL WHERE uuid=$1`, sbxID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := migrations.DownTo(ctx, 195); err != nil {
		t.Fatalf("migration 00196 down after draining all live entries and reservations failed: %v", err)
	}
	var exists bool
	if err := database.QueryRowContext(ctx, `SELECT to_regclass('environment_sandbox_pool') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("environment_sandbox_pool still exists after rollback: exists=%t err=%v", exists, err)
	}
}
