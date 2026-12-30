package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSandboxPoolMapperAcquireEnforcesTenantEnvironmentTemplateAndNetworkIsolation(t *testing.T) {
	key := SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-hash-1",
	}
	bound := buildSandboxPoolMapperAcquireIdle(yourbatis.DialectPostgres, key, "sbx-new")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sandboxPoolMapperAcquireIdleStatement,
		bound:     bound,
		wantID:    "SandboxPoolMapper.AcquireIdle",
		wantKind:  yourbatis.StatementUpdate,
		wantArgumentNames: []string{
			"key.OrganizationUUID",
			"key.WorkspaceUUID",
			"sandboxUUID",
			"key.OrganizationUUID",
			"key.WorkspaceUUID",
			"key.EnvironmentUUID",
			"key.Template",
			"key.NetworkPolicyHash",
			"sandboxUUID",
			"sandboxUUID",
		},
		wantSQLFragments: []string{
			"target_sbx AS MATERIALIZED",
			"pool.organization_uuid = $4",
			"pool.workspace_uuid = $5",
			"pool.environment_uuid = $6",
			"pool.template = $7",
			"pool.network_policy_hash = $8",
			"pool.state = 'idle_paused'",
			"FOR UPDATE OF pool SKIP LOCKED",
			"clock_timestamp()",
			"leased_sandbox_uuid = $9",
			"WHEN sbx.phase_state = 'preparing' THEN claimed_pool.ts",
		},
	})
}

func TestSandboxPoolMapperReleaseAndEvictBindTenantScope(t *testing.T) {
	retract := buildSandboxPoolMapperRetractAndReleaseBySandbox(yourbatis.DialectPostgres, "org-1", "ws-1", "sbx-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperRetractAndReleaseBySandboxStatement,
		bound:             retract,
		wantID:            "SandboxPoolMapper.RetractAndReleaseBySandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
		wantSQLFragments:  []string{"state = 'idle_paused'", "leased_sandbox_uuid = NULL", "sbx.organization_uuid = $1", "sbx.workspace_uuid = $2", "sbx.uuid = $3"},
	})
	expired := buildSandboxPoolMapperClaimExpiredIdle(yourbatis.DialectPostgres, time.Now(), 50)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperClaimExpiredIdleStatement,
		bound:             expired,
		wantID:            "SandboxPoolMapper.ClaimExpiredIdle",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"cutoff", "limit"},
		wantSQLFragments:  []string{"state = 'idle_paused'", "last_released_at <= $1", "LIMIT $2", "FOR UPDATE SKIP LOCKED"},
	})
	findByUUID := buildSandboxPoolMapperFindByUUID(yourbatis.DialectPostgres, "org-1", "ws-1", "entry-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperFindByUUIDStatement,
		bound:             findByUUID,
		wantID:            "SandboxPoolMapper.FindByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "poolEntryUUID"},
		wantSQLFragments:  []string{"FROM environment_sandbox_pool", "organization_uuid = $1", "workspace_uuid = $2", "uuid = $3"},
	})
	pending := buildSandboxPoolMapperCountPendingCreatingForKey(yourbatis.DialectPostgres, SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperCountPendingCreatingForKeyStatement,
		bound:             pending,
		wantID:            "SandboxPoolMapper.CountPendingCreatingForKey",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template"},
		wantSQLFragments:  []string{"state = 'creating'", "provider_sandbox_id IS NULL", "pool_create_hash IS NULL"},
		wantSQLAbsent:     []string{"FROM sessions", "pool_create_hash ="},
	})
	activePeers := buildSandboxPoolMapperCountActivePeerSessionsForEnv(yourbatis.DialectPostgres, "org-1", "ws-1", "env-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperCountActivePeerSessionsForEnvStatement,
		bound:             activePeers,
		wantID:            "SandboxPoolMapper.CountActivePeerSessionsForEnv",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "environmentUUID"},
		wantSQLFragments:  []string{"FROM sessions", "archived_at IS NULL", "status IN ('running', 'rescheduling')"},
	})
	countIdle := buildSandboxPoolMapperCountIdleForKey(yourbatis.DialectPostgres, SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperCountIdleForKeyStatement,
		bound:             countIdle,
		wantID:            "SandboxPoolMapper.CountIdleForKey",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template", "key.NetworkPolicyHash"},
		wantSQLFragments:  []string{"FROM environment_sandbox_pool pool", "pool.state = 'idle_paused'"},
	})
	staleRes := buildSandboxPoolMapperListStaleReservations(yourbatis.DialectPostgres, time.Now(), 50)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperListStaleReservationsStatement,
		bound:             staleRes,
		wantID:            "SandboxPoolMapper.ListStaleReservations",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"cutoff", "limit"},
		wantSQLFragments:  []string{"provider_sandbox_id IS NULL", "pool_create_hash IS NOT NULL", "state IN ('failed', 'stopped')", "state = 'creating' AND phase_started_at <= $1"},
	})
	retireStale := buildSandboxPoolMapperRetireStaleReservation(yourbatis.DialectPostgres, "org-1", "ws-1", "sbx-stale")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperRetireStaleReservationStatement,
		bound:             retireStale,
		wantID:            "SandboxPoolMapper.RetireStaleReservation",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
		wantSQLFragments:  []string{"WHEN state = 'creating' THEN 'failed' ELSE state END", "pool_create_hash = NULL", "pool_create_hash IS NOT NULL", "state IN ('creating', 'failed', 'stopped')"},
	})
	orphaned := buildSandboxPoolMapperClaimOrphanedLeased(yourbatis.DialectPostgres, time.Now(), 50)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperClaimOrphanedLeasedStatement,
		bound:             orphaned,
		wantID:            "SandboxPoolMapper.ClaimOrphanedLeased",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"cutoff", "limit"},
		wantSQLFragments:  []string{"pool.state = 'leased'", "pool.updated_at <= $1", "sbx.state IN ('stopped', 'failed')", "LIMIT $2", "FOR UPDATE OF pool SKIP LOCKED", "SET state = 'draining'"},
	})
	drainBySbx := buildSandboxPoolMapperMarkDrainingBySandbox(yourbatis.DialectPostgres, "org-1", "ws-1", "prov-1", "sbx-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperMarkDrainingBySandboxStatement,
		bound:             drainBySbx,
		wantID:            "SandboxPoolMapper.MarkDrainingBySandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "providerSandboxID", "sandboxUUID"},
		wantSQLFragments:  []string{"SET state = 'draining'", "leased_sandbox_uuid = NULL", "state = 'leased'", "leased_sandbox_uuid = $4"},
	})
	destroyByProvider := buildSandboxPoolMapperMarkDestroyedByProviderID(yourbatis.DialectPostgres, "org-1", "ws-1", "prov-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperMarkDestroyedByProviderIDStatement,
		bound:             destroyByProvider,
		wantID:            "SandboxPoolMapper.MarkDestroyedByProviderID",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "providerSandboxID"},
		wantSQLFragments:  []string{"SET state = 'destroyed'", "AND state = 'draining'"},
	})
	destroyBySbx := buildSandboxPoolMapperMarkDestroyedBySandbox(yourbatis.DialectPostgres, "org-1", "ws-1", "prov-1", "sbx-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperMarkDestroyedBySandboxStatement,
		bound:             destroyBySbx,
		wantID:            "SandboxPoolMapper.MarkDestroyedBySandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "providerSandboxID", "sandboxUUID"},
		wantSQLFragments:  []string{"SET state = 'destroyed'", "state = 'draining'", "state = 'leased' AND leased_sandbox_uuid = $4"},
	})
}

