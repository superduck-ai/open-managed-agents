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
			"worker_status = 'idle'", "idle_since <= $2", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $3", "sandbox.uuid = $4", "s.organization_uuid = cs.organization_uuid",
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
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, time.Now(), "", 100, true)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"cutoff", "cutoff", "limit"},
		wantSQLFragments:  []string{"sandbox.state IN ('stopping', 'running')", "sandbox.code_session_uuid IS NOT NULL", "code.uuid = sandbox.code_session_uuid", "cs.idle_since <= $1", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $2", "LIMIT $3"},
	})
}

func TestSandboxLifecycleMapperDeletionTargetsImmutableTenantSandbox(t *testing.T) {
	scope := sandboxLifecycleScope{OrganizationUUID: "org-uuid", WorkspaceUUID: "workspace-uuid", SandboxUUID: "sandbox-uuid"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperFinishStopStatement,
		bound:     buildSandboxLifecycleMapperFinishStop(yourbatis.DialectPostgres, scope),
		wantID:    "SandboxLifecycleMapper.FinishStop", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.SandboxUUID"},
		wantSQLFragments:  []string{"organization_uuid = $1", "workspace_uuid = $2", "uuid = $3", "state = 'stopping'", "stop_reason IN ('idle_timeout', 'session_archived', 'session_deleted')"},
	})
}

func TestSandboxLifecycleMapperDisabledSweepStillRepairsCommittedDeletion(t *testing.T) {
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, time.Now(), "sandbox-cursor", 100, false)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"after", "limit"},
		wantSQLFragments:  []string{"sandbox.state = 'stopping'", "sandbox.code_session_uuid IS NOT NULL", "sandbox.uuid > $1", "LIMIT $2"},
	})
	if containsMapperSQL(bound.SQL, "cs.idle_since") {
		t.Fatal("disabled sweep still selects new idle candidates")
	}
}

func TestSandboxLifecycleMapperIdleSweepUsesWorkTenantScope(t *testing.T) {
	bound := buildSandboxLifecycleMapperListCandidates(yourbatis.DialectPostgres, time.Now(), "sandbox-cursor", 100, true)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListCandidatesStatement, bound: bound,
		wantID: "SandboxLifecycleMapper.ListCandidates", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"after", "cutoff", "cutoff", "limit"},
		wantSQLFragments:  []string{"sandbox.state IN ('stopping', 'running')", "sandbox.code_session_uuid IS NOT NULL", "code.uuid = sandbox.code_session_uuid", "sandbox.uuid > $1", "cs.idle_since <= $2", "tc.organization_uuid = sandbox.organization_uuid", "tc.workspace_uuid = sandbox.workspace_uuid", "tc.code_session_uuid = cs.uuid", "cs.port_last_access_at IS NULL OR cs.port_last_access_at <= $3", "sandbox.work_uuid IS NULL", "LIMIT $4"},
	})
}

func TestSandboxReclamationRecoveryWithoutProviderIDOnlyTargetsReclaimed(t *testing.T) {
	bound := buildEnvironmentSandboxMapperScheduleRecoveryForCodeSession(yourbatis.DialectPostgres, environmentSandboxRecoveryParams{
		CodeSessionExternalID: "code-session", LastError: "reclaimed",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: environmentSandboxMapperScheduleRecoveryForCodeSessionStatement, bound: bound,
		wantID: "EnvironmentSandboxMapper.ScheduleRecoveryForCodeSession", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.CodeSessionExternalID", "params.LastError", "params.TraceParent"},
		wantSensitiveArgumentNames: []string{"params.LastError"},
		wantSQLFragments: []string{"sandbox.state = 'stopped'", "sandbox.stop_reason = 'idle_timeout'",
			"code_session.idle_since IS NULL", "s.archived_at IS NULL", "code_session.external_id = $1"},
	})
	if containsMapperSQL(bound.SQL, "sandbox.state = 'running'") {
		t.Fatal("empty provider ID allows recovery of a running sandbox")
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
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID", "organizationUUID", "workspaceUUID", "organizationUUID", "workspaceUUID"},
		wantSQLFragments: []string{"s.organization_uuid = $1", "s.workspace_uuid = $2", "s.uuid = $3",
			"s.archived_at IS NOT NULL", "env.config->>'type' = 'cloud'", "state = 'stopped'", "stop_reason = CASE WHEN target_session.deleted_at IS NOT NULL THEN 'session_deleted' ELSE 'session_archived' END",
			"sandbox.session_uuid = target_session.uuid", "provider_sandbox_id IS NOT NULL", "state <> 'stopped'"},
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

func TestSandboxLifecycleMapperArchivedSessionCandidatesAreScoped(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxLifecycleMapperListRemovedForSessionStatement,
		bound:     buildSandboxLifecycleMapperListRemovedForSession(yourbatis.DialectPostgres, "org", "workspace", "session"),
		wantID:    "SandboxLifecycleMapper.ListRemovedForSession", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"sandbox.organization_uuid = $1", "sandbox.workspace_uuid = $2", "s.uuid = $3", "s.archived_at IS NOT NULL", "sandbox.state = 'stopping'", "sandbox.stop_reason IN ('session_archived', 'session_deleted')", "ORDER BY sandbox.uuid"},
	})
}
