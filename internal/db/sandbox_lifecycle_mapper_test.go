package db

import (
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSandboxLifecycleMapperClaimBindsScopeAndIdleCutoff(t *testing.T) {
	cutoff := time.Date(2026, time.August, 31, 0, 0, 0, 0, time.UTC)
	bound := buildSandboxLifecycleMapperClaim(yourbatis.DialectPostgres, "code-session-uuid", "sandbox-uuid", cutoff)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperClaimStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.Claim", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"codeSessionUUID", "cutoff", "cutoff", "sandboxUUID"},
		wantSQLFragments: []string{"current_worker_epoch = current_worker_epoch + 1",
			"worker_status = 'idle'", "idle_since <= $2", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $3", "sandbox.uuid = $4", "sandbox.state IN ('running', 'paused')", "s.organization_uuid = cs.organization_uuid",
			"env.config->>'type' = 'cloud'"},
	})
	values := make([]any, len(bound.Args))
	for i, arg := range bound.Args {
		values[i] = arg.Value
	}
	if !reflect.DeepEqual(values, []any{"code-session-uuid", cutoff, cutoff, "sandbox-uuid"}) {
		t.Fatalf("bound values = %#v", values)
	}
}

func TestSandboxLifecycleMapperRecentPortAccessBlocksIdleCandidates(t *testing.T) {
	now := time.Now()
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, now, now.Add(-3*time.Minute), "", 100, true)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"creatingCutoff", "creatingCutoff", "cutoff", "cutoff", "limit"},
		wantSQLFragments:  []string{"sandbox.stop_reason <> 'pool_returning' OR sandbox.phase_started_at <= $1", "sandbox.state = 'creating' AND sandbox.created_at <= $2", "cs.idle_since <= $3", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $4", "LIMIT $5"},
	})
}

func TestSandboxLifecycleMapperDeletionTargetsImmutableTenantSandbox(t *testing.T) {
	bound := buildSandboxLifecycleMapperBeginRemovalStop(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "session-uuid")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperBeginRemovalStopStatement,
		bound:     bound,
		wantID:    "SandboxLifecycleMapper.BeginRemovalStop", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID", "organizationUUID", "workspaceUUID"},
		wantSQLFragments:  []string{"organization_uuid = $1", "workspace_uuid = $2", "session_uuid = $3", "state = 'stopping'", "phase_state = 'stopping'"},
	})
}

func TestSandboxLifecycleMapperDisabledSweepStillRepairsCommittedDeletionAndOrphans(t *testing.T) {
	now := time.Now()
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, now, now.Add(-3*time.Minute), "sandbox-cursor", 100, false)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"after", "creatingCutoff", "creatingCutoff", "limit"},
		wantSQLFragments:  []string{"sandbox.uuid > $1", "sandbox.state = 'stopping'", "sandbox.stop_reason <> 'pool_returning' OR sandbox.phase_started_at <= $2", "sandbox.state = 'creating' AND sandbox.created_at <= $3", "work.state IN ('stopping', 'stopped')", "cs.status = 'terminated'", "LIMIT $4"},
	})
	if containsMapperSQL(bound.SQL, "cs.idle_since") {
		t.Fatal("disabled sweep still selects new idle candidates")
	}
}

func TestSandboxLifecycleMapperIdleSweepUsesWorkTenantScope(t *testing.T) {
	now := time.Now()
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, now, now.Add(-3*time.Minute), "sandbox-cursor", 100, true)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"after", "creatingCutoff", "creatingCutoff", "cutoff", "cutoff", "limit"},
		wantSQLFragments:  []string{"sandbox.uuid > $1", "sandbox.phase_started_at <= $2", "sandbox.created_at <= $3", "cs.idle_since <= $4", "tc.organization_uuid = work.organization_uuid", "tc.workspace_uuid = work.workspace_uuid", "tc.code_session_uuid = cs.uuid", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $5", "LIMIT $6"},
	})
}

func TestSandboxReclamationRecoveryWithoutProviderIDOnlyTargetsReclaimedOrPoolReturned(t *testing.T) {
	bound := buildEnvironmentSandboxMapperScheduleRecoveryForCodeSession(yourbatis.DialectPostgres, environmentSandboxRecoveryParams{
		CodeSessionExternalID: "code-session", LastError: "reclaimed",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: environmentSandboxMapperScheduleRecoveryForCodeSessionStatement, bound: bound,
		wantID: "EnvironmentSandboxMapper.ScheduleRecoveryForCodeSession", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.CodeSessionExternalID", "params.LastError", "params.TraceParent"},
		wantSensitiveArgumentNames: []string{"params.LastError"},
		wantSQLFragments: []string{"sandbox.state = 'stopped'", "sandbox.stop_reason IN ('idle_timeout', 'pool_returned', 'pool_evicted', 'pause_failed')",
			"code_session.idle_since IS NULL", "s.archived_at IS NULL", "code_session.external_id = $1"},
	})
	if containsMapperSQL(bound.SQL, "sandbox.state IN ('running', 'paused')") {
		t.Fatal("empty provider ID allows recovery of a live sandbox")
	}
}