func TestSandboxPoolReservationBindings(t *testing.T) {
	key := SandboxPoolKey{"org", "ws", "env", "tpl", "hash"}
	scope := []string{"key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template", "key.NetworkPolicyHash"}
	for _, c := range []mapperBuilderContract{
		{statement: sandboxPoolMapperLockCreatesStatement, bound: buildSandboxPoolMapperLockCreates(yourbatis.DialectPostgres, "env"),
			wantID: "SandboxPoolMapper.LockCreates", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"environmentUUID"}, wantSQLFragments: []string{"pg_advisory_xact_lock", "hashtextextended"}},
		{statement: sandboxPoolMapperUsageForKeyStatement, bound: buildSandboxPoolMapperUsageForKey(yourbatis.DialectPostgres, key),
			wantID: "SandboxPoolMapper.UsageForKey", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: append(scope, scope...), wantSQLFragments: []string{"pool_create_hash = $5", "provider_sandbox_id IS NULL", "statement_timestamp() - INTERVAL '3 minutes'", "pool.network_policy_hash = $10"}},
		{statement: sandboxPoolMapperListPausedLeasesStatement, bound: buildSandboxPoolMapperListPausedLeases(yourbatis.DialectPostgres, key),
			wantID: "SandboxPoolMapper.ListPausedLeases", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: scope, wantSQLFragments: []string{"sbx.pool_entry_uuid = pool.uuid", "pool.state = 'leased'", "sbx.state = 'paused'", "ORDER BY sbx.phase_started_at"}},
		{statement: environmentSandboxMapperStartPreparingStatement, bound: buildEnvironmentSandboxMapperStartPreparing(yourbatis.DialectPostgres, key, "sbx"),
			wantID: "EnvironmentSandboxMapper.StartPreparing", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"key.NetworkPolicyHash", "key.OrganizationUUID", "key.WorkspaceUUID", "sandboxUUID", "key.EnvironmentUUID", "key.Template"},
			wantSQLFragments:  []string{"phase_started_at = clock_timestamp()", "pool_create_hash IS NULL"}},
		{statement: environmentSandboxMapperBindPoolEntryStatement, bound: buildEnvironmentSandboxMapperBindPoolEntry(yourbatis.DialectPostgres, key, "sbx", "entry", "provider"),
			wantID: "EnvironmentSandboxMapper.BindPoolEntry", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"poolEntryUUID", "providerSandboxID", "key.OrganizationUUID", "key.WorkspaceUUID", "sandboxUUID", "key.EnvironmentUUID", "key.Template", "key.NetworkPolicyHash"},
			wantSQLFragments:  []string{"pool_create_hash = NULL", "pool_create_hash = $8", "statement_timestamp() - INTERVAL '3 minutes'"}},
	} {
		assertMapperBuilderContract(t, c)
	}
}
