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
			"key.EnvironmentUUID",
			"key.Template",
			"key.NetworkPolicyHash",
			"sandboxUUID",
		},
		wantSQLFragments: []string{
			"organization_uuid = $1",
			"workspace_uuid = $2",
			"environment_uuid = $3",
			"template = $4",
			"network_policy_hash = $5",
			"state = 'idle_paused'",
			"FOR UPDATE SKIP LOCKED",
			"leased_sandbox_uuid = $6",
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
}
