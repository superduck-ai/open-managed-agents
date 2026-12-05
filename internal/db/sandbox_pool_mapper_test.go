package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSandboxPoolMapperAcquireEnforcesTenantEnvironmentTemplateAndNetworkIsolation(t *testing.T) {
	key := sandboxPoolKeyParams{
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
			"WHEN sbx.phase_state = 'preparing' AND sbx.preparing_ms = 0 THEN claimed_pool.ts",
		},
	})
}

func TestSandboxPoolMapperReleaseAndEvictBindTenantScope(t *testing.T) {
	release := buildSandboxPoolMapperReleaseBySandbox(yourbatis.DialectPostgres, "org-1", "ws-1", "sbx-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperReleaseBySandboxStatement,
		bound:             release,
		wantID:            "SandboxPoolMapper.ReleaseBySandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sandboxUUID"},
		wantSQLFragments:  []string{"state = 'idle_paused'", "leased_sandbox_uuid = NULL", "organization_uuid = $1", "workspace_uuid = $2", "leased_sandbox_uuid = $3"},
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
	transfer := buildSandboxPoolMapperTransferLeaseBySandbox(yourbatis.DialectPostgres, "org-1", "ws-1", "sbx-old", "sbx-new")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperTransferLeaseBySandboxStatement,
		bound:             transfer,
		wantID:            "SandboxPoolMapper.TransferLeaseBySandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "oldSandboxUUID", "organizationUUID", "workspaceUUID", "newSandboxUUID", "oldSandboxUUID", "organizationUUID", "workspaceUUID", "organizationUUID", "workspaceUUID", "organizationUUID", "workspaceUUID"},
		wantSQLFragments:  []string{"old_sbx AS MATERIALIZED", "locked_pool AS MATERIALIZED", "handoff_clock AS MATERIALIZED", "stop_reason = 'pool_returning'", "leased_sandbox_uuid = handoff_clock.new_sandbox_uuid", "lease_count = pool.lease_count + 1", "stop_reason = 'pool_returned'", "pool_entry_uuid = moved_pool.uuid", "settled_old.prev_phase_state"},
	})
	peers := buildSandboxPoolMapperCountIdlePeersForEntry(yourbatis.DialectPostgres, "org-1", "ws-1", "entry-1")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperCountIdlePeersForEntryStatement,
		bound:             peers,
		wantID:            "SandboxPoolMapper.CountIdlePeersForEntry",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "poolEntryUUID"},
		wantSQLFragments:  []string{"peer.state = 'idle_paused'", "target.organization_uuid = $1", "target.workspace_uuid = $2", "target.uuid = $3"},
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
	steal := buildSandboxPoolMapperFindStealablePausedSandbox(yourbatis.DialectPostgres, sandboxPoolKeyParams{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sandboxPoolMapperFindStealablePausedSandboxStatement,
		bound:             steal,
		wantID:            "SandboxPoolMapper.FindStealablePausedSandbox",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template", "key.NetworkPolicyHash"},
		wantSQLFragments:  []string{"pool.state = 'leased'", "sbx.state = 'paused'", "sbx.phase_started_at <= NOW() - INTERVAL '4 seconds'", "resource_type = 'git_repository'", "tc.state IN ('pending', 'dispatched', 'running', 'cancel_requested')", "CASE WHEN s.status = 'running' THEN 1 ELSE 0 END ASC, sbx.phase_started_at ASC"},
	})
	pending := buildSandboxPoolMapperCountPendingCreatingForKey(yourbatis.DialectPostgres, sandboxPoolKeyParams{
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
		wantArgumentNames: []string{"key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID", "key.Template", "key.OrganizationUUID", "key.WorkspaceUUID", "key.EnvironmentUUID"},
		wantSQLFragments:  []string{"state = 'creating'", "provider_sandbox_id IS NULL", "FROM sessions", "archived_at IS NULL", "status IN ('running', 'rescheduling')", "LIMIT 2"},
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
}
