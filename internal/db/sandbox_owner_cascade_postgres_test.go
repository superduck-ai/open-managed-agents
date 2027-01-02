//go:build integration

package db

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestS1OldCodeSessionTerminationDoesNotKillReplacementOwnerPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)

	type s1Fixture struct {
		codeA, codeBUUID, workUUID, sandboxUUID, callUUID string
	}
	seed := func(t *testing.T, id int, tag, aWorkerStatus, aStatus string, withB bool, bEpoch int, withCall, withPort bool) s1Fixture {
		t.Helper()
		codeA := seedClaimCodeSession(t, ctx, database, id, "claim", aWorkerStatus)
		var codeAUUID, sessionUUID, envUUID, envExt, sessionExt string
		if err := database.QueryRowContext(ctx, `SELECT uuid, session_uuid, environment_uuid, environment_external_id, session_external_id FROM code_sessions WHERE external_id=$1`, codeA).Scan(&codeAUUID, &sessionUUID, &envUUID, &envExt, &sessionExt); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `INSERT INTO environments(uuid,external_id,organization_uuid,workspace_uuid,name,config,metadata,provider,resolved_template) VALUES($1,$2,$3,$4,$5,'{"type":"cloud"}','{}','e2b','default') ON CONFLICT (uuid) DO NOTHING`, envUUID, envExt, claimTestOrganization, claimTestWorkspace, "s1-"+tag)
		if aStatus != "" {
			execClaimTest(t, ctx, database, `UPDATE code_sessions SET status=$1, created_at=NOW()-INTERVAL '5 minutes' WHERE external_id=$2`, aStatus, codeA)
		} else {
			execClaimTest(t, ctx, database, `UPDATE code_sessions SET created_at=NOW()-INTERVAL '5 minutes' WHERE external_id=$1`, codeA)
		}
		ownerUUID, ownerExt, callEpoch := codeAUUID, codeA, 1
		var codeBUUID string
		if withB {
			codeBUUID, ownerExt, callEpoch = uuid.NewString(), "cse_s1_"+tag+"_"+uuid.NewString()[:8], bEpoch
			ownerUUID = codeBUUID
			execClaimTest(t, ctx, database, `INSERT INTO code_sessions(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,status,worker_status,current_worker_epoch,metadata,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'active','running',$9,'{"config":{"worker_transport":"claim"}}',NOW())`, codeBUUID, ownerExt, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExt, envUUID, envExt, bEpoch)
		}
		workUUID, sandboxUUID := uuid.NewString(), uuid.NewString()
		execClaimTest(t, ctx, database, `INSERT INTO environment_work(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,state,metadata) VALUES($1,$2,$3,$4,$5,$6,$7,'active',jsonb_build_object('claude_code_session_id',$8::text))`, workUUID, "work_s1_"+tag, claimTestOrganization, claimTestWorkspace, envUUID, envExt, sessionUUID, ownerExt)
		portExpr := "NULL"
		if withPort {
			portExpr = "NOW()+INTERVAL '30 seconds'"
		}
		execClaimTest(t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,phase_state,lease_expires_at,port_protected_until) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'e2b','test',$9,'running','tool_executing',NOW()+INTERVAL '30 seconds',`+portExpr+`)`, sandboxUUID, "sbx_s1_"+tag, claimTestOrganization, claimTestWorkspace, envUUID, envExt, workUUID, "work_s1_"+tag, "prov-s1-"+tag)
		var callUUID string
		if withCall {
			callUUID = uuid.NewString()
			execClaimTest(t, ctx, database, `INSERT INTO sandbox_tool_calls(uuid,organization_uuid,workspace_uuid,code_session_uuid,sandbox_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at) VALUES($1,$2,$3,$4,$5,$6,'root',$7,'bash','running',NOW()+INTERVAL '5 minutes')`, callUUID, claimTestOrganization, claimTestWorkspace, ownerUUID, sandboxUUID, "call_s1_"+tag, callEpoch)
		}
		return s1Fixture{codeA: codeA, codeBUUID: codeBUUID, workUUID: workUUID, sandboxUUID: sandboxUUID, callUUID: callUUID}
	}

	assertRow := func(t *testing.T, f s1Fixture, wantAStatus, wantWork, wantSbx, wantStopReason, wantCall string) {
		t.Helper()
		var aStatus, workState, sbxState, callState string
		var stopReason *string
		var leaseExp, portUntil *time.Time
		if err := database.QueryRowContext(ctx, `SELECT status FROM code_sessions WHERE external_id=$1`, f.codeA).Scan(&aStatus); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state FROM environment_work WHERE uuid=$1`, f.workUUID).Scan(&workState); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRowContext(ctx, `SELECT state, stop_reason, lease_expires_at, port_protected_until FROM environment_sandboxes WHERE uuid=$1`, f.sandboxUUID).Scan(&sbxState, &stopReason, &leaseExp, &portUntil); err != nil {
			t.Fatal(err)
		}
		if f.callUUID != "" {
			if err := database.QueryRowContext(ctx, `SELECT state FROM sandbox_tool_calls WHERE uuid=$1`, f.callUUID).Scan(&callState); err != nil {
				t.Fatal(err)
			}
		}
		gotReason := ""
		if stopReason != nil {
			gotReason = *stopReason
		}
		if aStatus != wantAStatus || workState != wantWork || sbxState != wantSbx || gotReason != wantStopReason || callState != wantCall {
			t.Fatalf("got a=%q work=%q sbx=%q reason=%q call=%q, want %q/%q/%q/%q/%q", aStatus, workState, sbxState, gotReason, callState, wantAStatus, wantWork, wantSbx, wantStopReason, wantCall)
		}
		if wantSbx == "running" && leaseExp == nil {
			t.Fatal("running sandbox lost lease_expires_at")
		}
	}

	for _, tc := range []struct {
		name, tag, aWorker, aStatus, wantWork, wantSbx, wantReason, wantCall string
		id, bEpoch                                                           int
		withB, withCall, withPort, checkReclaim, repeat                      bool
	}{
		{name: "terminated_A_repeat_terminate_preserves_B", id: 131, tag: "b", aWorker: "idle", aStatus: "terminated", withB: true, bEpoch: 2, withCall: true, withPort: true, checkReclaim: true, wantWork: "active", wantSbx: "running", wantCall: "running"},
		{name: "active_superseded_A_termination_preserves_newer_B", id: 132, tag: "new", aWorker: "idle", withB: true, bEpoch: 3, withCall: true, wantWork: "active", wantSbx: "running", wantCall: "running"},
		{name: "sole_active_owner_cascades_once_and_repeat_is_noop", id: 133, tag: "c", aWorker: "running", withCall: true, repeat: true, wantWork: "stopped", wantSbx: "stopping", wantReason: "code_session_terminated", wantCall: "lost"},
		{name: "initializing_A_revocation_never_cascades_to_B", id: 134, tag: "init", aWorker: "idle", aStatus: "initializing", withB: true, bEpoch: 2, wantWork: "active", wantSbx: "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seed(t, tc.id, tc.tag, tc.aWorker, tc.aStatus, tc.withB, tc.bEpoch, tc.withCall, tc.withPort)
			if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, f.codeA); err != nil {
				t.Fatalf("TerminateManagedAgentCodeSession() error = %v", err)
			}
			assertRow(t, f, "terminated", tc.wantWork, tc.wantSbx, tc.wantReason, tc.wantCall)
			if tc.repeat {
				if err := store.TerminateManagedAgentCodeSession(ctx, claimTestOrganization, claimTestWorkspace, f.codeA); err != nil {
					t.Fatalf("repeat TerminateManagedAgentCodeSession() error = %v", err)
				}
			}
			if tc.checkReclaim {
				var bStatus string
				var bEpoch int64
				if err := database.QueryRowContext(ctx, `SELECT status, current_worker_epoch FROM code_sessions WHERE uuid=$1`, f.codeBUUID).Scan(&bStatus, &bEpoch); err != nil || bStatus != "active" || bEpoch != int64(tc.bEpoch) {
					t.Fatalf("codeB = %q/%d err=%v, want active/%d", bStatus, bEpoch, err, tc.bEpoch)
				}
				candidates, err := store.ListSandboxReclaimCandidates(ctx, time.Now().UTC().Add(-time.Hour), "", 50, true)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range candidates {
					if c.SandboxUUID == f.sandboxUUID {
						t.Fatalf("B sandbox unexpectedly scheduled for reclaim: %+v", c)
					}
				}
			}
		})
	}
}