func TestCodeSessionMapperPublicInputResetsIdleClockWithinTenant(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: codeSessionMapperResetIdleSinceForSessionStatement,
		bound:     buildCodeSessionMapperResetIdleSinceForSession(yourbatis.DialectPostgres, "org", "workspace", "session", true),
		wantID:    "CodeSessionMapper.ResetIdleSinceForSession", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"newTurn", "organizationUUID", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"idle_since = NULL", "worker_turn_started = worker_turn_started AND NOT $1", "organization_uuid = $2", "workspace_uuid = $3", "session_uuid = $4", "status = 'active'"},
	})
}

func TestSandboxLifecycleMapperArchiveStopBindsTenantAndSession(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperBeginRemovalStopStatement,
		bound:     buildSandboxLifecycleMapperBeginRemovalStop(yourbatis.DialectPostgres, "org", "workspace", "session"),
		wantID:    "SandboxLifecycleMapper.BeginRemovalStop", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID", "organizationUUID", "workspaceUUID"},
		wantSQLFragments: []string{"work.organization_uuid = $1", "work.workspace_uuid = $2", "work.session_uuid = $3",
			"s.archived_at IS NOT NULL", "env.config->>'type' = 'cloud'", "state = 'stopped'", "phase_state = 'stopping'",
			"stop_reason = CASE WHEN targets.deleted_at IS NOT NULL THEN 'session_deleted' ELSE 'session_archived' END",
			"provider_sandbox_id IS NOT NULL", "state <> 'stopped'", "NOT (sandbox.state = 'stopping' AND sandbox.stop_reason = 'pool_returning')"},
	})
}

func TestEnvironmentSandboxMapperUpdateStateGuardsDeletedAndArchivedSessions(t *testing.T) {
	bound := buildEnvironmentSandboxMapperUpdateState(yourbatis.DialectPostgres, environmentSandboxStateParams{
		WorkspaceUUID: "workspace", ExternalID: "envsbx_1", State: "running",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:                  environmentSandboxMapperUpdateStateStatement,
		bound:                      bound,
		wantID:                     "EnvironmentSandboxMapper.UpdateState",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.State", "params.WorkspaceUUID", "params.ExternalID", "params.StoppedAt", "params.StopReason", "params.ProviderSandboxID", "params.LastError"},
		wantSensitiveArgumentNames: []string{"params.LastError"},
		wantSQLFragments:           []string{"s.deleted_at IS NOT NULL", "s.archived_at IS NOT NULL", "'session_deleted'", "'session_archived'", "resolved.state <> 'stopping'"},
	})
}

func TestEnvironmentSandboxMapperLocksOwnerBeforeStateUpdates(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: environmentSandboxMapperLockOwnerSessionStatement,
		bound:     buildEnvironmentSandboxMapperLockOwnerSession(yourbatis.DialectPostgres, "workspace", "sandbox"),
		wantID:    "EnvironmentSandboxMapper.LockOwnerSession", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sandboxExternalID"},
		wantSQLFragments:  []string{"sandbox.workspace_uuid = $1", "sandbox.external_id = $2", "FOR UPDATE OF s"},
	})
}

