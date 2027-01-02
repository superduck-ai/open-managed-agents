//go:build integration

package db

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestS1OldCodeSessionTerminationDoesNotKillReplacementOwnerPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)

	t.Run("terminated_A_repeat_terminate_preserves_B", func(t *testing.T) {
		codeA := seedClaimCodeSession(t, ctx, database, 131, "claim", "idle")
		var sessionUUID, envUUID, envExt, sessionExt string
		if err := database.QueryRowContext(ctx, `SELECT session_uuid, environment_uuid, environment_external_id, session_external_id FROM code_sessions WHERE external_id=$1`, codeA).Scan(&sessionUUID, &envUUID, &envExt, &sessionExt); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config,metadata,provider,resolved_template) VALUES($1,$2,$3,$4,'s1-env','{"type":"cloud"}','{}','e2b','default') ON CONFLICT (uuid) DO NOTHING`, envUUID, envExt, claimTestOrganization, claimTestWorkspace)
		execClaimTest(t, ctx, database, `UPDATE code_sessions SET status='terminated', created_at=NOW()-INTERVAL '5 minutes' WHERE external_id=$1`, codeA)

		codeBUUID, codeB := uuid.NewString(), "cse_s1_b_"+uuid.NewString()[:8]
		execClaimTest(t, ctx, database, `INSERT INTO code_sessions(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,status,worker_status,current_worker_epoch,metadata,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'active','running',2,'{"config":{"worker_transport":"claim"}}',NOW())`, codeBUUID, codeB, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExt, envUUID, envExt)

		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state,metadata) VALUES($1,'work_s1_b',$2,$3,$4,$5,$6,'active',jsonb_build_object('claude_code_session_id',$7::text))`, workUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, sessionUUID, codeB)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,lease_expires_at,port_protected_until) VALUES($1,'sbx_s1_b',$2,$3,$4,$5,$6,'work_s1_b','e2b','test','prov-s1-b','running','tool_executing',NOW()+INTERVAL '30 seconds',NOW()+INTERVAL '30 seconds')`, sandboxUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, workUUID)

		callUUID := uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO sandbox_tool_calls(uuid,organization_uuid,workspace_uuid,code_session_uuid,sandbox_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at) VALUES($1,$2,$3,$4,$5,'call_s1_b','root',2,'bash','running',NOW()+INTERVAL '5 minutes')`, callUUID, claimTestOrganization, claimTestWorkspace, codeBUUID, sandboxUUID)

		if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeA); err != nil {
			t.Fatalf("TerminateManagedAgentCodeSession(A) error = %v", err)
		}

		var workState, sbxState, callState, codeBStatus string
		var codeBEpoch int64
		var stopReason *string
		var leaseExp, portUntil *time.Time
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE uuid=$1`, workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state, stop_reason, lease_expires_at, port_protected_until FROM environment_sandboxes WHERE uuid=$1`, sandboxUUID).Scan(&sbxState, &stopReason, &leaseExp, &portUntil); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM sandbox_tool_calls WHERE uuid=$1`, callUUID).Scan(&callState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT status, current_worker_epoch FROM code_sessions WHERE uuid=$1`, codeBUUID).Scan(&codeBStatus, &codeBEpoch); err != nil {
			t.Fatal(err)
		}
		if workState != "active" || sbxState != "running" || stopReason != nil || leaseExp == nil || portUntil == nil || callState != "running" || codeBStatus != "active" || codeBEpoch != 2 {
			t.Fatalf("S1 violated: work=%q sbx=%q stopReason=%v lease=%v port=%v call=%q codeB=%q/%d", workState, sbxState, stopReason, leaseExp, portUntil, callState, codeBStatus, codeBEpoch)
		}
		candidates, err := store.ListSandboxReclaimCandidates(ctx, time.Now().UTC().Add(-time.Hour), "", 50, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range candidates {
			if c.SandboxUUID == sandboxUUID {
				t.Fatalf("B sandbox unexpectedly scheduled for reclaim: %+v", c)
			}
		}
	})

	t.Run("active_superseded_A_termination_preserves_newer_B", func(t *testing.T) {
		codeA := seedClaimCodeSession(t, ctx, database, 132, "claim", "idle")
		var sessionUUID, envUUID, envExt, sessionExt string
		if err := database.QueryRowContext(ctx, `SELECT session_uuid, environment_uuid, environment_external_id, session_external_id FROM code_sessions WHERE external_id=$1`, codeA).Scan(&sessionUUID, &envUUID, &envExt, &sessionExt); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config,metadata,provider,resolved_template) VALUES($1,$2,$3,$4,'s1-env-2','{"type":"cloud"}','{}','e2b','default') ON CONFLICT (uuid) DO NOTHING`, envUUID, envExt, claimTestOrganization, claimTestWorkspace)
		execClaimTest(t, ctx, database, `UPDATE code_sessions SET created_at=NOW()-INTERVAL '5 minutes' WHERE external_id=$1`, codeA)

		codeBUUID, codeB := uuid.NewString(), "cse_s1_new_"+uuid.NewString()[:8]
		execClaimTest(t, ctx, database, `INSERT INTO code_sessions(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,status,worker_status,current_worker_epoch,metadata,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'active','running',3,'{"config":{"worker_transport":"claim"}}',NOW())`, codeBUUID, codeB, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExt, envUUID, envExt)

		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state,metadata) VALUES($1,'work_s1_new',$2,$3,$4,$5,$6,'active',jsonb_build_object('claude_code_session_id',$7::text))`, workUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, sessionUUID, codeB)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,lease_expires_at) VALUES($1,'sbx_s1_new',$2,$3,$4,$5,$6,'work_s1_new','e2b','test','prov-s1-new','running','tool_executing',NOW()+INTERVAL '30 seconds')`, sandboxUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, workUUID)
		callUUID := uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO sandbox_tool_calls(uuid,organization_uuid,workspace_uuid,code_session_uuid,sandbox_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at) VALUES($1,$2,$3,$4,$5,'call_s1_new','root',3,'bash','running',NOW()+INTERVAL '5 minutes')`, callUUID, claimTestOrganization, claimTestWorkspace, codeBUUID, sandboxUUID)

		if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeA); err != nil {
			t.Fatalf("TerminateManagedAgentCodeSession(A) error = %v", err)
		}

		var codeAStatus, workState, sbxState, callState string
		if err := database.QueryRowContext(ctx, `SELECT status FROM code_sessions WHERE external_id=$1`, codeA).Scan(&codeAStatus); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE uuid=$1`, workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandboxes WHERE uuid=$1`, sandboxUUID).Scan(&sbxState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM sandbox_tool_calls WHERE uuid=$1`, callUUID).Scan(&callState); err != nil {
			t.Fatal(err)
		}
		if codeAStatus != "terminated" || workState != "active" || sbxState != "running" || callState != "running" {
			t.Fatalf("superseded A cascade: codeA=%q work=%q sbx=%q call=%q", codeAStatus, workState, sbxState, callState)
		}
	})

	t.Run("sole_active_owner_cascades_once_and_repeat_is_noop", func(t *testing.T) {
		codeC := seedClaimCodeSession(t, ctx, database, 133, "claim", "running")
		var codeCUUID, sessionUUID, envUUID, envExt string
		if err := database.QueryRowContext(ctx, `SELECT uuid, session_uuid, environment_uuid, environment_external_id FROM code_sessions WHERE external_id=$1`, codeC).Scan(&codeCUUID, &sessionUUID, &envUUID, &envExt); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config,metadata,provider,resolved_template) VALUES($1,$2,$3,$4,'s1-env-3','{"type":"cloud"}','{}','e2b','default') ON CONFLICT (uuid) DO NOTHING`, envUUID, envExt, claimTestOrganization, claimTestWorkspace)
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state,metadata) VALUES($1,'work_s1_c',$2,$3,$4,$5,$6,'active',jsonb_build_object('claude_code_session_id',$7::text))`, workUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, sessionUUID, codeC)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,lease_expires_at) VALUES($1,'sbx_s1_c',$2,$3,$4,$5,$6,'work_s1_c','e2b','test','prov-s1-c','running','tool_executing',NOW()+INTERVAL '30 seconds')`, sandboxUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, workUUID)
		callUUID := uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO sandbox_tool_calls(uuid,organization_uuid,workspace_uuid,code_session_uuid,sandbox_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at) VALUES($1,$2,$3,$4,$5,'call_s1_c','root',1,'bash','running',NOW()+INTERVAL '5 minutes')`, callUUID, claimTestOrganization, claimTestWorkspace, codeCUUID, sandboxUUID)

		if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeC); err != nil {
			t.Fatalf("first terminate C error = %v", err)
		}
		var workState, sbxState, callState string
		var stopReason *string
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE uuid=$1`, workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state, stop_reason FROM environment_sandboxes WHERE uuid=$1`, sandboxUUID).Scan(&sbxState, &stopReason); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM sandbox_tool_calls WHERE uuid=$1`, callUUID).Scan(&callState); err != nil {
			t.Fatal(err)
		}
		if workState != "stopped" || sbxState != "stopping" || stopReason == nil || *stopReason != "code_session_terminated" || callState != "lost" {
			t.Fatalf("owner cascade: work=%q sbx=%q stopReason=%v call=%q", workState, sbxState, stopReason, callState)
		}
		if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeC); err != nil {
			t.Fatalf("repeat terminate C error = %v", err)
		}
	})

	t.Run("initializing_A_revocation_never_cascades_to_B", func(t *testing.T) {
		codeInit := seedClaimCodeSession(t, ctx, database, 134, "claim", "idle")
		var sessionUUID, envUUID, envExt, sessionExt string
		if err := database.QueryRowContext(ctx, `SELECT session_uuid, environment_uuid, environment_external_id, session_external_id FROM code_sessions WHERE external_id=$1`, codeInit).Scan(&sessionUUID, &envUUID, &envExt, &sessionExt); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config,metadata,provider,resolved_template) VALUES($1,$2,$3,$4,'s1-env-4','{"type":"cloud"}','{}','e2b','default') ON CONFLICT (uuid) DO NOTHING`, envUUID, envExt, claimTestOrganization, claimTestWorkspace)
		execClaimTest(t, ctx, database, `UPDATE code_sessions SET status='initializing' WHERE external_id=$1`, codeInit)

		codeBUUID, codeB := uuid.NewString(), "cse_s1_init_b_"+uuid.NewString()[:8]
		execClaimTest(t, ctx, database, `INSERT INTO code_sessions(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,status,worker_status,current_worker_epoch,metadata,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'active','running',2,'{"config":{"worker_transport":"claim"}}',NOW())`, codeBUUID, codeB, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExt, envUUID, envExt)
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state,metadata) VALUES($1,'work_s1_init',$2,$3,$4,$5,$6,'active',jsonb_build_object('claude_code_session_id',$7::text))`, workUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, sessionUUID, codeB)
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,lease_expires_at) VALUES($1,'sbx_s1_init',$2,$3,$4,$5,$6,'work_s1_init','e2b','test','prov-s1-init','running','tool_executing',NOW()+INTERVAL '30 seconds')`, sandboxUUID, claimTestOrganization, claimTestWorkspace, envUUID, envExt, workUUID)

		if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, codeInit); err != nil {
			t.Fatalf("terminate initializing A error = %v", err)
		}
		var initStatus, workState, sbxState string
		if err := database.QueryRowContext(ctx, `SELECT status FROM code_sessions WHERE external_id=$1`, codeInit).Scan(&initStatus); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE uuid=$1`, workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_sandboxes WHERE uuid=$1`, sandboxUUID).Scan(&sbxState); err != nil {
			t.Fatal(err)
		}
		if initStatus != "terminated" || workState != "active" || sbxState != "running" {
			t.Fatalf("initializing A cascade: init=%q work=%q sbx=%q", initStatus, workState, sbxState)
		}
	})
}