func TestEnvironmentSandboxMapperFastPoolAndStateLockContracts(t *testing.T) {
	providerID := "prov_1"
	now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	reason := "pool_returning"
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"mark running atomic", mapperBuilderContract{
			statement:         environmentSandboxMapperMarkRunningAtomicStatement,
			bound:             buildEnvironmentSandboxMapperMarkRunningAtomic(yourbatis.DialectPostgres, "ws", "envsbx_1", providerID, SandboxPhaseToolExecuting, now),
			wantID:            "EnvironmentSandboxMapper.MarkRunningAtomic",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"workspaceUUID", "externalID", "workspaceUUID", "externalID", "providerSandboxID", "providerSandboxID", "providerSandboxID", "initialPhase", "leaseExpiresAt"},
			wantSQLFragments:  []string{"locked_session AS MATERIALIZED", "FOR NO KEY UPDATE OF s", "owner_session AS MATERIALIZED", "FOR NO KEY UPDATE OF work", "WHEN work.state = 'stopped' AND ls.env_type = 'cloud' THEN 'work_stopped'", "sbx.state = 'creating'", "updated_work AS", "provider_sandbox_id", "COALESCE(sbx.tool_call_ready_at, settled.ts)", "'session_deleted'", "'session_archived'", "sbx.state AS state", "settled.state AS prev_state", "settled.phase_state AS prev_phase_state", "settled.phase_started_at AS prev_phase_started_at", "settled.lease_expires_at AS prev_lease_expires_at", "settled.port_protected_until AS prev_port_protected_until", "settled.ts AS db_now"},
		}},
		{"lock by uuid uses clock_timestamp", mapperBuilderContract{
			statement:         environmentSandboxMapperLockByUUIDStatement,
			bound:             buildEnvironmentSandboxMapperLockByUUID(yourbatis.DialectPostgres, "org", "ws", "sbx"),
			wantID:            "EnvironmentSandboxMapper.LockByUUID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
			wantSQLFragments:  []string{"clock_timestamp() AS db_now", "FOR UPDATE"},
		}},
		{"update state stopping rejects terminal", mapperBuilderContract{
			statement: environmentSandboxMapperUpdateStateStatement,
			bound: buildEnvironmentSandboxMapperUpdateState(yourbatis.DialectPostgres, environmentSandboxStateParams{
				WorkspaceUUID: "ws", ExternalID: "envsbx_1", State: "stopping",
			}),
			wantID:                     "EnvironmentSandboxMapper.UpdateState",
			wantKind:                   yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"params.State", "params.WorkspaceUUID", "params.ExternalID", "params.StoppedAt", "params.StopReason", "params.ProviderSandboxID", "params.LastError"},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments:           []string{"resolved.state NOT IN ('stopped', 'failed')", "FOR UPDATE OF sandbox", "resolved.state AS prev_state", "sandbox.state AS state"},
		}},
		{"lock idle code session", mapperBuilderContract{
			statement: environmentSandboxMapperLockIdleCodeSessionStatement,
			bound:     buildEnvironmentSandboxMapperLockIdleCodeSession(yourbatis.DialectPostgres, environmentSandboxIdleTransitionParams{OrganizationUUID: "org", WorkspaceUUID: "ws", SandboxUUID: "sbx"}),
			wantID:    "EnvironmentSandboxMapper.LockIdleCodeSession", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.WorkspaceUUID", "params.SandboxUUID"},
			wantSQLFragments:  []string{"FOR NO KEY UPDATE OF cs", "cs.deleted_at IS NULL"},
		}},
		{"transition idle sandbox atomic", mapperBuilderContract{
			statement: environmentSandboxMapperTransitionIdleSandboxAtomicStatement,
			bound: buildEnvironmentSandboxMapperTransitionIdleSandboxAtomic(yourbatis.DialectPostgres, environmentSandboxIdleTransitionParams{
				OrganizationUUID: "org",
				WorkspaceUUID:    "ws",
				SandboxUUID:      "sbx",
				AllowedStates:    []string{"running", "paused"},
				RequirePoolEntry: true,
				NextState:        "stopping",
				NextPhase:        SandboxPhaseStopping,
				StopReason:       &reason,
			}),
			wantID:            "EnvironmentSandboxMapper.TransitionIdleSandboxAtomic",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.OrganizationUUID", "params.WorkspaceUUID", "params.SandboxUUID", "state", "state", "params.CodeSessionUUID", "params.NextState", "params.StopReason", "params.NextPhase"},
			wantSQLFragments:  []string{"pool.leased_sandbox_uuid = sbx.uuid", "clock_timestamp()", "phase_state = 'port_serving'", "COALESCE(sandbox.port_protected_until, sandbox.lease_expires_at) IS NOT NULL", "COALESCE(sandbox.port_protected_until, sandbox.lease_expires_at) > clk.ts", "tc.code_session_uuid = $6", "eligible.state AS prev_state", "eligible.port_protected_until AS prev_port_protected_until", "sbx.phase_started_at AS db_now"},
		}},
		{"retract and release by sandbox", mapperBuilderContract{
			statement:         sandboxPoolMapperRetractAndReleaseBySandboxStatement,
			bound:             buildSandboxPoolMapperRetractAndReleaseBySandbox(yourbatis.DialectPostgres, "org", "ws", "sbx"),
			wantID:            "SandboxPoolMapper.RetractAndReleaseBySandbox",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
			wantSQLFragments:  []string{"locked_sbx AS MATERIALIZED", "stop_reason = 'pool_returning'", "clock_timestamp()", "stop_reason = 'pool_returned'", "state = 'idle_paused'", "settled_sbx.prev_state", "settled_sbx.prev_port_protected_until"},
			wantSQLAbsent:     []string{"AS idle_count"},
		}},
		{"update phase with provider sandbox id", mapperBuilderContract{
			statement: environmentSandboxMapperUpdatePhaseStatement,
			bound: buildEnvironmentSandboxMapperUpdatePhase(yourbatis.DialectPostgres, environmentSandboxPhaseParams{
				OrganizationUUID:  "org",
				WorkspaceUUID:     "ws",
				SandboxUUID:       "sbx",
				State:             "running",
				ProviderSandboxID: &providerID,
				PhaseState:        SandboxPhaseToolExecuting,
				PhaseStartedAt:    now,
				UpdatedAt:         now,
			}),
			wantID:            "EnvironmentSandboxMapper.UpdatePhase",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.State", "params.StopReason", "params.ProviderSandboxID", "params.PhaseState", "params.PhaseStartedAt", "params.State", "params.State", "params.LeaseExpiresAt", "params.LeaseExpiresAt", "params.State", "params.PortProtectedUntil", "params.State", "params.StoppedAt", "params.UpdatedAt", "params.OrganizationUUID", "params.WorkspaceUUID", "params.SandboxUUID"},
			wantSQLFragments:  []string{"provider_sandbox_id = COALESCE($3, provider_sandbox_id)", "phase_state = $4", "GREATEST(lease_expires_at, $8)", "GREATEST(port_protected_until, $11)", "pause_pending_until = CASE WHEN $12 = 'paused' THEN pause_pending_until ELSE NULL END"},
		}},
		{"insert draining orphan pool entry", mapperBuilderContract{
			statement: sandboxPoolMapperInsertDrainingStatement,
			bound: buildSandboxPoolMapperInsertDraining(yourbatis.DialectPostgres, "pool", SandboxPoolKey{
				OrganizationUUID: "org", WorkspaceUUID: "ws", EnvironmentUUID: "env", Template: "tpl", NetworkPolicyHash: "hash",
			}, providerID, now),
			wantID:            "SandboxPoolMapper.InsertDraining",
			wantKind:          yourbatis.StatementInsert,
			wantArgumentNames: []string{"poolUUID", "key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template", "key.NetworkPolicyHash", "providerSandboxID", "now", "now", "now"},
			wantSQLFragments:  []string{"'draining'", "ON CONFLICT (provider_sandbox_id) DO NOTHING"},
		}},
		{"touch draining pool entry backoff", mapperBuilderContract{
			statement:         sandboxPoolMapperTouchDrainingByProviderIDStatement,
			bound:             buildSandboxPoolMapperTouchDrainingByProviderID(yourbatis.DialectPostgres, "org", "ws", providerID),
			wantID:            "SandboxPoolMapper.TouchDrainingByProviderID",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "providerSandboxID"},
			wantSQLFragments:  []string{"SET updated_at = NOW()", "state = 'draining'"},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertMapperBuilderContract(t, test.contract)
		})
	}
}

func TestSandboxLifecycleMapperArchivedSessionCandidatesAreScoped(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListRemovedForSessionStatement,
		bound:     buildSandboxLifecycleMapperListRemovedForSession(yourbatis.DialectPostgres, "org", "workspace", "session"),
		wantID:    "SandboxLifecycleMapper.ListRemovedForSession", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"work.organization_uuid = $1", "work.workspace_uuid = $2", "work.session_uuid = $3", "s.archived_at IS NOT NULL", "sandbox.state = 'stopping'", "sandbox.stop_reason IN ('session_archived', 'session_deleted')", "ORDER BY sandbox.uuid"},
	})
}

func TestSandboxLifecycleMapperReconcileExpiredRunningTargetsIdleExpiredLeases(t *testing.T) {
	cutoff := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	bound := buildSandboxLifecycleMapperReconcileExpiredRunning(yourbatis.DialectPostgres, cutoff, 50)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxLifecycleMapperReconcileExpiredRunningStatement,
		bound:             bound,
		wantID:            "SandboxLifecycleMapper.ReconcileExpiredRunning",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"cutoff", "limit"},
		wantSQLFragments: []string{
			"sandbox.state = 'running'",
			"sandbox.lease_expires_at IS NOT NULL",
			"sandbox.lease_expires_at <= $1",
			"tc.state IN ('pending', 'dispatched', 'running', 'cancel_requested')",
			"LIMIT $2",
			"FOR UPDATE OF sandbox SKIP LOCKED",
			"SET state = 'paused'",
			"phase_state = 'paused'",
		},
	})
}

func TestIsActivePoolReturningSkipsFreshReturnAndAllowsStaleOrOtherStop(t *testing.T) {
	now := time.Date(2026, time.December, 5, 2, 30, 0, 0, time.UTC)
	staleCutoff := now.Add(-3 * time.Minute)
	poolReturning := "pool_returning"
	archived := "session_archived"
	if !isActivePoolReturning(sandboxLifecycleRow{
		State:          "stopping",
		StopReason:     &poolReturning,
		PhaseStartedAt: now.Add(-5 * time.Second),
	}, staleCutoff) {
		t.Fatal("fresh pool_returning should be protected from sweep kill")
	}
	if isActivePoolReturning(sandboxLifecycleRow{
		State:          "stopping",
		StopReason:     &poolReturning,
		PhaseStartedAt: now.Add(-4 * time.Minute),
	}, staleCutoff) {
		t.Fatal("stale pool_returning older than cutoff should be reclaimable")
	}
	if isActivePoolReturning(sandboxLifecycleRow{
		State:          "stopping",
		StopReason:     &archived,
		PhaseStartedAt: now.Add(-5 * time.Second),
	}, staleCutoff) {
		t.Fatal("non-pool_returning stopping sandbox should remain reclaimable")
	}
}

func TestFinishSandboxPauseBindsPauseTimeAndTenant(t *testing.T) {
	now := time.Now().UTC()
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: environmentSandboxMapperFinishPauseStatement,
		bound:     buildEnvironmentSandboxMapperFinishPause(yourbatis.DialectPostgres, "org", "ws", "sbx", now),
		wantID:    "EnvironmentSandboxMapper.FinishPause", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID", "pauseStartedAt"},
		wantSQLFragments:  []string{"pause_pending_until = NULL", "organization_uuid = $1", "workspace_uuid = $2", "uuid = $3", "state = 'paused'", "phase_started_at = $4"},
	})
	restore := now.Add(20 * time.Second)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: environmentSandboxMapperAbortPauseStatement,
		bound:     buildEnvironmentSandboxMapperAbortPause(yourbatis.DialectPostgres, "org", "ws", "sbx", now, &restore),
		wantID:    "EnvironmentSandboxMapper.AbortPause", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"restoreLeaseExpiresAt", "organizationUUID", "workspaceUUID", "sandboxUUID", "pauseStartedAt"},
		wantSQLFragments:  []string{"phase_state = 'idle_running'", "lease_expires_at = $1", "pause_pending_until = NULL", "state = 'paused'", "phase_started_at = $5"},
	})
	codeSessionUUID := "cs-1"
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         environmentSandboxMapperSettleToolExecutionIfIdleStatement,
		bound:             buildEnvironmentSandboxMapperSettleToolExecutionIfIdle(yourbatis.DialectPostgres, environmentSandboxIdleTransitionParams{OrganizationUUID: "org", WorkspaceUUID: "ws", SandboxUUID: "sbx", CodeSessionUUID: &codeSessionUUID}),
		wantID:            "EnvironmentSandboxMapper.SettleToolExecutionIfIdle",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.OrganizationUUID", "params.WorkspaceUUID", "params.SandboxUUID", "params.CodeSessionUUID"},
		wantSQLFragments:  []string{"sbx.state = 'running'", "sbx.phase_state = 'tool_executing'", "tc.code_session_uuid = $4", "tc.state IN ('running', 'cancel_requested')", "port_serving", "idle_running"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         environmentSandboxMapperHasRunningToolCallStatement,
		bound:             buildEnvironmentSandboxMapperHasRunningToolCall(yourbatis.DialectPostgres, "org", "ws", "sbx"),
		wantID:            "EnvironmentSandboxMapper.HasRunningToolCall",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
		wantSQLFragments:  []string{"tc.sandbox_uuid = $3", "tc.state IN ('running', 'cancel_requested')"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         codeSessionMapperFindScopedByUUIDStatement,
		bound:             buildCodeSessionMapperFindScopedByUUID(yourbatis.DialectPostgres, "org", "ws", "cs-uuid"),
		wantID:            "CodeSessionMapper.FindScopedByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "codeSessionUUID"},
		wantSQLFragments:  []string{"organization_uuid = $1", "workspace_uuid = $2", "uuid = $3", "deleted_at IS NULL"},
	})
}
